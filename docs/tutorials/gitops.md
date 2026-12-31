# GitOps with Flux and Tekton

One of margit's primary workloads is running GitOps inside an isolated Kubernetes cluster where Flux and Tekton cannot reach external Git hosts.
Because margit signs webhook payloads using the same HMAC headers as GitHub (`X-Hub-Signature-256` and `X-Signature`) and assigns a deterministic `X-GitHub-Delivery` UUID to each push event, both Flux's notification controller and Tekton Triggers accept margit webhooks directly without translation proxies.

This walkthrough shows how to:

1. Reconcile a private repository with Flux using scoped tokens and push webhooks.
1. Trigger Tekton `PipelineRun`s from a source repository and handle concurrent pushes to a shared deployment branch.
1. Verify repository integrity and webhook recovery when storage pods restart or disappear.

## Issue least-privilege service-account tokens

Create separate repositories for application source code (`demo/source`) and cluster deployment manifests (`demo/deploy`), then issue dedicated tokens so each controller gets only the access it needs:

```sh
export MARGIT_HOST=https://git.example.internal

margit org create demo
margit repo create demo/source
margit repo create demo/deploy

# Flux only reads the deployment repository
FLUX_TOKEN=$(margit admin token issue \
  --name flux-deploy \
  --scope demo/deploy:read \
  --ttl 720h)

# Tekton reads source commits and pushes image digest updates to deploy
TEKTON_SOURCE_TOKEN=$(margit admin token issue \
  --name tekton-source \
  --scope demo/source:read \
  --ttl 720h)

TEKTON_DEPLOY_TOKEN=$(margit admin token issue \
  --name tekton-deploy \
  --scope demo/deploy:write \
  --ttl 720h)
```

Store these tokens in Kubernetes Secrets in their respective namespaces.
A token with `demo/source:read` receives HTTP `403` if used against `demo/deploy`, and anonymous requests to private repositories receive HTTP `401`.

## Configure webhooks on `margit-store`

Generate 32-byte random HMAC secrets (without trailing newlines) and mount them into both `margit-store` and the receivers:

```sh
openssl rand -hex 32 | tr -d '\n' > flux-webhook-secret
openssl rand -hex 32 | tr -d '\n' > tekton-webhook-secret
```

Point `margit-store serve -webhooks=/etc/margit/webhooks.json -public-url=https://git.example.internal` at a configuration file that routes `demo/source` pushes to Tekton and `demo/deploy` pushes to Flux.
Matching only `demo/source` on the Tekton webhook prevents deployment commits from triggering an infinite build loop:

```json
{
  "webhooks": [
    {
      "name": "tekton-build",
      "url": "http://el-build.tekton-pipelines.svc.cluster.local:8080/",
      "repos": ["demo/source"],
      "secret_file": "/etc/margit/webhooks/tekton"
    },
    {
      "name": "flux-reconcile",
      "url": "http://webhook-receiver.flux-system.svc.cluster.local/hook/<receiver-path>",
      "repos": ["demo/deploy"],
      "secret_file": "/etc/margit/webhooks/flux"
    }
  ]
}
```

Plain `http://` URLs are supported for cluster-internal Services.

## Connect Flux to a private repository

Create a Kubernetes Secret in Flux's namespace containing `username: margit` (margit ignores the Basic username), `password: <FLUX_TOKEN>`, and `ca.crt` if your ingress uses an internal CA.
Then apply a Flux `GitRepository` and a `generic-hmac` `Receiver`:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata:
  name: cluster-config
  namespace: flux-system
spec:
  interval: 5m
  url: https://git.example.internal/demo/deploy.git
  ref:
    branch: main
  secretRef:
    name: margit-deploy-read
---
apiVersion: notification.toolkit.fluxcd.io/v1
kind: Receiver
metadata:
  name: margit-push
  namespace: flux-system
spec:
  type: generic-hmac
  secretRef:
    name: flux-webhook-secret
  resources:
    - kind: GitRepository
      name: cluster-config
```

Once the `Receiver` reports `Ready`, read its generated path so you can place it in `webhooks.json`:

```sh
kubectl -n flux-system get receiver margit-push -o jsonpath='{.status.webhookPath}{"\n"}'
```

Flux reconciles immediately when `margit-store` delivers a push webhook and falls back to its `spec.interval` poll if a webhook is delayed.

## Trigger Tekton builds and update deployment manifests

Tekton Triggers' built-in `github` interceptor validates margit's `X-Hub-Signature-256` header over the raw request body:

```yaml
apiVersion: triggers.tekton.dev/v1beta1
kind: EventListener
metadata:
  name: build
  namespace: ci
spec:
  serviceAccountName: tekton-listener
  triggers:
    - name: on-source-push
      interceptors:
        - ref:
            name: github
          params:
            - name: secretRef
              value:
                secretName: tekton-webhook-secret
                secretKey: token
      bindings:
        - ref: push-binding
      template:
        ref: build-and-promote
```

In your `TriggerBinding`, extract `$(body.after)` (the new commit SHA), `$(body.ref)`, and `$(body.repository.clone_url)`, plus `$(header.X-GitHub-Delivery)` if you want to log or deduplicate by event ID.

### Handling concurrent pipeline pushes

When two `PipelineRun`s finish around the same time and both try to update `main` in `demo/deploy`, one wins the manifest compare-and-swap (CAS) and the other's `git push` fails with a non-fast-forward rejection (or HTTP `429` under heavy load).
Your promotion step must handle this explicitly:

1. Fetch the latest `origin/main` in a retry loop with exponential backoff and random jitter (for example, 250 ms doubling up to 8 s).
1. Check whether `origin/main` already contains a newer source revision than the one this pipeline built, so an older, slower build never overwrites a newer deployment.
1. Re-apply the manifest update on top of the fresh `origin/main` tip, commit, and push again.

See [Limitations and scale](../concepts/limitations.md#write-throughput-and-contention) for how many concurrent writers a single branch and repository sustain before retries rise.

## What happens when storage pods die

Because `margit-store` keeps all repository state and webhook cursors in the object store:

- **Losing one pod** during active Git traffic interrupts only in-flight HTTP requests routed to that pod.
  If the pod held `events/lease` or `maintenance/lease`, another pod takes over within 30 to 40 seconds after the lease goes 30 seconds without renewal (or within seconds on a clean `SIGTERM`).
- **Losing all storage pods and their `emptyDir` caches** loses zero committed pushes.
  When new pods start, they download repositories into their empty caches on demand, sweep `events/cursors/<repo-id>` against each repository's WAL, and redeliver any push webhook that had not yet received a `2xx` response.

At any time, an administrator can verify that a repository's manifest, WAL signatures, and Git pack objects are intact:

```sh
margit admin verify --git demo/deploy
```
