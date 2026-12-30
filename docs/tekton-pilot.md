# Update a shared deployment repository from Tekton

[Issue #629](https://github.com/KimNorgaard/margit/issues/629) tested two overlapping PipelineRuns writing to the same branch.
Each built an OCI artifact from the exact source commit in a [push event](spec/10-webhooks.md) and proposed its digest for deployment.
The GitHub interceptor accepted margit's signed JSON without translation.
The worker decided which release to keep after a rejected push.

## Prepare a disposable cluster

The pilot ran margit [6ee03398](https://github.com/KimNorgaard/margit/commit/6ee03398f4a9cda52235ad384f334ac1a03e79a6), VersityGW v1.12.0, Registry 3 and nginx 1.30.9 on one Linux arm64 node.
It used kind v0.33.0, Docker Engine 28.4.0, Kubernetes v1.37.0 and kubectl v1.38.0.
The source writer ran Git 2.98.0.
The storage and worker image contained `margit-store`, [margit-dev](../dev/margit-dev.sh), Git 2.56.1, Python 3.14.11, curl, OpenSSL and tini on Alpine 3.25.

1. Export a private `KUBECONFIG`, set `CLUSTER` to a new name and run `kind create cluster --name "$CLUSTER" --image kindest/node:v1.37.0`.
   Use a test cluster with no other workloads or secrets, since the listener's default roles can read Secrets across namespaces.
1. Download `release.yaml` for [Pipelines v1.20.0](https://github.com/tektoncd/pipeline/releases/tag/v1.20.0) and both `release.yaml` and `interceptors.yaml` for [Triggers v0.37.5](https://github.com/tektoncd/triggers/releases/tag/v0.37.5).
   Pull all 12 `ghcr.io/tektoncd/` images by digest, including references in controller arguments.
   Give each pulled image a distinct local tag, substitute that tag for the complete reference in a copy of the manifests and load the tagged images with `kind load docker-image --name "$CLUSTER"`.
   Also load the storage and worker image, `registry:3`, `nginx:1.30.9-alpine` and `versity/versitygw:v1.12.0`.
1. Apply the local Pipelines manifest with `kubectl apply --server-side`.
   Wait until `tekton-pipelines-webhook` in `tekton-pipelines` accepts admission requests.
   The first Triggers install got a connection refusal just after the Deployment became Available.
1. Apply ConfigMap `config-triggers-core-interceptors` from `interceptors.yaml` before starting Triggers.
   Apply the Triggers release and then the full interceptors manifest, waiting for each set of deployments.
   Without the ConfigMap the Triggers webhook failed to start here.
1. Create namespace `pilot` for all the following resources.
   Run the registry there as a pod with a ClusterIP Service named `registry` on port 5000.
   The pilot used plain HTTP inside this disposable cluster and published nothing outside it.

## Set up the repositories

Run storage in pod `store` with the [development configuration](../compose.yaml) for VersityGW in the same pod.
Use separate emptyDir volumes for the gateway's `/tmp` and `/versions`.
Generate fresh credentials for both containers, matching `ROOT_ACCESS_KEY` and `ROOT_SECRET_KEY` with `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.
Use `AWS_REGION=us-east-1` and `S3_ENDPOINT=http://127.0.0.1:7070` for storage.
Mount an emptyDir at `/keys` with pod `securityContext.fsGroup` set to 65532.
Serve Git at `https://store.pilot.svc.cluster.local/demo/` through a Service and nginx with a test CA, forwarding to port 8080.
Create Secret `event` with `token` set to 32 random bytes encoded as hex without a trailing newline.
Mount it at `/event/token` and mount this file at `/config/events.json`, both readable by storage.

```json
{"webhooks":[{"name":"tekton","url":"http://127.0.0.1:8090/events","repos":["demo/source"],"secret_file":"/event/token"}]}
```

Once VersityGW answers HTTP, run `margit-dev serve -public-url=https://store.pilot.svc.cluster.local -webhooks=/config/events.json` in the `margit` container.
Start the [test relay](#force-two-races-and-check-redelivery) on the loopback URL before pushing.
For direct delivery use `http://el-build.pilot.svc.cluster.local:8080/`.
Only the source repository matches the webhook, so a deployment push cannot trigger another build.

Forward pod port 8080 to loopback port 18080.
With shell tracing off, use the [CLI](quickstart.md#create-a-repository) to create two private repositories.

```sh
MARGIT_TOKEN=$(kubectl -n pilot exec store -c margit -- margit-dev token)
export MARGIT_TOKEN MARGIT_HOST=http://127.0.0.1:18080
bin/margit org create demo
bin/margit repo create demo/source
bin/margit repo create demo/deploy
```

Seed `demo/deploy` with a README on `main`.
Use the admin token only from the test driver.
Issue two [service-account tokens](deployment.md#service-account-tokens) for one hour each.
Mount them in the worker from Secret `git` with keys `source` for `demo/source:read` and `deploy` for `demo/deploy:write`, plus `ca.crt` for the CA certificate.
Both repositories returned 401 to anonymous fetch discovery.
Each token got 403 on the other repository, and only the deployment token could push to its own.

## Bind a push to a PipelineRun

Create ServiceAccounts `listener` and `worker` in `pilot`.
Bind `tekton-triggers-eventlistener-roles` to `listener` with a RoleBinding and `tekton-triggers-eventlistener-clusterroles` with a ClusterRoleBinding.
Disable service account token mounting for `worker`.
Apply the following in `pilot` and wait for Deployment `el-build` to finish rolling out before pushing.

```yaml
apiVersion: triggers.tekton.dev/v1beta1
kind: TriggerBinding
metadata: {name: push}
spec:
  params:
  - {name: revision, value: "$(body.after)"}
---
apiVersion: triggers.tekton.dev/v1beta1
kind: TriggerTemplate
metadata: {name: build}
spec:
  params: [{name: revision}]
  resourcetemplates:
  - apiVersion: tekton.dev/v1
    kind: PipelineRun
    metadata: {generateName: release-}
    spec:
      pipelineRef: {name: release}
      taskRunTemplate: {serviceAccountName: worker}
      params:
      - {name: revision, value: "$(tt.params.revision)"}
---
apiVersion: triggers.tekton.dev/v1beta1
kind: EventListener
metadata: {name: build}
spec:
  serviceAccountName: listener
  triggers:
  - name: source
    interceptors:
    - ref: {name: github}
      params:
      - {name: secretRef, value: {secretName: event, secretKey: token}}
      - {name: eventTypes, value: [push]}
    - ref: {name: cel}
      params:
      - name: filter
        value: "body.repository.full_name == 'demo/source' && body.ref == 'refs/heads/main' && !body.deleted"
    bindings: [{ref: push}]
    template: {ref: build}
```

## Publish and update

Create a `tekton.dev/v1` Pipeline named `release` with a string parameter `revision`.
Pass the value through a task parameter to an environment variable in one trusted step.
The pilot ran Python from a ConfigMap with the Git Secret mounted read-only and executed no code from the source repository.

1. Require a 40-character lowercase hex revision, fetch `main` from `demo/source.git` and check that the revision is an ancestor of or equal to that tip.
   Check it out detached, verify `HEAD` and read a regular `release.json` file with a target of `alpha` or `beta`.
1. Package those exact bytes as an OCI artifact at `registry.pilot.svc.cluster.local:5000/pilot/<target>:<revision>`.
   Use an OCI image manifest with artifact type `application/vnd.example.release.v1+json`, empty JSON config, one `application/json` layer and annotation `org.opencontainers.image.revision` set to the revision.
   Serialize deterministically and calculate the SHA-256 digest of the manifest bytes.
   Publish only if the tag is absent and verify the bytes by tag, by digest and by downloading the layer.
1. Fetch `main` from `demo/deploy.git` and start a fresh checkout at that tip.
   Write only `<target>.json`, a Kubernetes ConfigMap with `data.source` set to the source commit and `data.artifact` to the registry path pinned by digest.
   Before replacing an existing entry, fetch source history again and check ancestry with `git merge-base --is-ancestor`.
   Equal revisions require equal artifacts and need no write.
   Skip an incoming ancestor of the recorded revision, replace only an older ancestor and stop on missing or divergent history.
1. Commit and run `git push origin HEAD:refs/heads/main` without force.
   Fetch again and verify that the accepted commit is reachable.
   On an explicit rejection with a changed remote tip and the candidate absent, repeat the deployment step from that tip, at most three push attempts in total.
   Stop on an uncertain outcome.

## Force two races and check redelivery

Use a loopback HTTP relay in the storage pod for two controls.
Forward `/events` to the EventListener with the original body, signature and delivery headers, keeping each event in memory.
Route nginx's `POST /demo/deploy.git/git-receive-pack` through the relay to storage.
For each race, hold the first such POST after Git has advertised the tip, allow the second through and release the first after the winner's commit is visible.
Use a timeout longer than the hold and leave discovery and reads open.

Push four commits to `demo/source` on `main`, changing `release.json` each time, for example `{"target":"alpha","release":"a1"}`.
Use target `alpha` for a1, a2 and a3 and `beta` for b1.
Pair a1 with b1 for different files, then a2 with a3 for the same file.
Wait for the first POST to pause before pushing the second commit of each pair.
After both races, resend a3 and a1 separately with their original signatures and delivery IDs.
Check the remote deployment tip and both files after each pair and replay.

## Results

Times run from the source push acknowledgment to observing PipelineRun success and include the deliberate waits.
Replay times start when the test initiates redelivery.
IDs are abbreviated.

| Release | Source | OCI SHA-256 | Deployment commit | Push result | Seconds |
|---|---|---|---|---|---:|
| a1 | 877918e5 | 6d66c0be | b2329808 | Rejected, reapplied over b1 | 12.114 |
| b1 | 1eb872ca | eb7f041f | 8b0eef75 | Accepted | 3.419 |
| a2 | 15f28e50 | fafde739 | None | Rejected, superseded by a3 | 15.227 |
| a3 | 656ed85c | d81528f9 | 0abb1361 | Accepted | 7.106 |
| a3 again | 656ed85c | d81528f9 | None | Already deployed | 7.667 |
| a1 again | 877918e5 | 6d66c0be | None | Superseded by a3 | 4.212 |

All six deliveries got 202 and started separate PipelineRuns.
The last run checked out a1 while the source tip was a3.
Neither replay sent a deployment push.
The final tip `0abb1361` kept a3 and b1, with no further event during a 12-second observation.
All four artifacts passed the registry readback check, including the superseded a2.

[The #209 benchmark](performance.md#pushes-on-one-repository) measured 1.31 attempts per update and 0.98 updates per second with one pod, two bots on one branch and 20 ms added to each store request.
Here two unrelated changes needed three attempts, and two competing releases took two attempts with one superseded.
The benchmark's "CAS conflicts" column counts `margit_pushes_total{result="conflict"}`, 9 in that row and 2 in this pilot.
Both rejected pushes sent stale ref updates after the competing push had committed.
The separate counter for conflicts on manifest write attempts, `margit_manifest_cas_attempts_total{operation="push",result="conflict"}`, was zero in the pilot.
The pilot added no store delay and forced the order of writes, so these times cannot estimate throughput.

With [20 writers on one branch](performance.md#retries-on-shared-and-separate-branches), 35 updates exhausted ten attempts in one burst.
For a busy deployment branch, try running artifact builds in parallel and [queuing the final update](https://github.com/KimNorgaard/margit/issues/1395) per repository and branch.
Fetch the tip and repeat the source ancestry check inside that queue.
Queuing only the push leaves a commit based on an older tip.
Measure the time from the start of the wait and count updates that never land.

Stop the port-forward and delete the disposable cluster after checking the results.
