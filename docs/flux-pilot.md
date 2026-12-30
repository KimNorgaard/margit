# Deploy from a private repository with Flux

[Issue #630](https://github.com/KimNorgaard/margit/issues/630) tested polling and [push webhooks](deployment.md#webhooks) against the same private repository.
Flux fetched over Git Smart HTTP and applied a Deployment pinned to a digest in an internal registry.
Its `generic-hmac` Receiver accepted margit's `X-Signature` and push body without event translation.

## Prepare a disposable cluster

The run used margit [2967244d](https://github.com/KimNorgaard/margit/commit/2967244d71f2b448913217cdb73b8d17855d6733) with Git 2.56.1 in the storage image, VersityGW v1.12.0, nginx 1.30.9 and Registry 3.
One Linux arm64 node ran Kubernetes v1.37.0 with kind v0.33.0 and Docker Engine 28.4.0.
The writer used Git 2.98.0 and the other clients were kubectl v1.38.0, Flux v2.10.2 and crane v0.22.1.

Set `KUBECONFIG` to a new file, export it and set `CLUSTER` to a new cluster name.
The pilot copied just `margit-store` and [margit-dev](../dev/margit-dev.sh) into Alpine 3.25 with Git, curl, OpenSSL and tini.
To reproduce it with the same wrapper, build the [development image](../dev/Dockerfile) before isolating the cluster.
The Git package version can change between builds.

```sh
just build
docker build -f dev/Dockerfile -t local/store:pilot .
docker pull busybox:1.37
flux install --export --components source-controller,kustomize-controller,notification-controller > flux.yaml
docker save busybox:1.37 -o base.tar
```

Pull the kind node and remaining images listed below before going offline, keeping `flux.yaml` and `base.tar` locally.
If the cluster host is offline, transfer images with `docker save` and `docker load` first.

```sh
kind create cluster --name "$CLUSTER" --image kindest/node:v1.37.0 --kubeconfig "$KUBECONFIG"
kind load docker-image --name "$CLUSTER" local/store:pilot versity/versitygw:v1.12.0 nginx:1.30.9-alpine registry:3 \
  ghcr.io/fluxcd/source-controller:v1.10.3 ghcr.io/fluxcd/kustomize-controller:v1.10.3 ghcr.io/fluxcd/notification-controller:v1.10.2
kubectl apply --server-side -f flux.yaml
kubectl -n flux-system wait --for=condition=Available deployment --all --timeout=150s
kubectl create namespace pilot
kubectl -n pilot run registry --image=registry:3 --image-pull-policy=Never \
  --env=REGISTRY_HTTP_ADDR=127.0.0.1:5000 --overrides='{"spec":{"hostNetwork":true}}'
kubectl -n pilot wait --for=condition=Ready pod/registry --timeout=60s
kubectl -n pilot port-forward --address 127.0.0.1 pod/registry 15000:5000
```

Keep the port-forward open and run these commands in another shell with the same kubeconfig.
Each label produces a different image manifest while the executable stays the same.

```sh
image=127.0.0.1:15000/test
crane push base.tar "$image:base" --insecure
for i in 1 2 3 4 5 6 7 8; do
  crane mutate "$image:base" --platform=linux/arm64 --label "revision=$i" --tag "$image:v$i" --insecure
  crane digest --insecure "$image:v$i"
done
```

## Connect Flux to storage

In namespace `pilot`, create Secret `event` with key `token` from 32 random bytes encoded as hex without a trailing newline.
Mount that same key at `/event/token` in storage.
Apply the Receiver first, wait for Ready and read its path with `kubectl -n pilot get receiver push -o jsonpath='{.status.webhookPath}'`.

```yaml
apiVersion: notification.toolkit.fluxcd.io/v1
kind: Receiver
metadata: {name: push, namespace: pilot}
spec:
  type: generic-hmac
  secretRef: {name: event}
  resources: [{kind: GitRepository, name: config}]
```

Run VersityGW, storage and nginx in pod `store` in namespace `pilot` with `imagePullPolicy: Never` on all three containers.
Give VersityGW `args: ["posix", "--versioning-dir", "/versions", "/tmp"]`, separate emptyDir volumes for both directories and `VGW_DISABLE_OTMP=true`.
Set its `ROOT_ACCESS_KEY` and `ROOT_SECRET_KEY` from fresh test credentials.
Give the storage container `margit` the same values as `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, plus `AWS_REGION=us-east-1` and `S3_ENDPOINT=http://127.0.0.1:7070`.
Set the pod's `securityContext.fsGroup` to 65532 and mount an emptyDir at `/keys` so storage can create keys.
Mount the following ConfigMap entry as `/config/events.json` and make it and `/event/token` readable by storage.

```json
{"webhooks":[{"name":"flux","url":"http://127.0.0.1:9000/events","repos":["demo/config"],"secret_file":"/event/token"}]}
```

Override the storage container's command with `["/sbin/tini","--","/bin/sh","-ec"]` and pass this script as its only argument.

```sh
until curl -s -o /dev/null http://127.0.0.1:7070; do sleep 1; done
exec margit-dev serve -public-url=https://store.pilot.svc.cluster.local -webhooks=/config/events.json
```

Expose nginx through Service `store` on port 443 with a test certificate for `store.pilot.svc.cluster.local`.
Proxy `/demo/config.git/` to `http://127.0.0.1:8080`.
On a separate listener at `127.0.0.1:9000`, have `/events` return 204 locally during the polling test.
For live delivery, proxy it to `http://webhook-receiver.flux-system.svc.cluster.local` followed by the Receiver path, preserving the body and headers.
Log the method, path, status, response bytes and delivery ID, omitting credentials and the generated Receiver path.

Wait for storage's `/readyz` on port 8081, then run `kubectl -n pilot port-forward --address 127.0.0.1 pod/store 18080:8080`.
In another shell with tracing off, capture the development admin token with `MARGIT_TOKEN=$(kubectl -n pilot exec store -c margit -- margit-dev token)`.
Run `export MARGIT_TOKEN MARGIT_HOST=http://127.0.0.1:18080` and use the [quick start CLI](quickstart.md#create-a-repository) to create organization `demo` and private repository `demo/config`.
Push to `$MARGIT_HOST/demo/config.git` using this token as the Git password.
Give Flux its own [service-account token](deployment.md#service-account-tokens) with only `demo/config:read` and a one-hour lifetime.
Create Secret `reader` with `username` set to `flux`, `password` set to the token and `ca.crt` set to the test CA certificate.
Keep both Secrets out of Git.

Commit an `apps/v1` Deployment named `probe` in namespace `pilot` to `manifests/probe.yaml` on `main`.
Use one replica, strategy `Recreate`, a one-second termination grace period and command `["sleep","3600"]`.
Set `imagePullPolicy: Always` and image `127.0.0.1:5000/test@sha256:<first digest hex>`.
Push the commit before applying these objects.

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: GitRepository
metadata: {name: config, namespace: pilot}
spec:
  interval: 15s
  timeout: 10s
  url: https://store.pilot.svc.cluster.local/demo/config.git
  ref: {branch: main}
  secretRef: {name: reader}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: config, namespace: pilot}
spec:
  sourceRef: {kind: GitRepository, name: config}
  path: ./manifests
  interval: 5m
  timeout: 30s
  prune: true
  wait: true
```

## Run and check

Push one commit per remaining digest in order.
Wait for the GitRepository to be Ready after each interval change.

1. Let polling pick up the second digest.
1. Set the GitRepository interval to `5m`, enable live delivery and push the third digest.
   Check that the GitRepository annotation `reconcile.fluxcd.io/requestedAt` changes.
1. Push the next three commits without waiting for Flux between pushes.
1. Restore `15s` polling and return 503 on `/events` before the seventh push.
   Wait for polling to deploy it with no annotation change, then resume delivery and compare the retried event ID.
1. Set `5m` polling and return 503 on the Git proxy before the last push.
   Restore the route once the GitRepository reports `GitOperationFailed` and let Flux retry.

At each step wait for both objects to become Ready and compare the source's `status.artifact.revision` and the Kustomization's `status.lastAppliedRevision` with `main@sha1:<pushed commit>`.
Check the Ready pod's `status.containerStatuses[0].imageID` against the manifest digest.
Stop the port-forwards and delete the test cluster with `kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG"`.

## Observations

Discovery returned 401 for anonymous upload-pack, 200 for the reader's upload-pack and 403 for the reader's receive-pack.
Both revisions and the running digest matched in every row, shown abbreviated.
Times run from the final push acknowledgment to observing a Ready Kustomization with that revision, sampled about twice a second.
Git counts cover Flux's `info/refs` GETs and `git-upload-pack` POSTs, with response bytes including HTTP headers.

| Update | Commit | SHA-256 | Seconds | GET / POST | Bytes | Webhook HTTP |
|---|---|---|---:|---:|---:|---|
| Initial setup | 00b8f34f | 7122e822 | 6.13 | 1 / 1 | 1570 | Local 204 |
| Poll | 41cccffa | eb2a5c52 | 13.71 | 2 / 1 | 2224 | Local 204 |
| Receiver | 598759f8 | 46e71c10 | 5.49 | 2 / 1 | 2226 | 200 |
| Three pushes | 4441ae02 | d841e642 | 10.43 | 6 / 3 | 6662 | Three 200s |
| Receiver unavailable | 7070cb81 | a426c54a | 19.20 | 2 / 1 | 2227 | Two 503s |
| Git unavailable | 40fd881e | 1436d13f | 6.21 | 3 / 1 | 2599 | 200 |

After polling caught up, the same delivery ID got a 200 on retry, followed by one extra GET outside the table.
The Git proxy returned one 503 on a GET in the last row and recovered 0.14 seconds after the push acknowledgment.
This single run used internal endpoints and preloaded dependencies.
The writer retained access during the Git failure, and the cluster had no enforced air gap.
