# Recover Git and webhooks after losing all storage pods

[Issue #633](https://github.com/KimNorgaard/margit/issues/633) tested one pod loss under Git traffic, then removal of the entire storage Deployment and its caches.
The object store stayed up throughout.
For loss of the bucket itself see [recovery.md](recovery.md).

## Prepare the cluster

Run this only in a disposable cluster with a private kubeconfig, fresh credentials and synthetic repositories.
The pilot ran margit [b63d305f](https://github.com/KimNorgaard/margit/commit/b63d305f3e93d09574f447417c4e46154209d1b6) on one Linux arm64 node with kind v0.33.0 and Kubernetes v1.37.0.
The writer used Git 2.98.0 and the server and worker used Git 2.56.1.

Use the [Tekton pilot](tekton-pilot.md) for the preloaded images, Registry 3, Pipelines v1.20.0, Triggers v0.37.5, listener and worker.
Add the [Flux pilot](flux-pilot.md) controllers from Flux v2.10.2 to the same cluster.
Use namespace `pilot` for the test workloads and make these changes.

1. Put VersityGW v1.12.0 in a separate pod and Service named `gateway` with its own emptyDir volumes.
   Use the Flux pilot's POSIX settings and set `S3_ENDPOINT=http://gateway.pilot.svc.cluster.local:7070` and `AWS_REGION=us-east-1` for storage.
   After the Service answers HTTP, create bucket `margit-dev` with the signed PUT from [margit-dev](../dev/margit-dev.sh).
   Our first attempt got curl exit 7 and we reran just the bucket creation pod after the endpoint came up.
1. Generate the two signing keys and the 48-byte token key from that script once and keep them in a Kubernetes Secret.
   Use Deployment `store` with three replicas, `fsGroup: 65532`, a 12-second termination grace period and separate per-pod emptyDir volumes at `/var/lib/margit` and `/keys`.
   On startup copy the same keys into `/keys/signing` and `/keys/token` with mode 0600.
   Skip key generation and bucket creation on every startup.
   Use the script's key ID functions and `margit-store serve` command with `-public-url=https://store.pilot.svc.cluster.local -webhooks=/config/events.json`.
   Probe `/readyz` on port 8081 every second.
   Save the Deployment manifest separately from the configuration and Secrets.
1. Expose nginx 1.30.9 on each pod through Service `store` with the test certificate and normal proxy to port 8080.
   Send only `demo/source` webhooks to a separate pod at `http://relay.pilot.svc.cluster.local:8090/events`.
   Forward the body, signature and delivery headers unchanged to `http://el-build.pilot.svc.cluster.local:8080/` unless a local flag file exists, in which case return 503 without forwarding.
   Record the source revision, `X-GitHub-Delivery` and HTTP result for each attempt.
1. Wait for three Ready pods.
   Follow the Tekton pilot to obtain an admin token and forward port 8080, substituting a pod name for `store`.
   Create its two private repositories and a third private repository `demo/traffic` for Git clients alone.
   Give Tekton separate tokens for `demo/source:read` and `demo/deploy:write`, and give Flux `demo/deploy:read` in Secret `reader`.
   Use the same test CA for both.
1. Start an append-only ledger on the writer host before any push.
   After each successful Git push, record repository, full ref, old OID (empty for creation) and new OID.
   Have the Tekton worker emit the same fields on success and collect them from each PipelineRun.
   Flush and sync each record to disk.
   Keep attempts whose replies are lost in a separate file.

## Establish a working deployment

Seed `main` in `traffic` with a README and in `deploy` with this root `kustomization.yaml`.

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [alpha.json]
```

Push `release.json` containing `{"target":"alpha","release":"before"}` to `source/main`.
Wait for Tekton to verify the OCI artifact in the registry and push `alpha.json` to `deploy/main`.
Use the Flux pilot's GitRepository and Kustomization with URL `https://store.pilot.svc.cluster.local/demo/deploy.git`, source interval `8s`, path `./`, target namespace `pilot` and Kustomization interval `1m`.
Flux polls without a Receiver.
For every release wait for both objects to be Ready.
Require `main@sha1:<deployment commit>` in the GitRepository's `status.artifact.revision` and the Kustomization's `status.lastAppliedRevision`.
Also compare the live ConfigMap `alpha` fields `data.source` and `data.artifact` with the source commit and the digest-qualified registry path from Tekton.

Our first deployment had only a README and `alpha.json`.
Flux was Ready at `4537084c` with an empty inventory and no ConfigMap.
We added the file above in `74d9a5a1`, verified the first ConfigMap and pushed another release for the baseline.
The counts below include that extra source push, Tekton push and correction.
This exercise applies a ConfigMap with a digest reference.
The separate Flux pilot runs an image by digest.

## Check the evidence

Repeat these checks for all three repositories before and after each fault and after the final push.

1. As admin, POST to `/-/api/v1/repos/demo/<repo>/verify?git=true`.
   Require `git_checked`, no problems and no early stop.
   Read the signed log from `GET /-/api/v1/repos/demo/<repo>/wal?limit=100` and save the repository ID, ordered entry IDs and ref tips externally.
   One page covered the whole run.
1. Replay updates from sequence 1 in order, checking for gaps and matching each old OID to the previous tip.
   Require every acknowledged update exactly once and account for any other update from the separate file of uncertain pushes.
1. Compare the resulting tips with `git ls-remote --refs` and `git show-ref` in a fresh mirror clone.
   Run `git fsck --full --strict` in the mirror.
   Use `git merge-base --is-ancestor` to check each new commit is reachable from its final tip and descends from its previous tip, if any.

## Lose one pod

Use loopback port-forwards to pin a Git client to each pod.
Forward to port 8080 on the two survivors and to a threaded HTTP sidecar on `127.0.0.1:8092` on the victim.
Proxy only `/demo/traffic.git/` to port 8080, pass discovery GETs through and hold the reply to each client's first POST.
Start a push to `main` and a fetch into an empty repository together through this sidecar.
Wait for nonempty HTTP 200 replies to both `git-receive-pack` and `git-upload-pack`, with both clients still waiting.
Confirm the proposed tip from another pod.

Check the disposable context, namespace UID and victim pod UID, then run `kubectl -n pilot delete pod "$VICTIM" --grace-period=0 --force --wait=false`.
At the same time push three commits to a new `survivor` branch through a second pod and make three fresh fetches through the third.
Time from issuing the delete.
The push lost its final status after the commit and exited 1.
The fetch lost the 65-byte [protocol v2 ref listing](adr/0045-fetch-store-reads.md) and exited 128 before requesting a pack.
The push to `main` stayed classified as ambiguous and appeared once in the log at `3debdfe0` without retry.
The peers acknowledged the three pushes by 0.708 s and completed the three fetches by 0.506 s.
We observed three Ready pods including a replacement at 3.188 s.
We tested the surviving pods directly, without measuring automatic client failover or interrupting a pack transfer.

## Remove all three pods

1. Set the relay's flag, change the release to `pending` and push.
   Wait for a 503, record its delivery ID and check no PipelineRun started for this revision.
   Check the evidence and save the pod UIDs, gateway UID and restart count, and configuration and Secret resource versions.
1. Recheck the test cluster and Deployment identity.
   Run `kubectl -n pilot delete deployment/store --cascade=foreground --wait=true`.
   Wait until zero storage pods remain, test a connection to the Service from the relay and wait for the GitRepository to report failure.
   Leave the gateway, bucket, Services, relay, controllers, configuration and Secrets in place.
1. Recreate only the Deployment from its manifest without copying back any repository data.
   On the first Ready pod forward port 8080 and fetch from `demo/traffic.git` into a new bare repository with `git fetch --no-tags "$URL" 'refs/heads/*:refs/heads/*'`.
   Compare both tips, require three new pod UIDs and repeat the evidence checks before releasing delivery.
1. Wait for another 503 with the same delivery ID from the replacement pods.
   Clear the flag, wait for the same ID to get 202 and check Tekton and Flux as before.
   Push release `after` and check again.
   Stop the port-forwards and delete the test cluster after verification.

## Observations

All storage pods were gone 13.077 s after issuing the delete.
The Service refused the connection and Flux reported `GitOperationFailed`.
Recreation began 0.798 s after we observed zero pods.
The first pod was Ready 2.105 s later and the cold fetch completed at 2.378 s from recreation, 16.253 s from deletion.
Git itself took 0.133 s.
These times include detection and deliberate waits.
We did not probe continuously.

The same event got another 503 by 4.099 s from recreation and a 202 by 7.615 s from clearing the flag.
Flux applied the pending release 20.607 s from recreation and 35.965 s from the original source acknowledgment.
The table abbreviates identifiers and measures from source acknowledgment except for the pending row, which starts at clearing the flag.
Times include polling until PipelineRun success and the live ConfigMap check respectively.

| Release | Source | OCI SHA-256 | Deployment | Tekton (s) | Flux (s) |
|---|---|---|---|---:|---:|
| Baseline | ff5b6d41 | 5de1ecd4 | 0f93288a | 3.426 | 7.905 |
| Pending | c2cf9708 | c09ee61a | a7a4108f | 10.406 | 16.507 |
| After | c3e5f385 | 4e0d497f | 14d77d35 | 3.886 | 7.780 |

The gateway UID and restart count and all checked configuration and Secret versions stayed unchanged.
Before releasing delivery, all repository IDs, log entry IDs and refs matched the snapshot before shutdown.
The final logs retained every earlier entry in order and contained three creations, 14 acknowledged pushes and the one ambiguous push.
All integrity checks passed.
The final source and deployment tips matched the last row, and traffic retained `main` at `3debdfe0` and `survivor` at `488383d2`.
This single run used small repositories on one node and did not exercise loss of the node or object store.
