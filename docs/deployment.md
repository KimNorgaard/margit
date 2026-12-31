# Deployment

How to run margit's storage server on Kubernetes.
margit is under development, and this describes what `main` builds today.
The flags, defaults and metric names below come from the code.
Where this guide and an ADR differ, the code and this guide are current.

What margit doesn't suit is in [limitations.md](limitations.md).
The measured limits behind the sizing advice are in [performance.md](performance.md).

## Overview

A deployment is one object store bucket and several identical `margit-store serve` pods.

- The bucket holds every repository, the audit log, the public signing keys, the token revocations and the browser sessions.
  It is the only state.
- Every pod serves every repository.
  A pod keeps a local cache of the repositories it serves, rebuilt from the bucket as needed.
- One pod at a time delivers webhooks and one at a time runs maintenance, each chosen by a lease in the bucket.
  A holder that shuts down releases its lease, and another pod takes it within seconds.
  After a crash, another pod takes it 30 to 40 seconds later, once the lease has gone 30 seconds without a renewal.
- Pods share no volume and talk to each other only through the bucket.

A pod needs:

| Input | How it gets it |
|---|---|
| Bucket credentials | Workload identity, or environment variables |
| Signing private keys | A Secret mounted at `-signing-key-dir` |
| Token HMAC keys | A Secret mounted at `-token-key-dir` |
| Cache volume | An `emptyDir` or a per-pod volume at `-cache-dir` |
| OIDC client secret and scope map | A Secret and a ConfigMap, only with `-oidc-issuer` |
| Session secret of the web UI | A Secret, only with `-oidc-forge-client-id` ([Web UI sign-in](#sign-in)) |
| Account pin and archive credentials | Two files from a Secret, only with `-account-pin-file` ([Enable accounts](#enable-accounts)) |
| Reviewer secret | A Secret, only with `-reviewer-secret-file` ([Active accounts route](#active-accounts-route)) |
| Webhook file and secrets | A Secret, only with `-webhooks` |
| Review marker file | A ConfigMap, only with `-review-markers-file` ([Review markers](#review-markers)) |
| Forge client file | A ConfigMap, only with `-forge-clients-file` ([Forge clients](#forge-clients)) |

## Image

Releases publish `ghcr.io/kimnorgaard/margit-store:<tag>` for `linux/amd64` and `linux/arm64`.
Releases are listed on [GitHub](https://github.com/KimNorgaard/margit/releases), and the first are pre-releases.

- The image is Alpine with `git` and `tini`.
- It runs as UID and GID 65532.
- The entrypoint is `/sbin/tini -- /usr/local/bin/margit-store`, so the container's arguments start with the subcommand, such as `serve`.
- `tini` runs as PID 1 and reaps `git` processes that are orphaned when a request's process group is killed ([#172](https://github.com/KimNorgaard/margit/issues/172)).
  Keep it as the entrypoint.

Verify an image before you deploy it.
Name the release workflow and the tag, because without them an attestation from any workflow in the repository passes ([Verifying a release](dependencies.md#verifying-a-release)):

```sh
tag=<tag>
gh attestation verify "oci://ghcr.io/kimnorgaard/margit-store:$tag" -R KimNorgaard/margit \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml --source-ref "refs/tags/$tag"
```

Pin the image by digest in the manifest.
How releases are built and attested is in [ADR 0015](adr/0015-release-pipeline.md) and [ADR 0018](adr/0018-release-attestations.md).

### Security context

margit writes only under `-cache-dir`, so the pod runs with a read-only root filesystem, no capabilities and the runtime's default seccomp profile:

```yaml
spec:
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: margit
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: [ALL]
```

These settings were tested with their Docker equivalents (`--read-only`, `--cap-drop ALL`, `--security-opt no-new-privileges`, the default seccomp profile, `--user 65532:65532`).
Pushes, clones, shallow clones, compaction, Storage API reads and restarts work with them.
They were also tested as written on Kubernetes 1.37 with containerd 2.3.4 and runc 1.4.3 on Linux 6.8 (kind 0.33), where startup, a push and a clone work.
The rest of the list was tested only on Docker.
They limit what a compromised `git` process can do to the node.
The git sandbox limits what it can do inside the pod.

### Git sandbox

Every `git` process starts through `margit-store git-sandbox`, which sets rlimits, a seccomp filter and a Landlock domain before it runs `git` ([ADR 0049](adr/0049-git-sandbox.md)).
`git` can then read the directory its command names, and write it only for `receive-pack`, compaction and the git check of `margit admin verify --git`.
The last two work in directories of their own.
It can read and run files under `/usr`, `/bin`, `/lib`, `/lib64` and the `margit-store` executable, and only `receive-pack` can run the hooks ([ADR 0071](adr/0071-git-read-paths-and-process-groups.md)).
It can open no network socket or leave its process group.

- The node needs Linux 5.19 or later with Landlock in the kernel's LSM list (Landlock ABI 2).
- The runtime's seccomp profile must allow `landlock_create_ruleset`, `landlock_add_rule` and `landlock_restrict_self`.
  Docker 28.4's default profile on Linux 6.8 allows them, and so does containerd 2.3.4's `RuntimeDefault` profile.
  Check another runtime with `crictl inspect` on a running container, which lists the profile's syscalls.
- At startup a pod runs `git --version` through the sandbox.
  A pod that can't apply every layer logs the failing step and exits.
  No flag turns the sandbox off.
- Set a pids limit for the pod, such as the kubelet's `podPidsLimit`.
  The sandbox sets no process limit, because `RLIMIT_NPROC` counts the server's own threads.
- Mount the key Secrets outside `/usr`, `/bin`, `/lib` and `/lib64`, which a sandboxed `git` can read.
- Set the pod's memory limit.
  Each `git` process gets its own `-git-max-memory`, so `upload-pack` and the `pack-objects` it starts can each use that much.
  margit limits git's delta search to 4 threads of 100 MiB each, and git stores a file over 50 MiB without a delta.
  A push can still use more than the size of its largest file, up to `-git-max-memory`, because git checks each pushed object whole.
  The rlimits stop an honest `git` that a hostile pack drives into a loop or a large allocation.
  A compromised `git` can fork or use shared memory that `RLIMIT_DATA` doesn't count, so only the pod's memory and pids limits bound it.

| Flag | Default | Meaning |
|---|---|---|
| `-git-max-cpu` | `1h` | CPU time each `git` process may use, at least `1s` |
| `-git-max-memory` | `4294967296` | Bytes of private writable memory (`RLIMIT_DATA`) each `git` process may use |

A sandboxed `git` can still write its own repository's cache and connect to the hook socket.
Before Linux 6.12 (Landlock ABI 6) it can also signal the server and connect to abstract Unix sockets in the pod's network namespace.
Before Landlock ABI 9 it can connect to any pathname Unix socket the server's UID can reach, so keep other sockets, such as a sidecar's, out of the pod or away from UID 65532.

## Object store

margit supports S3-compatible stores and Google Cloud Storage.

| Flag | Default | Meaning |
|---|---|---|
| `-store` | none, required | `s3` or `gcs` |
| `-bucket` | none, required | Bucket name |
| `-s3-endpoint` | the AWS endpoint | Endpoint URL of an S3-compatible store |
| `-s3-path-style` | `false` | Path-style addressing, which most self-hosted stores need |

`-s3-*` flags with `-store=gcs` are refused.

### Conditional writes

Every push is published by a conditional write on the repository's manifest, so the store must honor `If-None-Match: *` and `If-Match` on `PUT`, or the GCS generation preconditions.
At startup each pod runs a probe of 28 small requests against five fresh `probe/<id>` keys ([ADR 0007](adr/0007-cas-probe.md), [ADR 0062](adr/0062-probe-concurrent-writers.md), [ADR 0063](adr/0063-missing-buckets-and-probe-gaps.md)).
It takes up to about 3 seconds on SeaweedFS and 2 on Google Cloud Storage, and well under a second on the other stores we tested.
A pod whose probe fails logs the failing step and exits, and Kubernetes restarts it with backoff.
The probe includes small races between concurrent writers, which a store that loses races can still pass by chance.
It runs only at startup, so it doesn't notice versioning that is turned on while pods run.

### Unresponsive store

A store that accepts a connection and then stops answering fails requests instead of holding them.

- A store request fails after 60 seconds without progress.
  A large pack that keeps moving has no time limit.
  Reads are retried, up to 3 attempts on S3 and 4 on GCS, so a read that hangs each time fails after 3 to 4 minutes.
  Writes are not retried this way.
- A pod refreshes its copy of the token revocations when it is 10 seconds old.
  When that takes more than 10 seconds, every request that presents a token and waits for it fails.
- A request for cloud credentials fails after 30 seconds.

#### Timeouts and retries

Every store request ends after 60 seconds without progress, or earlier when its operation has a shorter limit.
The table lists those limits.
"Idle only" means that just the 60 seconds apply.

| Operation | One request | Whole operation | Retries |
|---|---|---|---|
| Pack download, for a fetch, a push or a repack | Idle only | None | Like every read, 2 on S3 and 3 on GCS, until the download starts |
| Pack upload | Idle only | None, but the push fails to commit 24 hours after it started | None |
| Push commit | 10 s | 60 s | The manifest write up to 3 times while the manifest is unchanged. After another push won, up to 5 times, the last one started within 10 s |
| Compaction commit | 10 s | 60 s | The manifest write up to 3 times, then the next sweep |
| Maintenance sweep and GC | Idle only | Until the lease is lost | The next sweep after a minute, the next GC after an hour. GC tries a failed checkpoint read again for up to 5 minutes |
| Event bridge reads | 20 s | 20 s | The next sweep after 10 s |
| Webhook cursor write | 20 s | 20 s | Until the limit |
| Lease acquire, maintenance | Idle only | None | Every 10 s |
| Lease acquire, event bridge | 20 s | 20 s | Every 10 s |
| Lease renewal | What is left of the lease, at most 20 s | The same | Every 5 s for maintenance and 2.5 s for the event bridge |
| Lease release | 5 s | 5 s | None, and the lease expires after 30 s |
| Repository creation | 10 s | 60 s | Each write up to 3 times |
| Organization creation | 10 s | 60 s for the audit event, then 60 s for the organization | Each write up to 3 times |
| Audit event | 10 s | 60 s, or the limit of its operation | Up to 3 times |
| Token revocation | 30 s | 30 s | Until the limit |
| Token revocation refresh | 10 s | 10 s | The next request with a token |
| Browser session create, token, end and write access | 30 s, or 10 s for the audit event and the logout marker | 30 s | The audit event and the logout marker up to 3 times, the session record never |
| Signing key revocation | 10 s | 30 s for each object | Each write up to 3 times |
| Storage API browse and download | 30 s | 30 s | None beyond those of every read |
| Startup: store probe, signing keys, token revocations | 30 s | 30 s each | The pod exits, and Kubernetes restarts it |

- Retries count the requests after the first.
- After a write with an unknown outcome, margit reads the object back before it writes again.
  It repeats that read until the limit of the whole operation, waiting 50 ms at first and at most 2 s.
- A fetch or push has no limit of its own while it downloads a repository.
  It ends when the client disconnects or a store request fails.

### Tested stores

| Store | Tested |
|---|---|
| versitygw | Every pull request |
| fake-gcs-server | Every pull request |
| SeaweedFS, RustFS | Pull requests that change the store code ([ADR 0006](adr/0006-backend-matrix.md)) |
| Ceph RGW, without versioning | By hand on 2026-12-17, not in CI |
| AWS S3 | Not tested in CI |
| Google Cloud Storage | By hand on 2026-12-15, not in CI |

Google Cloud Storage limits how often one object is written, so it takes fewer pushes per repository than S3.
See [Sizing](#sizing) before you choose it for a busy repository.
AWS S3 is the reference for the conditional-write semantics that margit relies on, but no automated run covers it ([Spec 2](spec/02-object-store.md)).
Ceph RGW 20.2.5 loses concurrent pushes when the bucket has versioning or object lock ([#543](https://github.com/KimNorgaard/margit/issues/543)), and a pod refuses to start on such a bucket when its probe detects that.
Garage is reported to ignore some conditional headers (unverified).
MinIO's community edition was archived in 2026.
versitygw's posix backend on btrfs can leave an object out of a listing while it is replaced, so keep its directory on ext4 or tmpfs ([Spec 2](spec/02-object-store.md#72-tested-backends)).

### Credentials

- **S3** uses the AWS SDK's default chain: environment variables, web identity (EKS IRSA), the container credentials endpoint (EKS Pod Identity), and the shared config files.
  Set `AWS_REGION`.
  For an S3-compatible store, set `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` from a Secret.
- **GCS** uses Application Default Credentials, such as GKE Workload Identity Federation, with the `devstorage.read_write` OAuth scope.

The credentials need to get, put, list and delete objects in the bucket.
Maintenance deletes objects, so read and write alone aren't enough.
On S3 that is `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` and `s3:ListBucket`.
On GCS, `roles/storage.objectUser` on the bucket covers it (not tested).

Give the bucket to margit alone, with no lifecycle rule that expires current objects.
Never turn on versioning or object lock on Ceph RGW, because concurrent pushes are then lost ([#543](https://github.com/KimNorgaard/margit/issues/543)).
On other stores, turn on versioning to be able to restore a repository, and expire noncurrent versions, because otherwise the objects that GC deletes keep using space.
[recovery.md](recovery.md) describes versioning, backups and restores.
Anyone with write access to it can change any repository, and anyone with read access can read every repository, private ones included.
The key layout is in [Spec 3](spec/03-bucket-layout.md).

## Keys and secrets

margit uses two kinds of keys.
Signing keys sign WAL entries, audit events and endorsements, and anyone can verify them from the public keys in the bucket.
Token keys MAC access tokens, and only margit verifies them.
Both kinds are identified by key IDs that are computed from the keys, never assigned.
[Cryptography](cryptography.md) lists every algorithm and key, and how to build for FIPS 140-3.

### Signing keys

`-signing-key-dir` holds two PKCS#8 PEM files, `ml-dsa-87.pem` and `ecdsa-p384.pem` ([ADR 0012](adr/0012-signing.md)).
Every pod uses the same pair.
Generate them with OpenSSL 3.5 or later, because Go only parses seed-only ML-DSA keys:

```sh
openssl genpkey -algorithm ML-DSA-87 -provparam ml-dsa.output_formats=seed-only -out ml-dsa-87.pem
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out ecdsa-p384.pem
```

Compute each key ID, the SHA-384 of the public key's DER:

```sh
openssl pkey -in ml-dsa-87.pem -pubout -outform DER | openssl dgst -sha384 -r | cut -d' ' -f1
```

| Flag | Default | Meaning |
|---|---|---|
| `-signing-key-dir` | none, required | Directory with the two private keys |
| `-trusted-key-ids` | none, required | Comma-separated key IDs whose signatures count, the pod's own included |
| `-revoked-key-ids` | empty | Comma-separated key IDs of compromised keys, trusted only for endorsed messages |

- A pod refuses to start if its own key IDs aren't in `-trusted-key-ids`, or if an ID is in both lists.
- At startup a pod adds its public keys to `auth/signing-keys` in the bucket and records each key it adds in the audit log.
- Keep a retired key's ID in `-trusted-key-ids` for as long as data it signed exists, which with today's retention is forever.

Rotate signing keys in two rollouts ([Spec 7 §8](spec/07-signatures.md#8-rotation)):

1. Add the new key IDs to `-trusted-key-ids` and roll out, with the old private keys still mounted.
1. Replace the private keys in the Secret and roll out again.
1. If you use [signer keys](#signer-keys), run `margit-store signer-keys sign` in a new pod.

One rollout that does both lets a new pod sign entries that old pods don't trust yet, and the old pods reject those entries until they restart.

If you ever initialized the [account directory](#initialize-the-account-directory), the retired pair may have signed `auth/accounts`, its audit intents and its records in the archive bucket:

- Keep both old key IDs in `-trusted-key-ids`, also for `margit-store account` commands.
  Without them, pods can't confirm the directory and people lose access.
- Rotation doesn't sign the live directory or its archive records again, and no command signs them again within the epoch.
  Only later changes get signatures by the new pair.
  The `account resign` of [ADR 0079](adr/0079-storage-account-directory.md) isn't built.
- Don't use `margit-store account recover` to retire the old IDs.
  It signs the first generation of a new epoch with the mounted keys, but it doesn't change older archive records, and it needs every key that signed the current epoch to be trusted.

If you suspect that a key is compromised, don't treat the change as a routine rotation.

A compromised key is revoked, not retired ([ADR 0031](adr/0031-signing-key-revocation.md), [Spec 7 §9](spec/07-signatures.md#9-revocation)).
If you ever initialized the account directory, read [Compromised keys and the account directory](#compromised-keys-and-the-account-directory) before the first step.

1. Rotate to new keys as above, so no pod signs with the compromised pair.
   Don't run `margit-store signer-keys sign` yet, because it would sign a forged object with the new keys.
1. In a pod, run `margit-store key revoke -key-ids <ml-dsa-id>,<ecdsa-id> -before <RFC 3339 time>` with the pod's store and key flags, and without `-write`.
   It reports what the pair signed before and after `-before`.
1. Choose `-before` from the report and run it again with `-write`.
   It writes an audit event and the endorsements of the messages signed before that time.
1. If you use [signer keys](#signer-keys), decide whether to trust the live object.
   If the holder of the compromised keys could write to the bucket, [restore the signer keys](recovery.md#restore-the-signer-keys) in the next rollout.
   Otherwise run `margit-store signer-keys sign` in a new pod now.
   Without either, pods refuse the object after the next step.
1. Move both IDs from `-trusted-key-ids` to `-revoked-key-ids` on every pod and roll out.

After the rollout, pods refuse a repository whose newest WAL entry the revoked pair signed without an endorsement, because they can't tell it from a forgery ([ADR 0052](adr/0052-signed-state-hash.md)).
Such a repository can't be fetched or pushed, and `margit_manifest_refused_total` rises.
The report lists each message left without an endorsement as `not endorsed <scope>: <key>`, where the scope of a WAL entry is its repository ID.
A repository's newest entry ends with `newest entry: pods will refuse the repository`.
Check for those lines before you choose `-before`.
margit has no way to bring such a repository back yet.
Point-in-time restore ([#34](https://github.com/KimNorgaard/margit/issues/34)) will commit a state from before the compromise, signed with a trusted key.

#### Compromised keys and the account directory

Revocation has no way to keep account directory signatures valid.
`key revoke` neither reports nor endorses the signatures on `auth/accounts` and in the archive, and an endorsement of an account's audit intent doesn't cover the directory.
Once the IDs are in `-revoked-key-ids`, pods and `account recover` refuse a live directory or a record of the current epoch that the pair signed.

On suspicion, before you rotate:

1. Set up the fence in step 1 of [Run the recovery](recovery.md#run-the-recovery), which [closes accounts](#close-accounts) on every pod.
   Do only that step, and keep the fence.
   An open pod could accept a directory that the holder of the key forged, and export it to the archive.
1. Keep `auth/accounts`, the account events under `audit/`, the archive, the pins and the [evidence from outside both buckets](recovery.md#keep-the-evidence-current) unchanged for the investigation.
   Suspend any job or lifecycle rule that would expire old versions of them.
1. Revoke the pair with the steps above, with accounts closed in every rollout.
   Service accounts and anonymous reads keep working, except on the repositories that pods refuse.
   If you have to [restore the signer keys](recovery.md#restore-the-signer-keys), all Git access stops until the pods start again, because the restore needs every storage pod stopped.

You can reopen accounts only if independent evidence shows that no compromised key signed the live directory, an archive record of the current epoch or one of their audit intents.
If a recovery started the current epoch, the evidence must also show that it completed before the compromise.
Signatures in an earlier epoch then don't block reopening, because pods replay the archive from the pinned start of the current one.
Meet the conditions in [Close accounts](#close-accounts) before you reopen, and keep the compromised IDs in `-revoked-key-ids`.
The fence revoked the pods' archive credentials, so issue new ones and start the new pods with them in `-archive-credentials-file`.

In every other case, or if the evidence leaves a doubt, leave accounts closed.
No released command can reopen a directory whose current epoch has signatures by a compromised key, and [`account recover` refuses it](recovery.md#what-the-command-refuses).
Nobody can then sign in or use a human token until margit has a procedure for this, even if the evidence shows which generations are older than the compromise.

Don't do any of these to restore access:

- Run `account recover` while the pair is still trusted, because it would sign possibly forged data with the new keys.
- Move a revoked ID back to `-trusted-key-ids`.
- Run `account init` again, or delete `auth/accounts` or archive records.
- Remove the account flags, because pods then accept the credentials of suspended people.

### Token keys

`-token-key-dir` holds HMAC keys, one per file, 32 to 128 bytes each ([ADR 0022](adr/0022-access-tokens.md)).
Files whose names start with `.` are skipped, so a mounted Secret works as is.
Every key in the directory verifies tokens, so the Secret is the trust list.

```sh
head -c 48 /dev/urandom > token-key-1
{ printf 'margit.v1.TokenKeyID\0'; cat token-key-1; } | openssl dgst -sha384 -r | cut -d' ' -f1
```

The second command prints the key ID that `-token-issue-key-id` and `token issue -key-id` take.

| Flag | Default | Meaning |
|---|---|---|
| `-token-key-dir` | none, required | Directory with the HMAC keys |
| `-token-issue-key-id` | empty | Key that signs human tokens and tokens issued through the Storage API |

Without `-token-issue-key-id`, the Storage API answers token issue requests with 501.

Rotate token keys like this:

1. Add the new key to the Secret and roll out.
1. Point `-token-issue-key-id` at it, and issue new service-account tokens with it.
1. Remove the old key once every token it signed has expired or been replaced, at most 366 days later.

Removing a key immediately invalidates every token it signed.
It also ends every browser session it signed, and those last at most 8 hours.

## Cache volume

Each pod keeps a bare copy of each repository it serves under `-cache-dir` ([ADR 0016](adr/0016-local-cache.md)).
The cache is disposable: a pod deletes every cached repository at startup, because a crash can leave one half written.

| Flag | Default | Meaning |
|---|---|---|
| `-cache-dir` | `/var/lib/margit/repos` | Cache directory, the same path on every pod |
| `-cache-max-bytes` | `0` | Budget for cached repositories, above which the least recently used are evicted, `0` for no eviction |
| `-max-pushes` | `4` | Pushes that may run at once on this pod |
| `-max-reads` | `16` | git processes that [fetches and Storage API requests](#fetches) may run at once on this pod |

### Volume type

- Use an `emptyDir` with a `sizeLimit`, or a per-pod `ReadWriteOnce` volume from a StatefulSet's `volumeClaimTemplates`.
- Never mount one volume in two pods, such as a `ReadWriteMany` volume.
  Each pod deletes the whole cache at startup, and the repository lock that keeps git's files consistent is per pod.
- A persistent volume adds capacity and nothing else, because the cache is emptied on every start.
- Use the same `-cache-dir` on every pod.
- The directory must be writable by UID 65532.
  Set `fsGroup: 65532` for volumes that need it.
- The volume must allow executing files, because git runs margit's `pre-receive` hook from it.
  On a `noexec` mount git skips the hook, and a push is reported as accepted but never committed ([#370](https://github.com/KimNorgaard/margit/issues/370)).
  A Kubernetes `emptyDir` allows it, but Docker's `--tmpfs` is `noexec` unless you add `exec`.

### Sizing

Set `-cache-max-bytes` in production.
Without it the cache grows until the volume is full, and the kubelet evicts a pod whose `emptyDir` exceeds its `sizeLimit`.

The budget counts cached repositories only.
Spooled push bodies, the copies that compactions build and the copy that `margit admin verify --git` checks also live on the volume ([ADR 0037](adr/0037-cache-eviction.md), [ADR 0039](adr/0039-concurrent-sweeps.md), [ADR 0073](adr/0073-git-check-in-verify.md)), so size the volume for all of them:

```text
sizeLimit ≥ -cache-max-bytes + -max-pushes × 4 GiB + (-max-compactions × 2 + 1) × the largest repository
```

A push holds its spooled body of up to 2 GiB while git writes about as much into the repository, and each compaction holds a copy of a repository plus the pack it builds.
Each pod runs one git check at a time, which holds one copy.
For example, a 20 GiB budget, the default 4 pushes, the default 2 compactions and a largest repository of 1 GiB need a `sizeLimit` of at least 41 GiB.
margit can't derive a default, because `statfs` on an `emptyDir` reports the node's filesystem.

When the volume is full:

- A pod keeps serving the repositories it has cached and stays ready.
- A fetch of a repository that doesn't fit fails with `500`.
- A push fails, either with `500` or with `unpacker error`, and changes nothing.
  It works again once there is room.
- With a budget below the volume's size, the next download evicts what it needs.
  Without one, nothing evicts the repositories already cached.
  Restart the pod, which empties the cache.
- A download that fills the volume removes the packs it wrote, and those left by earlier failed downloads of the same repository.

A budget smaller than the repositories a pod serves turns most requests into full downloads.
`margit_cache_evictions_total` rising at close to the request rate shows that.
A pod with an empty cache downloads a repository's whole pack set before its first answer, which [performance.md](performance.md#cold-cache) measures.

```yaml
containers:
  - name: margit
    args: [serve, -cache-max-bytes=21474836480, ...]
    volumeMounts:
      - name: cache
        mountPath: /var/lib/margit/repos
volumes:
  - name: cache
    emptyDir:
      sizeLimit: 41Gi
```

## Networking

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `:8080` | Git, the Storage API, OIDC login and the web UI's session endpoints |
| `-admin-listen` | `:8081` | Probes and metrics |
| `-trace-collector` | none | In-cluster HTTPS origin for [request tracing](#request-tracing) |
| `-trace-ca-file`, `-trace-cert-file`, `-trace-key-file` | none | Dedicated CA bundle, client certificate chain and matching private key, all in PEM files |
| `-trace-percent` | `1` | Percentage of requests to sample when tracing is on, from 1 to 100 |
| `-gitea-status` | off | [Gitea commit statuses](#gitea-commit-statuses) under `/api/v1/` |
| `-public-url` | empty | margit's external URL, `https://host[:port]`, required with `-oidc-issuer` or `-webhooks` and refused otherwise |
| `-review-forge-url` | empty | The forge's external URL, which turns on the [approval page](#approval-page) |
| `-browser-merge` | `false` | Turns on [merge confirmation](#merge-confirmation). Needs `-review-forge-url` and `-forge-clients-file` |

- Pods serve plain HTTP.
  Terminate TLS at the ingress or gateway.
- Clients address a repository at `/<org>/<repo>`, with or without `.git`.
  The Storage API uses `/-/api/v1/` and the optional Gitea routes use `/api/v1/`.
  OIDC login is under `/-/auth/`, the web UI's session endpoints under `/-/sessions`, and the [approval page](#approval-page) under `/-/review/`.
- Route only `-listen` through the ingress.
  The admin listener has no authentication, so restrict it to the scraper and the kubelet with a NetworkPolicy.
  The one of `margit-forge` is off by default and needs [a policy of its own](#forge-metrics).
- Allow request bodies of up to 2 GiB and request times long enough for the largest clone and push.
  Git sends a push as one `POST`.

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: margit
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: margit
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ingress-nginx
      ports:
        - port: 8080
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
      ports:
        - port: 8081
```

In-cluster clients, such as Flux's source-controller, need a rule of their own if they reach the Service directly instead of through the ingress.
Kubelet probes come from the node, and most network plugins allow them regardless of NetworkPolicy, but check yours.

### Ports and outbound connections

The diagram shows which side opens each connection.
The [threat model](threat-model.md#data-flow) describes the trust boundaries they cross.

```mermaid
flowchart LR
    client[git, margit CLI, browser]
    idp[Identity provider]
    ingress[Ingress]
    scraper[Scraper, kubelet]
    subgraph pod[Storage pod]
        main["-listen :8080"]
        admin["-admin-listen :8081"]
        serve[margit-store serve]
    end
    store[Object store]
    creds[Cloud credential endpoint]
    recv[Webhook receivers]
    collector[Trace collector]

    client -- HTTPS --> ingress
    ingress -- HTTP --> main
    scraper -- HTTP --> admin
    client -- HTTPS --> idp
    main --- serve
    admin --- serve
    serve -- HTTPS --> store
    serve -- "HTTP or HTTPS" --> creds
    serve -- HTTPS --> idp
    serve -- "HTTP or HTTPS" --> recv
    serve -- "Mutual TLS" --> collector
```

A pod listens on two TCP ports, and neither uses TLS.

| Port | Flag | Opened by | Authentication |
|---|---|---|---|
| 8080 | `-listen` | Ingress, in-cluster clients | Access token, or anonymous for public repositories. The login endpoints take none, the [approval page](#approval-page) takes only its own cookie, and `/-/sessions` takes the web UI's session secret. The [active accounts routes](#active-accounts-route) take the reviewer secret besides an access token or the session secret. The routes for registrations take a [forge client](#forge-clients) credential besides an access token or the session secret. |
| 8081 | `-admin-listen` | Kubelet, scraper | None |

The `pre-receive` hook reaches the server over a Unix socket in the cache directory.
Pods open no connections to each other and coordinate through the object store.

A pod opens these connections:

| Destination | Port | Protocol | When |
|---|---|---|---|
| S3 | 443, or the port in the endpoint URL | HTTPS. An endpoint URL can also be `http`, so give it an `https` one. | Always with `-store=s3` |
| `storage.googleapis.com` | 443 | HTTPS | Always with `-store=gcs` |
| AWS STS | 443 | HTTPS | S3 with web identity (EKS IRSA) |
| `169.254.170.23` or `fd00:ec2::23` | 80 | HTTP, link-local | S3 with EKS Pod Identity |
| `169.254.169.254`, or `fd00:ec2::254` with the AWS SDK in IPv6 mode | 80 | HTTP, link-local | GCS with credentials from the metadata server, and S3 when no other AWS credentials are configured |
| Google token endpoint, such as `oauth2.googleapis.com` | 443 | HTTPS | GCS with a credentials file |
| OIDC issuer, and the token and JWKS endpoints its discovery document names | 443, or the port in the URL | HTTPS only | With `-oidc-issuer`: discovery at startup, the token endpoint at each browser login, and the JWKS at a login when the cached keys are over 15 minutes old or don't match |
| Webhook receivers | The port in each `url` | HTTP or HTTPS | With `-webhooks`: after a push, and on retries |
| [Trace collector](#request-tracing) | 443 or the configured port | HTTPS with mutual TLS | With `-trace-collector` |
| Cluster DNS | 53 | UDP and TCP | To resolve the names above |

- The S3 endpoint URL comes from `-s3-endpoint`, then from the AWS SDK's own settings, such as `AWS_ENDPOINT_URL_S3` and `AWS_ENDPOINT_URL`.
  `AWS_ENDPOINT_URL` moves STS too.
- The token and JWKS endpoints can be on other hosts than the issuer.
  Read them from `<issuer>/.well-known/openid-configuration`.
- margit follows no redirect from the IdP, a webhook receiver or the trace collector.
- HTTPS connections verify the server's certificate, by default against the system's root certificates.
- The connections honor `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`, apart from those to the GCP metadata server and the trace collector.
  With a proxy set, list the AWS link-local addresses and in-cluster receivers in `NO_PROXY`.
- `git` processes can open no network socket ([Git sandbox](#git-sandbox)).
- `margit-store token` and `margit-store key revoke` open the object store connections only.
  `margit-store review enable` also connects to the backup bucket of the account directory.
- The `margit` CLI connects to storage, to the IdP for login and token refresh, and to the forge for `margit pr` commands.
  All use HTTPS, except that the CLI accepts `http` for storage on a loopback address.
  `margit pr open`, `refresh`, `comment`, `assign`, `unassign`, `close`, `edit`, `merge` and `retry` require HTTPS for both hosts even on loopback.

The NetworkPolicy above restricts ingress only.
To restrict egress as well, add `Egress` to its `policyTypes` and allow the rows that apply.
A NetworkPolicy matches addresses and not host names, and network plugins differ in how they treat link-local addresses, so check yours.

### Routing by repository

Routing is optional.
Any pod answers any request correctly, and a pod with a cold cache downloads the repository first.
Sending each repository's requests to the same pod raises the cache hit rate, so each pod caches only its share of the repositories.

The hash key must be the first two path segments, `/<org>/<repo>`.
A fetch is a `GET .../info/refs` and a `POST .../git-upload-pack`, and hashing the full path or URI sends them to different pods.
Strip `.git` from the key, or keep clients on one URL form, so that `/<org>/<repo>` and `/<org>/<repo>.git` land on the same pod.
Use consistent hashing, so that scaling the Deployment moves only a share of the repositories.

None of the configurations below have been tested against margit.

| Implementation | Path prefix hashing | Source |
|---|---|---|
| ingress-nginx | With an `http-snippet` `map` and `upstream-hash-by` | [annotation](https://github.com/kubernetes/ingress-nginx/blob/main/internal/ingress/annotations/upstreamhashby/main.go), [balancer](https://github.com/kubernetes/ingress-nginx/blob/main/rootfs/etc/nginx/lua/util.lua) |
| HAProxy | `balance uri depth 2` with `hash-type consistent` | [configuration.txt](https://github.com/haproxy/haproxy/blob/master/doc/configuration.txt) |
| Envoy | Route `hash_policy` on `:path` with `regex_rewrite` | [route_components.proto](https://github.com/envoyproxy/envoy/blob/main/api/envoy/config/route/v3/route_components.proto) |
| Envoy Gateway | Only through an `EnvoyPatchPolicy` with the Envoy config above | [loadbalancer_types.go](https://github.com/envoyproxy/gateway/blob/main/api/v1alpha1/loadbalancer_types.go) |
| Istio | Only through an `EnvoyFilter` with the Envoy config above (unverified) | [DestinationRule](https://istio.io/latest/docs/reference/config/networking/destination-rule/) |
| Traefik | No | [load balancing](https://doc.traefik.io/traefik/reference/routing-configuration/http/load-balancing/service/) |
| Gateway API | No; `sessionPersistence` (GEP-1619) pins by cookie or header, not by request path | [GEP-1619](https://gateway-api.sigs.k8s.io/geps/gep-1619/) |

**ingress-nginx** was retired in March 2026 and gets no further releases.
Its `upstream-hash-by` annotation takes only variable names, so a `map` in the controller ConfigMap's `http-snippet` derives the key.
nginx evaluates a `map` when the variable is read, so the Lua balancer sees the key (inferred from the source).
Don't set `upstream-hash-by-subset`, which spreads each key over several pods.

```yaml
# ingress-nginx controller ConfigMap
data:
  http-snippet: |
    map $uri $margit_repo {
      "~^/(?<k>[^/]+/[^/]+?)(\.git)?/" $k;
      default $uri;
    }
---
# Ingress
metadata:
  annotations:
    nginx.ingress.kubernetes.io/upstream-hash-by: "$margit_repo"
```

**HAProxy** hashes the first two path segments, `/<org>/<repo>`, with `balance uri depth 2`, and ignores the query.
It doesn't strip `.git`.
Whether HAProxy Ingress's `balance-algorithm` key accepts `uri depth 2` is unverified.

**Envoy** can hash a rewritten header, and `:path` is a header to it.
That the lookup works on the `:path` pseudo-header is inferred, not tested:

```yaml
hash_policy:
  - header:
      header_name: ":path"
      regex_rewrite:
        pattern:
          regex: '^/([^/]+)/([^/?]+?)(?:\.git)?(?:[/?].*)?$'
        substitution: '\1/\2'
```

The route's cluster needs `lb_policy: RING_HASH` or `MAGLEV`.
Envoy Gateway's `BackendTrafficPolicy` consistent hash takes a header, a cookie, a query parameter or the source IP, with no rewrite, so it can't express this without `EnvoyPatchPolicy`, which is off by default.

## Probes and shutdown

The admin listener serves `/livez`, `/readyz` and `/metrics` ([Spec 12](spec/12-operations.md)).
It opens before startup and closes after the Git listener has drained.

| Path | `200` | `503` |
|---|---|---|
| `/livez` | Always | Never |
| `/readyz` | Startup has finished and the Git listener is open | Before that |

- Startup checks the keys, empties the cache, probes the store, publishes the signing keys and creates the token revocations.
  With `-oidc-issuer`, it first fetches the issuer's discovery document, so a pod can't start while the IdP is unreachable.
  A pod with [closed accounts](#close-accounts) skips that step.
  A pod that fails any step exits, so it never turns ready.
- No probe reads the store.
  A store outage leaves pods ready, and requests fail with errors that the store metrics explain, instead of every endpoint leaving the Service at once.
- `/livez` passes while startup waits on the store, so no startup probe is needed.
- On SIGTERM the pod stops accepting connections and waits for running requests to finish.
  Set `terminationGracePeriodSeconds` to cover the longest clone or push.
  The pod also releases any lease it holds, so the next holder takes over without waiting for the lease to expire.
- `/readyz` doesn't change on SIGTERM.
  Add a `preStop` sleep so the Git listener stays open until every proxy has dropped the pod.

```yaml
containers:
  - name: margit
    ports:
      - name: http
        containerPort: 8080
      - name: admin
        containerPort: 8081
    livenessProbe:
      httpGet:
        path: /livez
        port: admin
    readinessProbe:
      httpGet:
        path: /readyz
        port: admin
    lifecycle:
      preStop:
        sleep:
          seconds: 10
terminationGracePeriodSeconds: 300
```

The `sleep` action needs Kubernetes 1.30 or later.

## Metrics

`/metrics` serves the Prometheus text format.
No label carries a repository, organization, principal or URL, so the series count is small and fixed.

| Metric | Type | Watch for |
|---|---|---|
| `margit_store_request_duration_seconds{method,code}` | histogram | `code="error"` and 5xx during a store outage, and `PUT` 412s on S3 as write conflicts |
| `margit_pushes_total{result}` | counter | `conflict` from contention, `busy` when push slots run out, `unknown_outcome` and `error` |
| `margit_push_retries_total` | counter | Contention before it shows as `conflict`: a push that loses the manifest CAS to a push on other refs retries up to 5 times within 10 seconds ([ADR 0043](adr/0043-disjoint-cas-retry.md)) |
| `margit_cache_size_bytes` | gauge | Approaching the volume's `sizeLimit` |
| `margit_cache_evictions_total` | counter | A rate close to the request rate |
| `margit_cache_evicted_bytes_total` | counter | Bytes downloaded again after eviction |
| `margit_cache_corrupt_total` | counter | Any increase: a cached file changed on the pod's disk, so check the node. The pod fetches the file again ([ADR 0061](adr/0061-cache-checks.md)) |
| `margit_webhook_backlog_entries{webhook}` | gauge | Growth, which means a receiver is failing or slower than the pushes |
| `margit_eventbridge_sweep_duration_seconds` | histogram | Sweeps longer than the 10-second interval |
| `margit_compaction_duration_seconds` | histogram | Long compactions, which keep queued repositories waiting when every `-max-compactions` slot is busy |
| `margit_manifest_refused_total` | counter | Any increase: a corrupt manifest, one written outside margit, or one restored from a backup ([ADR 0052](adr/0052-signed-state-hash.md), [ADR 0060](adr/0060-corrupt-metadata.md)) |
| `margit_push_duration_seconds{result}` | histogram | Slow pushes. The time includes the client's upload |
| `margit_fetch_duration_seconds{request,result}` | histogram | Slow fetches. The time includes the client's download |
| `margit_queue_depth{queue}` | gauge | Requests that wait for a push turn, a push slot or a read slot |
| `margit_queue_wait_seconds{queue,result}` | histogram | `result="timeout"`, which the client saw as `429` |
| `margit_cache_lock_wait_seconds{mode,result}` | histogram | Pushes and fetches of one repository that hold each other up |
| `margit_cache_lock_hold_seconds{mode}` | histogram | Long `exclusive` holds, which block every fetch of that repository on the pod |
| `margit_cache_reconcile_duration_seconds{result}` | histogram | Slow `updated` reconciles, which download packs |
| `margit_git_process_duration_seconds{command}` | histogram | Which git command takes the time |
| `margit_wal_publish_duration_seconds{result}` | histogram | Slow commits to the store, and `unknown_outcome` |
| `margit_manifest_cas_attempts_total{operation,result}` | counter | `conflict`, by the kind of write that lost |
| `margit_store_operations_total{operation,workload}` | counter | Which work reads and writes the bucket |
| `margit_review_request_duration_seconds{operation,result}` | histogram | `denied`, `unknown_outcome` and `error` for approvals and merges |
| `margit_trace_spans_dropped_total{reason}` | counter | [Trace losses](#request-tracing) from `active_limit`, `span_limit`, `sealed` or `queue_full` |

Only the pod that holds the webhook lease reports `margit_webhook_backlog_entries`, so a dashboard takes the maximum over pods.
[Spec 12](spec/12-operations.md#5-metrics) defines each metric, its label values and its buckets.

### Find where the time goes

Start with the 95th percentile of the pushes or fetches, then look at the parts.
These durations nest, so compare them and don't add them up ([Spec 12](spec/12-operations.md#516-durations-that-overlap)).

```promql
histogram_quantile(0.95, sum by (le) (rate(margit_push_duration_seconds_bucket[5m])))
histogram_quantile(0.95, sum by (le, request) (rate(margit_fetch_duration_seconds_bucket[5m])))
```

| Cause | Sign | Query |
|---|---|---|
| Queueing | Waits grow, and the depth stays above 0 | `histogram_quantile(0.95, sum by (le, queue) (rate(margit_queue_wait_seconds_bucket[5m])))` and `sum by (queue) (margit_queue_depth)` |
| Cache lock | Waits for the lock grow | `histogram_quantile(0.95, sum by (le, mode) (rate(margit_cache_lock_wait_seconds_bucket[5m])))` |
| Downloads to the cache | `updated` reconciles are slow or frequent | `sum by (result) (rate(margit_cache_reconcile_duration_seconds_sum[5m]))` |
| git | One command takes most of the time | `sum by (command) (rate(margit_git_process_duration_seconds_sum[5m]))` |
| Object store | Publications and single requests are slow | `histogram_quantile(0.95, sum by (le) (rate(margit_wal_publish_duration_seconds_bucket[5m])))` and `histogram_quantile(0.95, sum by (le, method) (rate(margit_store_request_duration_seconds_bucket[5m])))` |
| Contention on the manifest | A growing share of the writes lose | `sum by (operation) (rate(margit_manifest_cas_attempts_total{result="conflict"}[5m]))` |
| Client's network | The push or fetch is slow and none of the above is | |

Tell the queues apart before you change a flag.

- A long `push_turn` wait means that several pushes go to one repository, and `-max-pushes` doesn't help.
- A long `push_slot` wait means that pushes to different repositories fill the pod, so raise `-max-pushes` or add pods.
- A long `read_slot` wait means that git processes for reads fill the pod, so raise `-max-reads` or add pods.

`receive-pack` includes the publication of the push, and `upload-pack` includes the client's download, so neither alone shows that git is slow.

### Measure a pipeline or a poller

These queries give the latency, the retries and the store traffic of a test run with CI pipelines or with clients that poll for changes.
Run each at the end of the run, with the length of the run in place of `30m`.

The series of a histogram appears with its first observation, and `increase()` and `rate()` can't see the step from no series to 1.
They therefore miss the first event of each label value on each pod, which matters most for rare results such as a timeout.
To count that event too, take the value of a series that is newer than the window as it is, and `increase()` for the others.
The query for `429` below does this, and the same form works for any `_count`, `_sum` or `_bucket` series.
This form assumes continuous scraping.
If a scrape outage covers the `offset` timestamp, an existing series looks new, and the query can count every event since the pod started.
The other histogram queries below can miss the first event, so use that form for them when a run has few requests.
The counters below start at 0 and don't need it.

| Measure | Query |
|---|---|
| Push latency | `histogram_quantile(0.95, sum by (le) (increase(margit_push_duration_seconds_bucket{result="committed"}[30m])))` |
| Fetch and poll latency | `histogram_quantile(0.95, sum by (le, request) (increase(margit_fetch_duration_seconds_bucket{result="ok"}[30m])))` |
| Requests by result | `sum by (result) (increase(margit_push_duration_seconds_count[30m]))` and `sum by (request, result) (increase(margit_fetch_duration_seconds_count[30m]))` |
| Refused with `429` | `sum by (queue) ((margit_queue_wait_seconds_count{result="timeout"} unless margit_queue_wait_seconds_count{result="timeout"} offset 30m) or increase(margit_queue_wait_seconds_count{result="timeout"}[30m]))` |
| Push retries | `sum(increase(margit_push_retries_total[30m]))` |
| Lost manifest writes | `sum by (operation) (increase(margit_manifest_cas_attempts_total{result="conflict"}[30m]))` |
| Store operations by work | `sum by (workload, operation) (increase(margit_store_operations_total[30m]))` |
| Store HTTP requests | `sum by (method, code) (increase(margit_store_request_duration_seconds_count[30m]))` |

With Git protocol version 2, which current git clients use by default, a poll with `git ls-remote` is a fetch with `request="ls_refs"`.
A fetch that finds nothing new is one too, because git lists the refs first and then stops.
With version 0 or 1, the refs come in the ref advertisement, which `margit_fetch_duration_seconds` leaves out.
Such a poll doesn't appear in that metric at all, so measure its latency in the client.
Its store operations still count under `fetch`.
A pipeline's clones and pushes count under `fetch` and `push`, and only its check reports under `check_report`.
No metric has the latency of a check report, so measure that in the client.
The metrics cover the whole pod, so run nothing else against it during a measurement.

### Approvals and merges

`margit_review_request_duration_seconds` counts and times approvals, withdrawals, merges and merge cancellations.

```promql
sum by (operation, result) (
  (margit_review_request_duration_seconds_count unless margit_review_request_duration_seconds_count offset 1h)
  or increase(margit_review_request_duration_seconds_count[1h])
)
```

The first part counts the first approval or merge with a result on a pod, which [`increase()` alone misses](#measure-a-pipeline-or-a-poller).
Use the same form in an alert on `unknown_outcome` or `error`, or the first one doesn't fire it.
A scrape outage 1 hour earlier can make such an alert fire falsely, because the query may then count [every event since the pod started](#measure-a-pipeline-or-a-poller).

`replayed` is a repeated request that got the result of the first one, so don't count it as another approval or merge.
A merge that ended as `unknown_outcome` and then as `replayed` may have committed without a `committed` in this metric.
`denied` is a refusal by a rule or by missing access.
A repository whose marker doesn't match the pod's marker file refuses every request this way, so check [the marker file](#review-markers) if nothing but `denied` appears.
The forge sends each merge once and cancels it if it finds no receipt after 15 minutes, so a refused merge shows up later as a `merge_cancellation`.
[Forge metrics](#forge-metrics) shows how to read these results next to those of the forge.

### Logs

Pods log JSON to stderr.

A pod logs a warning for each request it refuses:

- `credentials refused` gives the reason, and the subject and token ID when margit signed the token.
- `request denied` gives the subject and token ID of a valid token without access.

Both carry `route` and `request_id`.
`route` is the pattern of the matched route, such as `GET /{org}/{repo}/info/refs`.
It doesn't name the organization or repository, because the client chooses the path.
`request denied` also carries `repo`, the [repository's ID](recovery.md#find-the-repository-id), if the pod had resolved it.
It is missing for a name that doesn't exist and for routes that look up no repository before the check, such as `verify` and `usage`.
Anonymous requests aren't logged, because git sends its first request without credentials.
Git and the Storage API each log at most 60 such lines a minute for credentials that don't verify, and 60 for tokens that margit signed, of which 10 for each token.
The first line of a later minute has `suppressed`, the number of lines left out before it for all tokens or credentials of its kind.

## Request tracing

Tracing is off by default, with no exporter or collector connection.
Setting any tracing flag requires the collector origin and all three files.
Add the same tracing flags to `margit-store serve`, `margit-forge serve` or both.

```sh
margit-forge serve -storage-url=https://git.example.com \
  -trace-collector=https://collector.monitoring.svc:4318 \
  -trace-ca-file=/trace/ca.pem \
  -trace-cert-file=/trace/client.pem \
  -trace-key-file=/trace/client-key.pem
```

Give each server a dedicated read-only Secret and require the collector to verify the client certificate.
Use an HTTPS origin without a trailing slash.
Each server checks the collector's name against only the supplied CAs and posts OTLP protobuf to `/v1/traces`.
The exporter ignores proxy and `OTEL_*` environment settings.
Each server reads the files at startup and refuses incomplete or malformed settings.
Replace the files and restart the server to rotate credentials.
Expired certificates stop export at the handshake.

Keep the traces and collector inside the cluster.
Add this rule to each tracing pod's NetworkPolicy `egress` list, with `Egress` in `policyTypes`.
Allow DNS and each server's other destinations separately.
A policy allowing all egress would defeat this restriction.

```yaml
- to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: monitoring
      podSelector:
        matchLabels:
          app.kubernetes.io/name: collector
  ports:
    - protocol: TCP
      port: 4318
```

Restrict collector ingress to authorized senders and keep trace access private.
Each server samples independently at 1% by default.
Reserve `-trace-percent=100` for isolated trials.
The servers share no trace ID and put no request data or SQL in traces ([Spec 12](spec/12-operations.md#8-request-tracing)).
Timing and results can still reveal activity.

Storage traces pushes, fetches, ref listings, advertisements, approvals and merges.
Successful empty push probes, withdrawals and merge cancellations produce no trace.
Check `margit.result` alongside span status.
A refused push and a failed transfer both get `ERROR`, even after HTTP 200.
A push with `margit.result=committed` and `ERROR` committed before the response failed.
Use the WAL or a receipt to confirm the outcome.

Both servers start and keep serving if the collector is down.
Look for `trace delivery unconfirmed` or `collector rejected spans` in the log, each at most once per minute.
If `margit_trace_spans_dropped_total` rises with `queue_full`, check collector latency and capacity.
On shutdown each server gives the exporter two seconds to drain alongside HTTP shutdown.

## Pushes

A pod runs at most `-max-pushes` pushes at once, and one push per repository at a time ([ADR 0030](adr/0030-push-concurrency-limit.md)).
A push waits up to 30 seconds for a slot and then gets `429 Too Many Requests`.
git shows that as `RPC failed; HTTP 429` and doesn't retry, so pipelines that push must retry with jitter.
A push body that makes no progress for 60 seconds fails with `408`.

Each push slot can use about 4 GiB of the cache volume, which is why `-max-pushes` is part of the volume sizing above.

Pushes to one repository contend on its manifest whichever pod they reach.
More pods don't raise one repository's push rate ([performance.md](performance.md#limits-for-operators)).

## Fetches

A pod runs at most `-max-reads` git processes for fetches, Storage API browse requests, registrations, approvals, merges, check reports and Gitea status reports at once ([ADR 0050](adr/0050-read-and-request-limits.md)).
A request takes a slot only while git runs, so requests waiting for a repository's lock or download hold none.
A request waits up to 30 seconds for a slot and then gets `429 Too Many Requests` with `Retry-After: 10`.
git retries a refused `GET` when `http.maxRetries` is set, and fails a refused fetch `POST`, so pipelines that fetch should retry too.
The default of 16 serves 50 concurrent clones of a 50 MiB repository on one pod without a refusal, but 50 concurrent clones of a 1 GiB repository get some refused ([performance.md](performance.md#read-slots)).
Raise `-max-reads` or add pods if such bursts are expected.

Storage API responses over 64 KiB that wait for slow clients hold at most 256 MiB of a pod's memory.
Past that, a large response is refused with `429` and `Retry-After: 10`, and the pod logs `response refused, too many wait for their clients`.
Git traffic and small responses are unaffected.
Connection limits per address at the ingress keep one client from using it all.

A client that accepts no response bytes for 60 seconds is disconnected, and its git process stops.
So can be a client that reads slower than about 16 to 25 KiB per second, depending on the pod's socket send buffer, once the response is larger than the socket buffers hold ([ADR 0069](adr/0069-slow-readers-under-the-stall-deadline.md)).

The pod limits nothing per client address, because behind an ingress it sees only the ingress's address.
Set request rate and connection limits per address at the ingress.

## Authentication

Send a margit access token as the Basic password or a Bearer token ([Spec 9](spec/09-auth.md)).
Only the [Gitea routes](#gitea-commit-statuses) also accept `Authorization: token <margit-token>`.
A request without credentials is anonymous and can read only public repositories.
It can also list the names of all public repositories and their organizations, and no setting turns that off ([ADR 0118](adr/0118-repository-list.md)).

### Service-account tokens

Flux, Tekton and other automation use service-account tokens, which live up to 366 days.
Issue them with `margit admin token issue`, which needs a `host:admin` token, or with `margit-store token issue` in a pod.

### Human login

`-oidc-issuer` turns on OIDC login for people ([ADR 0023](adr/0023-oidc-login.md)).
Human tokens live 8 hours.

| Flag | Default | Meaning |
|---|---|---|
| `-oidc-issuer` | empty | Issuer URL, `https` only |
| `-oidc-client-id` | empty | Confidential client for the browser flow |
| `-oidc-client-secret-file` | empty | File with that client's secret |
| `-oidc-cli-client-id` | empty | Public client for the CLI device flow, different from `-oidc-client-id` |
| `-oidc-scopes` | `openid` | Comma-separated scopes to request, `openid` included, and the IdP's refresh scope for CLI users |
| `-oidc-groups-claim` | `groups` | ID token claim with the groups |
| `-oidc-algorithms` | `RS256,RS384,RS512,PS256,PS384,PS512,ES384,ES512` | Accepted ID token signature algorithms |
| `-oidc-scope-map` | empty | JSON file mapping group names to scopes |
| `-token-issue-key-id` | empty | Token key that signs human tokens |

With `-oidc-issuer`, every flag in the table except `-oidc-scopes`, `-oidc-groups-claim` and `-oidc-algorithms` is required, and so is `-public-url`.
Register `<public-url>/-/auth/callback` as the browser client's redirect URI.
Allow the device authorization grant on the CLI client.
The pods need HTTPS access to the issuer, and CLI users do too.

`margit auth login` runs the device flow against the IdP with exactly the scopes in `-oidc-scopes`, and adds none of its own ([ADR 0041](adr/0041-cli-login-and-git-credentials.md), [Spec 9 §7.5](spec/09-auth.md#75-cli-login-and-refresh)).
The CLI keeps the IdP's refresh token and uses it to get a new margit token before the old one expires.
Most IdPs return a refresh token only when the client asks for a refresh scope, so add it to `-oidc-scopes`.
Without a refresh token, users run `margit auth login` again every 8 hours.

| IdP | Refresh scope |
|---|---|
| Microsoft Entra ID | `offline_access` ([device code flow](https://learn.microsoft.com/en-us/entra/identity-platform/v2-oauth2-device-code)) |
| Okta | `offline_access` ([device authorization grant](https://developer.okta.com/docs/guides/device-authorization-grant/main/)) |
| Dex | `offline_access` ([scopes](https://dexidp.io/docs/configuration/custom-scopes-claims-clients/)), which some connectors, such as SAML, ignore |
| Keycloak | `offline_access` (unverified) |
| Google | None, because the device flow always returns a refresh token ([limited-input devices](https://developers.google.com/identity/protocols/oauth2/limited-input-device)) |

A refresh needs a new ID token in the IdP's refresh response.
Whether each IdP above returns one on a refresh is unverified, and without it the CLI asks for a new login.

### Git credentials

`margit auth setup-git` sets `margit` as the credential helper for the host in the user's global git config.
git then gets the stored token, refreshed as needed, for every clone, fetch and push to that host.
It clears helpers that git reads before its entries, but not a `credential.helper` added later in the global config or set in a repository's config.
git passes margit's token to such a helper's `store` after every successful request ([ADR 0046](adr/0046-ephemeral-git-credential.md)).

- With git 2.46 or later, margit marks the token ephemeral, and none of the helpers that ship with git keep it, according to git's source at v2.46.0 and v2.56.1.
  A helper that ignores the mark may keep it.
- With older git, any such helper may keep it.

`margit auth logout` doesn't remove a copy another helper keeps, so remove those helpers for margit's hosts.

`margit auth login` stores the tokens in `hosts.json` under the user's config directory, with mode 0600.
`--credential-store <name>` stores them in the Docker credential helper `docker-credential-<name>` instead ([ADR 0044](adr/0044-cli-credential-helper-key.md)).
Its key keeps margit's entries apart from Docker's entries for the same host, and from another margit host on the same name with another port.
Only `osxkeychain` has been run to confirm that.

| Helper | Isolation from other entries |
|---|---|
| `osxkeychain` | Verified on macOS with docker-credential-helpers v0.9.14 |
| `secretservice` | From the v0.9.14 source, not run |
| `pass` | From the v0.9.14 source, not run, and a host key of at most 162 bytes |
| `wincred` | From the v0.9.14 source, not run |

`margit auth status` shows the token's source, subject, scopes and expiry, and `margit auth logout` deletes the host's tokens.

The scope map gives each group's members those scopes:

```json
{
  "platform": ["infra/*:admin"],
  "developers": ["apps/*:write"]
}
```

The scope map accepts `<org>/<repo>:<action>` or `<org>/*:<action>` with `read`, `write` or `admin`, and `host:admin` for the host.
`admin` implies `write`, and `write` implies `read`.
`check` is for service accounts that [report status checks](spec/13-storage-api.md#49-check-results).
The separate service account scope `<org>/<repo>:status` requires a named repository and grants only [Gitea status reporting](#gitea-commit-statuses).
Neither reporting scope implies any other and `margit-store` refuses to start if the map grants either one.
Only an `<org>/*:admin` scope grants admin on the organization, which creating a repository needs.
`host:admin` grants organization creation, token issue and revoke, account suspension, the audit log, verify and usage, and no repository access of its own.
A holder can still issue itself any repository scope, so treat it as full access.

## Initialize the account directory

`margit-store account init` creates the first signed [account directory](adr/0079-storage-account-directory.md), in [version 2](spec/04-formats.md#595-version-2).
It does not enable account sign-in, which needs [more steps](#enable-accounts).
Run it only for a deployment that has never had a directory.
If an older build of `account init` created one, [move it to version 2](#move-a-version-1-directory-to-version-2) instead.
A missing object in an existing installation calls for recovery, which [`account recover`](recovery.md#what-the-command-refuses) doesn't support yet.
Initializing a second directory would break the link to earlier accounts.

Before running the command, check these conditions.

- The storage pods have published the signing keys.
  Use the same issuer, client IDs, signing keys and trust settings as the pods, including revoked key IDs.
  Confirm with the issuer administrator that all clients see the same subject for each person.
  Stop if the issuer uses pairwise subjects that differ across these clients.
- A separate administrator controls a dedicated backup bucket and its retention.
  This command supports the S3 API with Object Lock in COMPLIANCE mode, including when the live bucket uses GCS.
  Set a default period that covers the recovery horizon.
  Preserve every generation and its verification keys as long as the directory is in use.
  [Keep the locks current](#keep-archive-records-under-retention) for the whole active epoch.
  Record object checksums, timestamps and historical verification keys independently outside the live trust domain.
  Offline recovery needs this evidence to establish which generations predate a key compromise.
- Mount a private shared credentials file whose default profile contains static credentials for the backup bucket.
  Use a separate principal.
  Comparing access key IDs cannot detect two keys for the same principal.
  Allow reads, conditional creates, retention inspection and enough access to distinguish a missing key from denied access.
  Include `s3:GetObjectRetention` and `s3:GetBucketObjectLockConfiguration`.
  If the object response omits both retention headers, the store must return a version ID and support retention reads for that exact version.
  Use credentials that remain valid for the three-minute initialization window.
  Check the reported retention end date against your recovery requirements.
- For a private store, verify that it enforces create-only writes and Object Lock.
  Pass the HTTPS origin explicitly and install its CA in the system trust store.
  The client uses path-style requests.
  Omitting `-archive-endpoint` selects AWS regardless of the live endpoint.

Save standard output in a fresh private file outside both buckets.
For example, with all three clients and no revoked keys, run

```sh
umask 077
set -C
margit-store account init -store=s3 -bucket=live \
  -signing-key-dir=/run/secrets/signing -trusted-key-ids="$TRUSTED_IDS" \
  -oidc-issuer=https://id.example.org -oidc-client-id=storage \
  -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
  -archive-bucket=account-backup -archive-region=eu-north-1 \
  -archive-endpoint=https://backup.example.org \
  -archive-credentials-file=/run/secrets/archive \
  -confirm-fresh-install -confirm-common-namespace -confirm-complete-client-set \
  > account.pin
```

The command prints the directory ID, epoch, starting generation and issuer configuration before writing the directory.
Keep the pin even on failure.
A lost reply can leave a live directory without a confirmed archive.
Do not rerun initialization with a new pin to repair a failed export.

Once `account init` or `account confirm-init` has succeeded, record the evidence of generation 1 before anything else can write the directory:

```sh
umask 077
dir=$(mktemp -d) &&
  aws s3 cp s3://live/auth/accounts "$dir/accounts" >&2 &&
  test -s "$dir/accounts" &&
  sum=$(openssl dgst -sha384 -r "$dir/accounts") &&
  digest=${sum%% *} &&
  test "${#digest}" -eq 96 &&
  rm -r "$dir" &&
  printf 'sha384=%s\n' "$digest"
```

Each step runs only if the one before it succeeded, so a failed or empty download gives no digest and a nonzero exit status.
If no `sha384=` line appears, delete the temporary directory and run the commands again.

Save the digest outside both buckets, with the epoch from the pin and the generation number 1.
[Recover the account directory](recovery.md#recover-the-account-directory) needs all three, and a digest computed at the time of the recovery can't replace them.
These commands were not run against a real store.

### Confirm an interrupted initialization

`margit-store account confirm-init` finishes an initialization that failed or lost its reply after printing the pin.
Use it only for a fresh installation whose directory is still at generation 1.
Use the copy saved outside both buckets.
The command checks consistency with the signed directory but cannot establish where the pin came from.

1. Fence every writer of the live directory and the archive.
   Stop the interrupted `account init`, and make sure that none of its delayed requests to either bucket can still land.
   Keep account sign-in and provisioning disabled.
1. Before every list of the archive, stop every earlier run of `confirm-init` too, and make sure that none of its archive requests can still land.
   A run that timed out can leave a write in flight, which would land after the list and make its result wrong.
   Neither the end of the command nor the time since then shows that the write is gone.
   For example, let the backup administrator revoke the credentials of the earlier runs and confirm that the store and any proxy in front of it hold no request made with them.
   If you can't establish this, keep the pin and the fence, leave accounts disabled, and don't run `confirm-init`.

   Then list the archive of the epoch with its versions and delete markers.
   Take the directory ID and the epoch from the pin, and use the endpoint and the credentials of the backup bucket:

   ```sh
   aws s3api list-object-versions --bucket account-backup \
     --prefix 'accounts/<directory_id>/<epoch>/'
   ```

    - If the list has only the key that ends in `/00000000000000000001`, with one version and no delete marker, go on.
    - If the list is empty, `confirm-init` would write the record.
      An empty list doesn't show that the record was never exported, because a record that was exported and then lost looks the same.
      Go on only if evidence kept outside both buckets positively shows that the record was never written.
      The evidence must cover every attempt that could have exported it, from the start of `account init` until this list, including every earlier run of `confirm-init`.
      An example is the backup administrator's own record that no credentials could write to the archive at any time in that period.
      The administrator then allows writes only after this list.
      Evidence that ends at the fence in step 1 is enough only if `confirm-init` has never run, because each run can export the record even if it fails or its reply is lost.
      A failed or lost reply, an error message about a timeout and a log without an entry for the record are no such evidence.
      Without it, keep the pin and the fence, leave accounts disabled, and don't run `confirm-init`.
    - With any other result, keep the fence and investigate.

1. Run the command with the unchanged pin file and the same bucket, trust and OIDC flags as `account init`.
   It takes no signing private keys.
   If an older build ran the interrupted `account init`, add `-schema-version=1`.

   ```sh
   margit-store account confirm-init -store=s3 -bucket=live \
     -pin-file=account.pin -trusted-key-ids="$TRUSTED_IDS" \
     -oidc-issuer=https://id.example.org -oidc-client-id=storage \
     -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
     -archive-bucket=account-backup -archive-region=eu-north-1 \
     -archive-endpoint=https://backup.example.org \
     -archive-credentials-file=/run/secrets/archive \
     -confirm-fenced-writers -confirm-fresh-install \
     -confirm-common-namespace -confirm-complete-client-set
   ```

1. Check the retention end date that the command prints.

The command verifies the live directory and its signed audit intent against the pin before it writes to the archive.
It exports the archive record if it is missing, then checks its bytes and its COMPLIANCE retention.
It can't tell a record that was never exported from one that was lost, so repeat all of step 2 before every run, starting with the fence for the earlier runs.
Evidence that allowed one run doesn't allow the next, because it doesn't cover the export of the run in between.
The command never writes to the live bucket.

The command refuses these states.
Keep the pin, leave accounts disabled and inspect both buckets and the audit intent.

- The pin file has the wrong format or disagrees with the flags or the live directory.
- The live directory is missing.
  An audit intent alone doesn't prove that the directory was written.
- The live directory is past generation 1.
- The live directory has another version than `-schema-version`, which is 2 by default.
  The error names both versions.
- The archive of a version 2 directory holds a record of generation 2 or 3, which shows that the live directory was restored from an old copy.
  The command looks for no later record, and with `-schema-version=1` it doesn't look for any record after generation 1.
  Success therefore doesn't prove that the directory never advanced.
- The archive holds a different record, or the record has no valid COMPLIANCE retention.

### Move a version 1 directory to version 2

Builds of `main` from before `account init` wrote version 2 created version 1 directories, which cannot record a suspension.
Only `confirm-init` and `account recover` accept them ([ADR 0083](adr/0083-account-suspension.md)).
Do not delete the directory or run `account init` again.

Version 2 reserves room for a suspension record of every account, so a large version 1 directory may not fit.
The encoded bindings with their framing, plus 68 bytes for each binding, must take at most 7340032 bytes (7 MiB).
`account recover -check-capacity-file` checks that for a downloaded copy, with the epoch, generation and digest from your evidence:

```sh
umask 077
dir=$(mktemp -d) &&
  aws s3 cp s3://live/auth/accounts "$dir/accounts" >&2 &&
  margit-store account recover -check-capacity-file="$dir/accounts" \
    -store=s3 -bucket=live -trusted-key-ids="$TRUSTED_IDS" \
    -parent-schema-version=1 -parent-epoch=<epoch> \
    -parent-generation=<number> -parent-sha384=<digest> &&
  rm -r "$dir"
```

Use the store and trust settings of the pods, and add `-revoked-key-ids` if they have it.

This is a capacity check only.
The command compares the digest, then verifies both signatures against the currently trusted keys, and only then decodes the directory.
It reads the public keys from `auth/signing-keys` in the live bucket, so its credentials need only read access to that object.
It takes no private keys, writes and signs nothing, and doesn't contact the backup bucket.
It doesn't check the pin, the audit intent or the archive, so success doesn't show that a recovery will work.

- Exit status 0 and `capacity check only` mean that the file is the generation in your evidence, that trusted keys signed it and that it fits.
- `signing: signature not valid` means that a signature is wrong, or that its key is revoked, not trusted or missing from `auth/signing-keys`.
  Check that the key IDs are those of the pods.
  If they are, stop, because `account recover` refuses that directory too, even if its digest matches your evidence.
  Never move a revoked key back to the trusted ones to get past this.
- `accounts: directory full` means that it doesn't fit.
  The directory stays on version 1, and suspension has to wait for a larger format.
  Never drop bindings to make room.
- `parent generation differs from the independent evidence` means that the live object isn't the one you recorded.
  Fence every writer and investigate, and don't copy the digest from the message into the flags.
- With any other error, the check has no result.

After a failure the copy stays in the temporary directory.
It holds every bound `sub`, so delete it when you no longer need it.
The download was not run against a real store.

Follow these steps in order.
An interrupted `account init` is one that never reported success and that `confirm-init` has not confirmed since.

1. Read [What the command refuses](recovery.md#what-the-command-refuses), and stop if one of the cases applies.
1. Unless `account init` was interrupted, take the epoch, the generation and the SHA-384 digest of the last `auth/accounts` object from records kept outside both buckets.
   Stop if you have no such records.
   Do not compute the digest from the live object now, because the bucket could have been restored to an older state ([Spec 3](spec/03-bucket-layout.md#49-publication-of-a-recovered-epoch)).
   Then run the capacity check before you fence anything, and go on only if it succeeds.

   After an interrupted `account init` there is no digest to compare yet, so skip this check.
   The directory is still the empty generation 1, which always fits, and `confirm-init` refuses any later one.
1. Keep account sign-in and provisioning disabled, and set up the whole fence in step 1 of [Run the recovery](recovery.md#run-the-recovery).
1. Only if `account init` was interrupted, finish it under this fence and create the evidence:

    1. Check your records for anything that wrote the directory after the interrupted `account init`, or that names a later generation or a digest.
       If they name a later write, keep the fence and investigate.
    1. List the archive and decide by the result, as in step 2 of [Confirm an interrupted initialization](#confirm-an-interrupted-initialization).
       Don't skip this, because `confirm-init` doesn't look for later records of a version 1 directory.
       If the list is empty, go on only with the independent evidence that step 2 requires.
    1. Run [`confirm-init`](#confirm-an-interrupted-initialization) with `-schema-version=1`.
       If it fails, stop and keep the fence.
    1. Record the digest of generation 1 with the commands in [Initialize the account directory](#initialize-the-account-directory).
       Save it outside both buckets with the epoch from the pin and the generation number 1.
       This is your evidence.
       A digest from the live object is acceptable only here, because `confirm-init` has just verified that object against the pin and nothing has written since.
1. Collect everything in [Before you start](recovery.md#before-you-start), and stop if an item is missing.
1. Run the capacity check again under the fence, with a new download and the same evidence.
   Do this after an interrupted `account init` too.
   If it fails, don't start the recovery, and keep the fence until you know why.
   After `accounts: directory full` you can lift the fence, because the recovery has not started.
1. Run `margit-store account recover` with that evidence, the old pin as `-parent-pin-file` and `-parent-schema-version=1`.
   Without `-new-pin-file` it contacts no bucket and only prints a new pin.
   Save that pin outside both buckets.
1. Run the same command again with the new pin as `-new-pin-file` and the confirmation flags that `-h` lists.
   It continues the directory in a new version 2 epoch and keeps every binding.
   If it fails, keep the fence, both pins and the evidence, and follow [If the recovery fails](recovery.md#if-the-recovery-fails) before you run it again.
   Another attempt can hide the loss of an archive record.
1. If it succeeds, save the evidence that it prints outside both buckets, next to the new pin.
   Follow the last steps of [Run the recovery](recovery.md#run-the-recovery), starting with the retention check.
   Keep the fence until every new pod has confirmed the generation in that evidence under the new pin.

Builds that created version 1 directories refuse a version 2 directory, so do not go back to one of them afterwards.
For a directory that `account init` created in version 2, a later recovery takes `-parent-schema-version=2`.

### Add an account before its first sign-in

`margit-store account add` binds one person to a new account ([ADR 0080](adr/0080-account-provisioning.md)).
It prints the account ID and the evidence of the live generation, which the next [recovery](recovery.md#recover-the-account-directory) needs.
If the person already has an account, it prints that ID and binds nothing.
It works only on a version 2 directory and refuses a version 1 directory.
With [accounts enabled](#enable-accounts) in the default `restricted` mode, a person needs this binding to sign in.

A binding is permanent, and no command removes one.
Before running the command, check these conditions.

- You have the unchanged pin of the current epoch, saved outside both buckets.
  The issuer and client IDs you pass must be exactly those in the pin.
- The issuer gives each person the same `sub` for every client of this deployment.
- You looked up the person's `sub` in the issuer's own records.
  Don't use an email address or a username unless the issuer sends exactly that value as `sub`.
  The command can't tell a wrong `sub` from a right one.
- You did not take the value from a margit token or audit event.
  margit writes a different value there, `oidc-<32 hex digits>:<sub>`, and binding it creates a permanent account that the person can't sign in to.
  If the issuer's own records show a `sub` of that form, use it unchanged.
- No recovery is in progress.
  The fence of a recovery covers this command too.
- You have the evidence of the last generation, saved outside both buckets.

1. Before every run, stop every other writer of the account directory and its archive.
   If pods already use the directory, [close accounts](#close-accounts) or stop those pods.
   Even a pod in `restricted` or `disabled` mode can export a missing record.
   Compare both buckets with your evidence.

    - The digest of the live `auth/accounts` must be the one in your last evidence.
      Get it with the digest commands in [Initialize the account directory](#initialize-the-account-directory).
    - The backup bucket must hold the record of every generation that your evidence names, with the checksums you recorded outside both buckets.
      It must have no delete marker for a record and no record of a later generation.

   Two buckets that agree with each other prove nothing, because both can have gone back.
   The command can't detect that, and the evidence it prints would then continue the older history.
   If anything differs or you have no evidence, don't run the command, and investigate as described below.
   If a failed run left the directory one generation past your evidence, first [establish new evidence](#establish-evidence-after-a-failed-run).
   Keep the other writers stopped until you have saved the new evidence or settled a failure.

1. Create a private file and open it in an editor.

   ```sh
   umask 077
   SUBJECT_FILE=$(mktemp) && vi "$SUBJECT_FILE"
   ```

   Enter the `sub` as one JSON string, with its quotes and nothing else.

   ```json
   "248289761001"
   ```

   If the issuer has a JSON export or API, copy the quoted value from there, including its escapes.
   Otherwise type the quotes yourself, and write `"` as `\"` and `\` as `\\` inside them.

   The command binds exactly the decoded string, at most 255 bytes, and never trims it.
   A space inside the quotes is part of the `sub`, and a newline after the closing quote is not.
   Don't pass the `sub` to a command such as `echo`, because it would end up in the shell history.

1. Run the command with the same bucket and trust flags as the pods, the real OIDC settings from the pin and the archive flags of `account init`.
   Use the deployment's provisioning mode, shown here as `restricted`.

   ```sh
   margit-store account add -store=s3 -bucket=live \
     -pin-file=account.pin -subject-file="${SUBJECT_FILE:?}" \
     -account-provisioning=restricted \
     -signing-key-dir=/run/secrets/signing -trusted-key-ids="$TRUSTED_IDS" \
     -oidc-issuer=https://id.example.org -oidc-client-id=storage \
     -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
     -archive-bucket=account-backup -archive-region=eu-north-1 \
     -archive-endpoint=https://backup.example.org \
     -archive-credentials-file=/run/secrets/archive \
     -confirm-common-namespace -confirm-verified-subject
   ```

1. If the command exited with status 0, save its standard output outside both buckets, next to the pin:

   ```text
   account_id=<account ID>
   epoch=<epoch>
   generation=<number>
   sha384=<digest>
   ```

   The last three lines are the evidence, in the form that `account recover` prints.
   The evidence with the highest generation is the current one.
   If the generation is lower than in your last evidence, or the same with another digest, fence every writer and investigate as described below.

   With any other status, don't use anything the command printed, and keep the subject file until the failure is settled.

1. After a success, delete the subject file.

   ```sh
   rm -- "${SUBJECT_FILE:?}" && unset SUBJECT_FILE
   ```

1. If you stopped or closed pods for this command, restart them with the same pin, the real OIDC client IDs and the deployment's provisioning mode.
   Wait for each pod to log `account directory confirmed` with the generation you saved before sending it traffic.

`account add` requires `-account-provisioning` even when the pods use the default mode.
`restricted` and `automatic` both let an operator add an account.
With `disabled`, the command only prints the ID of an existing account and refuses anyone else.

The account grants no permissions.
The command also prints the ID of a suspended account, and doesn't lift the suspension.

The command prints an ID only after the archive confirmed the binding.
It then writes a confirmation to standard error, and fails if it can't write either one.
A failed run can therefore leave an ID and evidence on standard output, so check the exit status before you use them.

If the command fails, the message says which case applies.

- If the message says not to run `account add` again, stop and investigate as described below.
  Do the same if the command was killed or its message is lost.
- Any other message means that the command stopped before it accessed the account directory.
  Fix the cause it names and run the command again.

The command asks for an investigation after every failure once it has begun to read the directory, whatever the cause.
That includes a timeout, a refusal in mode `disabled`, a full directory and a failure to print the result.
The failed run may have found something that its message doesn't show.
For example, the archive can answer 412 to the export before the next read times out, or show a later generation before the second read of the live directory times out.
Only that run knew about the record.
Another run could export a lost record again, which hides the loss, or accept an older directory.

1. Keep the error message, the pin and the subject file, and fence every writer of the account directory.
1. Compare both buckets with evidence kept outside them, such as the last recorded generation with its digest and the independently recorded object checksums.
   Every generation that the evidence names must still be in the archive with the same bytes, and the live directory must not be older than the last one.
   Two buckets that agree with each other prove nothing, because both can have gone back.
1. If the live directory is still the generation in your last evidence, with the same digest, and the archive has no later record, there is no new evidence to establish.
   Run the command again only if the evidence shows that nothing was lost, changed or rolled back, and after you fixed the cause that the message names.
   A log without an entry doesn't show that.
   Use the same subject file.
   The command finds the binding if there is one, and doesn't create a second account for the same `sub`.
1. If the live directory is exactly one generation later, [establish new evidence](#establish-evidence-after-a-failed-run) before you run the command again.
1. In any other case, or if the evidence shows a loss or is missing, keep the writers fenced and provisioning disabled, because the directory needs a recovery.

#### Establish evidence after a failed run

A run can bind the person, archive the new generation and then fail, for example when it reads the directory for the evidence it prints.
Your last evidence then names generation N, and N+1 is live.
Neither the new digest in the bucket nor a log without later entries proves that N+1 is the latest generation.

You can establish that from your evidence for N and the signed history.
A run binds at most one person, so it writes at most one generation while every other writer is stopped.
If one failed run is all that happened since your evidence for N, no generation after N+1 can have existed.

Keep the fence during these steps, and stop and investigate if one of them fails.

1. Confirm from your own records, kept outside both buckets, that exactly one run of `account add` could have written since the evidence for N, and that every other writer was stopped the whole time.
   If you can't account for every writer, a later generation may be lost, and these steps can't establish evidence.
1. Compare the archive record of every generation up to N with the checksums you recorded outside both buckets.
   All of them must match.
1. List the archive of the epoch with its versions and delete markers, as in [Confirm an interrupted initialization](#confirm-an-interrupted-initialization).
   Every generation from the start of the epoch to N+1 must have one version, with no delete marker and no later key.
   Write down the version ID of the record of N+1.

   If the record of N+1 is missing, don't run any `account` command, because the next step would write the record.
   Go on only if evidence kept outside both buckets positively shows that the record was never written.
   The evidence must cover every attempt until this list, which are the failed run and every later run with `disabled`, because that mode exports a missing record too.
1. Run the failed `account add` command with the same flags and the same subject file, but with `-account-provisioning=disabled`, and send its standard output to a new private file.
   This mode never binds anyone.
   The command verifies the live directory against the pin and the trusted keys, and verifies its audit intent.
   It replays the archive from the start of the epoch, which shows that N+1 is a valid successor of the N you compared.
   It also checks that the record of N+1 matches the live directory and is under COMPLIANCE retention.
1. Accept the output only if all of these hold:

    - The command exited with status 0.
      A refusal because the subject has no account means that something else wrote N+1.
    - The epoch is the one in the pin, and the generation is exactly N+1.
    - A new list of the archive shows the same single version ID for the record of N+1, and no later key.
      If you had evidence that the record was never written, the list must instead show the one version that this run wrote.

1. Save the output outside both buckets as your new evidence, with the checksum of the record of N+1 and a note of how you established it.

The person now has the account in the output, so delete the subject file.
Another run for the same person finds that account, and a run for anyone else starts at step 1 of the procedure above with the new evidence.
If the run with `disabled` fails, it bound nobody, but start these steps again before you repeat it.

The messages leave the `sub` out.
The signed audit event and the directory hold it, so anyone who can read the live or the backup bucket can see it.

### Enable accounts

With accounts on, a person needs an account to sign in, and a suspended account loses access within 10 seconds ([ADR 0080](adr/0080-account-provisioning.md), [ADR 0083](adr/0083-account-suspension.md)).
Accounts are off by default.

The `margit admin account` commands [suspend and reactivate accounts](#suspend-an-account).
No command changes the directory's client IDs yet.

Pods use only version 2.
If you have a version 1 directory, [move it to version 2](#move-a-version-1-directory-to-version-2) instead of initializing another one.
That procedure ends with the pods running on the new pin.

For a fresh deployment, use the pin from `account init` directly.

1. Upgrade every storage pod and operator tool and [configure OIDC](#human-login).
1. [Initialize the account directory](#initialize-the-account-directory) and save the pin and evidence of generation 1.
1. In the default `restricted` mode, [add each person](#add-an-account-before-its-first-sign-in) who needs to sign in.
   A new directory has no bindings.
1. Drain sign-ins and [close accounts](#close-accounts) or stop all old pods.
   Don't enable accounts with a rolling update, because a pod without the pin still accepts a suspended person and signs in anyone the identity provider accepts.
1. Start new pods with the same pin, archive settings and provisioning mode on every pod.
   Use the real OIDC client IDs from the pin and keep traffic off the new pods.
1. Wait until each new pod logs `account directory confirmed` with the generation in your latest evidence.
   Send traffic to the new pods, stop any closed pods and prevent old pods from returning.
1. [Keep the evidence](recovery.md#keep-the-evidence-current) of the last generation current, or the directory can't be recovered.

Before a downgrade or turning accounts off, follow [Roll back account enforcement](#roll-back-account-enforcement).

| Flag | Default | Meaning |
|---|---|---|
| `-account-pin-file` | empty | File with the unchanged pin from `account init` or the latest `account recover`, which turns accounts on |
| `-account-provisioning` | `restricted` | What happens to a person without an account at sign-in, as below |
| `-archive-bucket` | empty | Backup bucket of the account directory, required with the pin |
| `-archive-region` | empty | Its region, required with the pin |
| `-archive-credentials-file` | empty | AWS shared credentials file for it, required with the pin |
| `-archive-endpoint` | AWS | HTTPS origin of a private store |

| Mode | Sign-in without a binding | `account add` without a binding |
|---|---|---|
| `restricted` | Refused | Creates an account |
| `automatic` | Creates an account | Creates an account |
| `disabled` | Refused | Refused |

The mode controls new bindings only.
A person with an account can still sign in subject to suspension and credential checks, even in `disabled` mode.
The pod refuses to start if a required flag is missing, the mode is unknown, the pin is malformed or any account or archive flag is given without a pin.
If the pin doesn't have exactly the pod's `-oidc-issuer`, `-oidc-client-id`, `-oidc-cli-client-id` and `-oidc-forge-client-id`, the pod starts with [closed accounts](#close-accounts).

Archive credentials:

- They need the permissions that `account init` needs, with `s3:ListBucket`, `s3:GetObjectRetention` and `s3:GetBucketObjectLockConfiguration` among them.
- They must have another access key than the live bucket's, and should belong to another principal.
- The pod reads the file once, at startup.
  Use static keys that don't expire, and restart the pods after you rotate them.
- The live bucket's credentials are renewed as usual.

During an outage of the live directory or the backup bucket:

- Startup, `/readyz` and service accounts don't depend on the account directory.
- People can lose access until the pod can check them again.
  Their requests and sign-ins get 500, or 503 on the forge's session routes.
- The pod tries again by itself, and logs `account directory not confirmed, trying again` with a reason while its first load fails.
- After `account directory refused until a restart`, an archive record is missing or wrong.
  Investigate and repair the archive first, then restart the pods.

The `margit_store_request_duration_seconds` metric leaves out the requests for accounts.

### Account suspension in production

Follow [Suspend an account](#suspend-an-account) to suspend or reactivate an account with the `margit` CLI.
Both commands work in every provisioning mode, once every pod has accounts on.

- A suspension covers one account, so suspend each other account of the person too.
- After every suspension or reactivation, [record the evidence](recovery.md#keep-the-evidence-current) of the new generation.
- After a 503 or any other unknown outcome, don't repeat either command until you have reconciled the live state with the signed history.
  Follow the steps for an unknown outcome in [Suspend an account](#suspend-an-account), which close accounts first.
  An audit event alone doesn't prove that the change took effect.
- If a suspension fails or its outcome is unknown and access has to end now, [end the person's access without accounts](#end-access-without-accounts).
  Use a service-account token or the command in a pod for that, because a human administrator's token needs the account directory too.
  Do the same for a person without an account, whose tokens from before accounts were on work until they expire.

### Signer keys

People can register the SSH keys that they sign commits and tags with ([ADR 0104](adr/0104-ssh-commit-signatures.md)).
Accounts must be on.
The Storage API then says who signed a commit or a tag ([Spec 13](spec/13-storage-api.md#88-signatures-and-tags)).
The [web UI](#web-ui) shows it as a label on the commit or tag, with the signer's handle for signed-in visitors if [profiles](#profiles) are on.
Upgrade storage before `margit-forge`, because the labels need it.

Set it up once for a deployment:

1. Upgrade every storage pod to a build with this feature.
   An older pod answers 404 on the routes.
1. Run this [in a pod](#commands-in-a-pod), with the pod's store flags, trusted key IDs and account pin:

   ```sh
   margit-store signer-keys init \
     -store=s3 -bucket=margit -s3-endpoint=https://s3.example.com -s3-path-style \
     -signing-key-dir=/etc/margit/signing -trusted-key-ids=<ml-dsa-id>,<ecdsa-id> \
     -pin-file=/etc/margit/accounts/pin.json -confirm-fresh-install
   ```

   It writes `auth/signer-keys` and never replaces it.
   If the command says that the object exists, someone has run it before.
   Never run it to repair a lost object, because then anyone could register a key that its owner removed.
   [Restore the object](recovery.md#restore-the-signer-keys) instead.
1. Include `auth/signer-keys` in the backup, and record its SHA-256 digest outside the bucket with each copy.
   A copy without a trusted digest can't be restored.

People then manage their keys with the CLI.
They need a token with a `write` or `admin` scope on some repository, such as the one from `margit auth login`.

| Command | Effect |
|---|---|
| `margit signer-key add ~/.ssh/id_ed25519` | Adds the key. `ssh-keygen` from OpenSSH 8.1 or later signs a proof, and asks for the passphrase or a touch |
| `margit signer-key list` | Lists the person's keys, with removed ones |
| `margit signer-key remove <fingerprint>` | Removes the key. With `host:admin`, it removes anyone's |

- `add` proves the key for the URL that the CLI connects to, which must be the server's `-public-url`.
- To change keys, a person adds the new one and keeps the old one.
  Commits signed with a removed key no longer count, not even old ones.
- An account can have 50 keys, and 200 with those its owner removed.
- An administrator who removes a key needs an account, because the routes refuse service accounts.

Whoever steals a token with a `write` scope can add their own key for its owner, and the key outlives the token.
When you revoke a person's tokens or suspend their account because of a leak, also check their keys.

1. Read the [audit log](#storage-api-routes) for `signer_key_added` events with the person's account ID, from the time of the leak on.
1. Ask the person which of the fingerprints are theirs.
1. Remove the others with `margit signer-key remove <fingerprint>` and a person's `host:admin` token.
   Do that also for keys that are already removed.
   A thief can use up the owner's 200 by adding and removing keys, and those that an administrator removed don't count.

### Active accounts route

`POST /-/api/v1/repos/<org>/<repo>/active-accounts` tells the forge which of the account IDs it sends are active ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)).
It is closed by default, and the [pull request API](#pull-request-api) of `margit-forge` needs it to check write access.
Without the secret on storage, every attempt to open, refresh or close a pull request, comment or approve a version through that API is 503, and so is every [reviewer route](#reviewers).
Set the same secret in `-reviewer-secret-file` of `margit-forge serve`, which turns that API on.

The same secret opens `POST /-/sessions/active-accounts`, which takes a browser session in place of the access token ([ADR 0095](adr/0095-browser-reviewer-assignment.md)).
That route also needs the [sign-in](#sign-in) flags of storage, and `margit-forge` calls it for the [reviewers page](#reviewers-page).

| Flag of `margit-store serve` | Default | Meaning |
|---|---|---|
| `-reviewer-secret-file` | empty | File with the reviewer secret, which opens both routes. Needs `-account-pin-file` |
| `-previous-reviewer-secret-file` | empty | File with a second accepted reviewer secret, only while it rotates |

The secret is 32 random bytes in unpadded URL-safe base64:

```sh
umask 077
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > reviewer-secret
```

- Generate it separately from every other secret.
  The pod refuses to start if it equals a session secret or the secret in `-oidc-client-secret-file`.
- The pod also refuses to start if a file is missing or malformed, or if either flag is given without `-account-pin-file`.
- The secret alone gives no access.
  Each request also needs the access token, or the session secret and a browser session, of a person with an account and write access to the repository.
- The pod reads the files only at startup, so a changed Secret needs a rollout.
- Upgrade every storage pod before you add the flags, because an older pod exits on them.
- Remove both flags when you remove `-account-pin-file`.

To rotate the secret without an interruption:

1. On storage, set `-reviewer-secret-file` to the new secret and `-previous-reviewer-secret-file` to the old one, and roll out.
1. Switch the client to the new secret.
1. On storage, remove `-previous-reviewer-secret-file` and roll out.

After a leak, replace the secret on both sides without `-previous-reviewer-secret-file`.
The client's requests get 403 with the code `invalid_reviewer_client` until both sides have the new one.

### Keep archive records under retention

The backup bucket's default COMPLIANCE retention covers new records.
A missing default stops suspensions, reactivations and new bindings, even while people with accounts can still sign in.
Changing the default does nothing for existing versions.

A cold pod, `account add` and `account recover` read every record of the current epoch, starting with its snapshot.
They refuse even one expired lock, so a restart can stop all human access while a warm pod still uses a confirmed generation.
Have the archive administrator track the retention end date of each object version.
Before the earliest lock expires, extend the COMPLIANCE retention on the existing versions and verify their new dates, or [recover into a fresh epoch](recovery.md#run-the-recovery) while the entire history is still under retention.
Keep the old records and independent evidence in either case.

### Close accounts

A pod whose pin has another issuer or other client IDs than its flags closes accounts ([ADR 0077](adr/0077-storage-accounts.md)):

- It logs `account directory closed, nobody can sign in`.
- Every sign-in and every human token gets 500, or 503 on the forge's session routes.
  Logout works.
- It creates, suspends and reactivates no account in any mode, and doesn't read or write the directory or its archive.
  The [suspension routes](#suspend-an-account) return 500, also to a service account.
- It doesn't contact the identity provider.
  `GET /-/auth/config` returns 500 without the issuer, client ID or scopes, so the CLI can't start a device login with the wrong settings.
- All other requests of service accounts and anonymous reads work as before.

If you didn't expect this, correct the flags or the pin and restart the pod.

Close accounts on purpose to drain sign-ins and fence the pods, before a recovery or a change of the provisioning mode:

1. Stop every `margit-store account` command.
1. Restart every pod, including those without accounts, with the pin, the archive flags, `-account-provisioning=disabled` and an `-oidc-client-id` that isn't in the pin, such as `closed`.
   Keep every other flag.
1. Check that every new pod logs `account directory closed, nobody can sign in`.
1. Wait until every old pod has exited.
   Until then it can still finish a sign-in, create an account or return a credential.
1. Make sure that no delayed store request of an old pod can still land.

An old pod can be the only process that knows that an archive record was lost.
A new pod with accounts on doesn't know it, so it can write the record again or accept an older directory.
After a failed or unknown account change, or after `account directory refused until a restart`, save the old pods' logs before you close accounts.
Then keep accounts closed until you have shown all of these:

- The archive still holds every generation in your [evidence from outside both buckets](recovery.md#keep-the-evidence-current) and matches it.
  The live directory isn't older than the last of them, and you can account for every later change.
- The archive holds the record of the live generation, or independent evidence positively shows that this record [never existed](recovery.md#what-the-command-refuses).
- No client or proxy can still deliver an account request from before the closing.

Two buckets that agree with each other, or logs without an error, don't show any of this.
To reopen, start new pods as in [Change the provisioning mode](#change-the-provisioning-mode), with the mode you want.

### Roll back account enforcement

An older release or a pod without the account pin can accept credentials that the directory refuses ([ADR 0083](adr/0083-account-suspension.md)).
It also admits people without an account, whom `restricted` and `disabled` mode refuse ([ADR 0080](adr/0080-account-provisioning.md)).
Take these steps for either change:

1. [Turn sign-in off on the forge](#turn-sign-in-off), together with everything there that needs it.
   Leave the storage flags for a later step.
1. [Close accounts](#close-accounts), and fence sign-ins and human traffic outside the pods until the last step.
   A pod without the pin can't close accounts, and neither can a release from before accounts.
1. Disable every still-suspended subject at its identity provider.
   A subject revocation alone allows a later sign-in.
1. Carry forward the revocation cutoffs for every affected subject, including reactivated accounts and all linked identities.
   Run [`margit-store token revoke`](#commands-in-a-pod) with `-subject <issuer-qualified-subject>` for each one.
   Check that the reported cutoff is at least the account's `not_before`.
1. If the mode was `restricted` or `disabled` before you closed accounts, let the identity provider admit only people who have an account, on both the browser and the CLI client of storage.
   It must also refuse everyone else when the CLI refreshes a login.
   Without this, anyone the provider accepts gets the permissions of their groups, even if no account is suspended.
   If the provider can't restrict both clients, keep the fence.
1. Replace the closed pods with the older release, or with pods without the pin:
    - Set `-oidc-client-id` to the `browser_client_id` from the pin.
      Closing accounts replaced it with a placeholder such as `closed`, which these pods accept and then use for browser sign-ins.
    - Remove these flags together with `-account-pin-file`, because a pod without the pin refuses to start with any of them:
      `-account-provisioning`, every `-archive-*` flag, `-reviewer-secret-file`, `-previous-reviewer-secret-file` and `-review-forge-url`.
    - Remove `-oidc-forge-client-id`, `-session-secret-file` and `-previous-session-secret-file`, which turns the session endpoints off.
      This doesn't end the browser sessions, so one that hasn't expired works again if you put the flags back.
1. Wait until every closed pod has exited, and until at least 8 hours and 2 minutes have passed since both the exit of the last pod with open accounts and the changes at the identity provider.
   By then every human access token and browser session from before has expired, and every ID token from before is too old to exchange.
   ID tokens matter because storage exchanges one that is up to 10 minutes old, even if the provider now refuses the person.
   Service-account tokens keep working until their own expiry.
   The 2 minutes allow for clock differences, and larger ones add to the wait.
1. Lift the fence only when all the steps above are done.

Before you turn sign-in on the forge back on without accounts, restrict the forge's client at the identity provider in the same way.

### Change the provisioning mode

A pod reads the mode at startup.
In a rolling update, an old pod in `automatic` mode could still create an account after the switch to `restricted`.
So drain the sign-ins and fence every old pod first, for a switch in either direction:

1. [Close accounts](#close-accounts) on every pod.
1. Start new pods with the new mode, the same pin and the real `-oidc-client-id`.
   Give all of them the same flags, and send them no traffic yet.
1. Wait until every new pod logs `account directory confirmed`.
1. Send the traffic to the new pods, and stop the closed ones.
   Make sure that no pod with the old mode is left or can come back, such as from an old ReplicaSet.
1. [Record the evidence](recovery.md#keep-the-evidence-current) of the last generation.
   In `automatic` mode, repeat that on a schedule.

## Operator tasks

Operators use the `margit` CLI, which calls the Storage API ([ADR 0040](adr/0040-cli-commands-and-client.md)).
The `margit pr` commands [read pull requests](#read-pull-requests-with-the-cli), [change pull requests](#change-a-pull-request-with-the-cli) and [manage reviewer listings](#reviewers) through the forge, with separate host and token settings.
Releases publish it as `margit_<version>_<os>_<arch>.tar.gz` for Linux and macOS on `amd64` and `arm64`.

| Command | Needs |
|---|---|
| `margit org create <org>`, `org view <org>` | `host:admin` |
| `margit repo create <org>/<repo> [--default-branch <ref>]` | `<org>/*:admin` |
| `margit repo list <org>`, `repo view <org>/<repo>` | Read on the repositories shown |
| `margit repo edit <org>/<repo> [--visibility public\|private] [--default-branch <ref>]` | Admin on the repository |
| `margit signer-key list`, `signer-key add <key file> [--title <title>]`, `signer-key remove <fingerprint>` | A person's token with `write` or `admin` on some repository. `remove` also takes `host:admin`, for anyone else's key |
| `margit admin token issue --name <name> --scope <scope>... --ttl <duration>` | `host:admin` |
| `margit admin token revoke --id <token ID> \| --subject <subject>` | `host:admin` |
| `margit admin account suspend --subject <subject>` | `host:admin` |
| `margit admin account reactivate --subject <subject> --event-id <event ID>` | `host:admin` |
| `margit admin verify <org>/<repo>` | `host:admin` |
| `margit admin usage <org>/<repo>` | `host:admin` |

- `--host` names the server, then `MARGIT_HOST`, then the only host logged in with `margit auth login`.
  A bare `host[:port]` means `https://host[:port]`.
- `MARGIT_TOKEN` gives the token for the host in `MARGIT_HOST`, and there it wins over a stored token.
  Set without `MARGIT_HOST`, it is a usage error.
- `--json` writes the response body as JSON.
- `--default-branch` takes a full ref name, and `repo create` defaults to `refs/heads/main`.
- `admin token issue` prints the token alone to stdout, and its ID and expiry to stderr.
  `--ttl` is at most `8784h`, and the server refuses `host:admin` in `--scope`.
- `admin verify` exits 1 when the report lists a problem.
  With `--git`, the server also looks for missing objects and forged pack indexes, and the command exits 1 unless that check ran to its end.
  `git error` then says why it didn't.
  A pod runs one such check at a time and refuses another with 429.
  It prints `replay stopped at` when the backward replay stopped at an entry of a type the server doesn't know, so only the entries above it were checked against the manifest.

The audit log has no CLI command yet.
Read it with `GET /-/api/v1/audit`.

### Identify a human subject

Get the person's exact `sub` for the client from the IdP's administrator.
Don't take it from the person or from `margit auth status`, which shows what a token says without verifying it.
Save the value as a single JSON string in `sub.json`, for example `"alice"`.
Set `ISSUER` to storage's exact `-oidc-issuer` value, including any trailing slash.

The subject is `oidc-<issuer key>:<sub>`.
The key is the first 16 bytes of the SHA-256 digest of that issuer string in lowercase hex ([ADR 0025](adr/0025-oidc-subject-issuer.md)).
If you check an audit event, compare the whole subject.
An old issuer may have assigned the same `sub` to someone else.

```sh
SUBJECT=$(python3 -I -X utf8 -c '
import hashlib, json, sys

issuer = sys.argv[1]
sub = json.loads(sys.stdin.buffer.read().decode())
if not issuer or not isinstance(sub, str) or not sub:
    sys.exit("missing issuer or invalid sub")
if any(ord(c) < 32 or 127 <= ord(c) <= 159 for c in sub):
    sys.exit("use the Storage API for a sub with control characters")
key = hashlib.sha256(issuer.encode()).hexdigest()[:32]
sys.stdout.buffer.write(("oidc-" + key + ":" + sub).encode())
' "$ISSUER" < sub.json)
```

Stop if the command fails.
A shell variable can't hold NUL and `$(...)` drops trailing newlines, so a control character could make the command name someone else.
For such a subject, build the full subject in a JSON tool and call the [suspension](spec/13-storage-api.md#43-account-suspension) or [revocation](spec/13-storage-api.md#11-tokens) route directly, keeping the subject out of shell variables and arguments.

### Suspend an account

A suspension refuses every credential of a person on every pod, and holds when they sign in again ([ADR 0083](adr/0083-account-suspension.md)).
Both commands need [accounts enabled](#enable-accounts) on every pod.
A pod with accounts off answers 501 with `accounts are not enabled on this server`.
In that case, [end the person's access without accounts](#end-access-without-accounts), which lasts only while the person can't sign in at the IdP.

1. [Set `SUBJECT`](#identify-a-human-subject) for the account's issuer and verified `sub`.
   Always build it with that command, even if the raw `sub` already looks like `oidc-<issuer key>:alice`.
   The `margit` commands check only the shape of the subject, so passing such a `sub` directly can suspend or reactivate someone else.
1. Suspend the account, and keep the event ID that the command prints:

   ```sh
   margit admin account suspend --subject "$SUBJECT"
   ```

   An account that is already suspended stays as it is, and the command prints the event ID of that suspension.
1. Find and revoke the service-account tokens that the person issued or knows, because a suspension doesn't cover them.
   Fence token issuance and drain the pods first, under the conditions in [End access without accounts](#end-access-without-accounts).

To let the person back in, name the suspension to lift:

```sh
margit admin account reactivate --subject "$SUBJECT" --event-id "$EVENT_ID"
```

The person then signs in again, because credentials issued before `not before` stay refused.
That time is about a minute after the reactivation, so a sign-in before it fails.
Administrators can't reactivate their own account.

Both commands send one request, never try again and follow no redirect.
With `--json`, success writes an `AccountStatus` with the event ID in `.event_id`.
A conflict writes an `AccountConflict` with `.account.event_id`, `.message` and `.request_id` ([Spec 13](spec/13-storage-api.md#43-account-suspension)).

Exit 1 can mean the command couldn't write a confirmed result.
Read stderr before deciding whether to retry.
Look for `the outcome is unknown` first, because that message can also end in one of the others.

| Message | Meaning | Next step |
|---|---|---|
| `the outcome is unknown` | The change may have taken effect or may still do so, for example because the reply was lost or the server answered 500 | Don't retry. Settle the outcome as below |
| `request succeeded` | Storage confirmed the state, but writing stdout failed | Save the account and event ID from stderr. Don't retry |
| `the change doesn't apply or was superseded, and account holds the confirmed current state` | A 409 confirms the current state. Your change may have taken effect before another change superseded it | Check `suspended` and compare the event ID with yours before acting |
| `too many account changes on this server, try again later` | A 429 means no slot came free in 30 seconds. This request changed nothing | Wait 10 seconds before trying again, as the server asks in `Retry-After` |
| `forbidden` | The token has no `host:admin` scope | Use a `host:admin` token |
| `administrators can't reactivate their own account` | The account to reactivate is your own | Ask another administrator |
| `the subject has no account` | No account is bound to the subject | Check the subject |
| `not found` | The pod runs a version without these routes | Upgrade every pod |
| `accounts are not enabled on this server` | The pod has accounts off, so it can't suspend anyone | [End the person's access without accounts](#end-access-without-accounts) |
| Missing or incomplete output without a clear result | Exit status alone can't tell you whether the change took effect | Treat the outcome as unknown |

Error messages include the request ID when the error response had one, also when the outcome is unknown.
For a 500 or a 503, storage logs the cause under that ID.
The command reports a 500 as unknown, because a proxy can turn a 503 for an unknown outcome into one.
If a proxy changes the status but leaves the message `the server could not establish the outcome, so check the account's current state and event ID`, the command still reports an unknown outcome.

After a 500, a 503 or any other unknown outcome, don't run `suspend` or `reactivate` for the account again until you have settled the first request ([ADR 0083](adr/0083-account-suspension.md)):

1. Save the subject, the time you sent the request and the request ID, if the message has one.
   For a reactivation, also save the event ID you passed.
1. If you were suspending the account, [end the person's access without accounts](#end-access-without-accounts) now, but skip the last step there, which reopens accounts.
1. Complete every step of [Close accounts](#close-accounts) that you haven't done yet, and keep accounts closed while you do the rest.
   A proxy can deliver your request more than once and to any pod, including one that started later, and each delivery gets its own request ID.
   So a logged failure or the exit of the original pods doesn't show that every delivery has finished, but a closed pod refuses them all.
   What you read before accounts were closed can miss a change.
1. Restore access to the live bucket and the account archive.
1. Confirm the live generation.
   The signed directory at `auth/accounts` and its audit intent must verify and match the archive record of that generation.
   The archive records must form an unbroken history from the pinned starting generation, with none after the live one ([Spec 3](spec/03-bucket-layout.md#44-account-directory)).
   They must also match your evidence from outside both buckets, as [Close accounts](#close-accounts) requires.
   margit has no operator command for this check yet.
   If you can't complete it, the outcome is unresolved.

   If only the record of the live generation is missing, a closed pod can't export it.
   Go on only if the live generation directly follows the last record, the rest of this check passes, and independent evidence positively shows that the missing record [never existed](recovery.md#what-the-command-refuses).
   Without that evidence, start no pod with open accounts, because it would write the record again and hide a loss.
   With it, make this one exception to keeping accounts closed:

    1. Start one pod with the pin, its real client IDs and `-account-provisioning=disabled`, and make sure that no client or proxy can reach it.
    1. Wait until it logs `account directory confirmed` with the live generation.
       Then stop it, wait until it has exited, and make sure that none of its store requests can still land.
    1. Repeat this whole check, now with the exported record, before you go on.

   If the pod doesn't confirm that generation, stop it and treat the outcome as unresolved.
   Another attempt needs evidence that covers this pod's run too.
1. Read the account's `suspended` and event ID in the confirmed generation, and compare the event ID with the signed history in the archive.
   Use a service-account token with `host:admin` for the audit requests below, because closed pods refuse human credentials.
   To see who made a change, read `GET /-/api/v1/audit/<event ID>`.
   Its `actor` and `request_id` name the administrator and the request.
1. List the audit log from at least one minute before you sent the request to the end of the log, and find the intents of every delivery by actor, account and change.
   `since` compares with the clock of the pod that wrote the event, which can be a minute behind yours.
   If the clocks may have differed by more, start earlier by that much.
   Don't stop at the time the last old pod exited, because a pod's clock can also be ahead.
   Leave out a matching intent only if its event ID or request ID shows that it belongs to another request.
   The request ID in the message finds only one delivery.
   An event that you find only by listing the audit log is an attempt, and doesn't prove that the change took effect.
1. Use this table to decide whether you can retry:

| Signed history up to the confirmed live generation | Outcome | Next step |
|---|---|---|
| Holds an event of your request | The change took effect, even if a later change superseded it | Don't retry. Decide from the current state |
| Holds no event of any delivery of your request, and you completed every step of [Close accounts](#close-accounts) before you read it | The change didn't take effect, and can't while accounts stay closed | Reopen accounts, and retry only if the current state still calls for it |
| Anything else, including when you can't identify the intents of your request | Unresolved | Don't retry. Keep accounts closed, and repeat the steps when you have the missing evidence |

Reopen accounts only once the outcome is settled and the conditions in [Close accounts](#close-accounts) hold.
If you ended the person's access, you must also have shown that the cutoffs cover every subject, as [End access without accounts](#end-access-without-accounts) requires.
When the table allows a retry:

- Run `reactivate` with the same event ID only if that suspension is still in effect.
  The command can only lift the suspension it names.
  If it reports a conflict, read the current state and event ID.
  An active account means that the suspension has been lifted, for example by another administrator.
  If the account has a newer suspension, decide separately whether to lift it and use its own event ID.
- Before you run `suspend` again, check with the other administrators that nobody has reactivated the account since, because a second request would suspend it again.
  A successful command prints the event ID of the suspension in effect.
  A 409 reports a reactivation that overtook your request.

### End access without accounts

Without accounts, storage can't tell which subjects belong to one person.
The IdP can give the CLI, storage's browser login and the forge a different `sub` for the same person ([ADR 0077](adr/0077-storage-accounts.md)), and a revocation covers only the subject it names.
A browser session under a subject that you miss can read for up to 8 hours, and a CLI token keeps its scopes for as long.

Don't use a human administrator's token here.
With accounts on, storage checks that administrator's account first, so the request can fail with 500 while the account directory is unavailable.
Set `MARGIT_HOST`, and set `MARGIT_TOKEN` to a service-account token with `host:admin` that the person doesn't know.
Without one, run `margit-store token revoke` with `-subject "$SUBJECT"` [in a pod](#commands-in-a-pod) instead of the command below.

1. Disable the person at every IdP that a storage pod still uses, so that they can't sign in again or refresh a token.
1. List every `-oidc-issuer`, `-oidc-client-id`, `-oidc-cli-client-id` and `-oidc-forge-client-id` that any storage pod used in the last 9 hours, including values you have replaced.
   Tokens and sessions last 8 hours, and they can keep working after the configuration that issued them is gone.
1. Ask each issuer's administrator for the person's `sub` for each of its clients on the list.
   If you can't get one, the person can keep access under it until 8 hours and 1 minute after the last pod with that client stopped.
   The minute is the clock difference allowed between storage pods, and a larger difference adds to it.
1. For each distinct pair of issuer and verified `sub`, set `ISSUER` to that issuer, [set `SUBJECT`](#identify-a-human-subject) and revoke it, even if the audit log has no `token_issued` or `session_grant` event for it.
   The person may still hold an unexchanged ID token issued just before you disabled them, and storage accepts ID tokens up to 10 minutes old.

   ```sh
   margit admin token revoke --subject "$SUBJECT"
   ```

   Check that each command succeeds and save the cutoff it prints.
   The cutoff covers ID tokens, access tokens and browser sessions with an earlier issue time.
   Each pod sees the revocation within 10 seconds plus one bucket GET ([Spec 9](spec/09-auth.md#62-pod-cache-and-revalidation)).
1. Fence sign-ins and token issuance for everyone, because a request that passed the revocation check earlier can still return a credential, however long it takes.

    - Before you replace the pods, refuse `POST /-/api/v1/tokens` on every network path to them, because closed pods still issue service-account tokens.
      Stop every `margit-store token issue` command, and let nobody start another.
    - If any pod has accounts on, [close accounts](#close-accounts) on every pod.
    - Otherwise replace every pod with one that has no `-oidc-` or session secret flags, and no `-public-url` unless webhooks are on.
      Such a pod can't issue a credential to a person, but accepts the tokens that people already have.

   The fence is complete once every old pod has exited and no delayed store request of an old pod can still land.
   The exit ends the requests that a pod had accepted, but the store can still apply a write that the pod had already sent, such as the manifest update of a push.
   A revocation doesn't stop that write, and neither the exit nor the time since then shows that it is gone.
   [Confirm an interrupted initialization](#confirm-an-interrupted-initialization) has an example of how to establish that.
   Until you have, a push by the person can still commit.
1. Check that the cutoff of each subject is later than the issue time of everything issued to it.
   A pod or IdP whose clock ran ahead can have issued something with a later time, and correcting the clock doesn't change that.

    - List the subject's `token_issued` and `session_grant` events from before the revocation to the end of the audit log.
      The issue time is 8 hours before `expires`.
      Revoke each credential that the cutoff doesn't cover with `margit admin token revoke --id <token or session ID>`, which works whatever its issue time is.
    - Ask the IdP's administrator for the latest `iat` in an ID token issued to the person.
      If the cutoff isn't later, revoke the subject again and compare the new cutoff.

   Keep the fence until you have shown this for every subject.
1. Revoke the service-account tokens that the person issued or knows, by token ID and only once the fence is complete.

    - First revoke every `host:admin` token that the person knows or could have read, and wait until every pod sees the revocations.
    - Then list the `token_issued` events of the last 367 days, to the end of the audit log.
      Revoke each token that the person issued or could have read, and each one whose `actor_token_id` names such a token, even one that has expired.
      Repeat this for the tokens you add until you find no more.
      An event with the actor `operator` doesn't name who ran the command, so establish that from other records or revoke the token.
    - If the person could read a token key, replace that key on every pod, because the audit log can't show tokens made with it outside margit.

   Keep refusing token issuance until every revocation command has succeeded and every pod has had time to see the last one.
   A `token_revoked` event alone doesn't prove that a revocation took effect.
1. End the fence by replacing the pods again.
   If the outcome of a suspension or reactivation is unknown, skip this step and keep accounts closed until you have settled it as in [Suspend an account](#suspend-an-account).
   If you closed accounts, first meet the conditions for reopening in [Close accounts](#close-accounts).
   With accounts off, a fenced pod can have accepted a request before it saw a revocation, a push included.
   The person's access has ended only once every fenced pod has exited and no delayed store request of a fenced pod can still land.

### First steps

A new deployment has no organizations, and only `host:admin` can create one.

1. Issue a `host:admin` token in a pod, as [Commands in a pod](#commands-in-a-pod) shows.
   The Storage API never issues `host:admin` ([ADR 0036](adr/0036-storage-api-admin.md)).
1. Create an organization:

   ```sh
   export MARGIT_HOST=git.example.com MARGIT_TOKEN=<host:admin token>
   margit org create acme
   ```

1. Issue a token with `acme/*:admin` and create repositories with it.
   A new repository is private.

   ```sh
   MARGIT_TOKEN=$(margit admin token issue --name acme-admin --scope 'acme/*:admin' --ttl 720h) \
     margit repo create acme/cluster-config
   ```

1. Issue scoped service-account tokens for Flux and Tekton with `margit admin token issue`.
1. Run `unset MARGIT_TOKEN`, because it wins over a stored token for `MARGIT_HOST`.

### Commands in a pod

`margit-store token issue`, `token revoke` and `key revoke` need the bucket and the signing private keys, so run them in a storage pod, which has both.
They write audit events with the actor `operator` ([ADR 0026](adr/0026-audit-log.md)).
Use them for the first `host:admin` token, for `key revoke`, and when the Storage API is unavailable.
Otherwise use `margit admin`, whose audit events name the caller.

```sh
kubectl exec deploy/margit -- margit-store token issue \
  -store=s3 -bucket=margit -s3-endpoint=https://s3.example.com -s3-path-style \
  -signing-key-dir=/etc/margit/signing -token-key-dir=/etc/margit/tokens \
  -key-id=<token key ID> -name=admin -scope=host:admin -ttl=24h
```

| Command | Flags besides the store and key flags |
|---|---|
| `token issue` | `-key-id`, `-name`, `-ttl` up to `8784h`, and `-scope`, repeatable |
| `token revoke` | `-id <token ID>`, or `-subject <subject>` to revoke every token of the subject issued until now |
| `key revoke` | See [Signing keys](#signing-keys) |
| `review enable` | See [Enable review in a repository](#enable-review-in-a-repository) |
| `signer-keys init`, `sign`, `restore` | See [Signer keys](#signer-keys) and [Restore the signer keys](recovery.md#restore-the-signer-keys) |

Pass the same store flags as the pod's `serve`.
`token issue` prints the token once.
The token's subject is `serviceaccount:<name>`.
A revocation reaches every pod within 10 seconds plus one bucket GET.

### Storage API routes

Clients that don't use the CLI call the Storage API directly.
An admin of a repository reads and replaces its [ref policy](spec/13-storage-api.md#63-ref-policy) with `GET` and `PUT` on `/-/api/v1/repos/<org>/<repo>/ref-policy`.
A rule protects its branch from force pushes and deletion.
Create a branch before you set a rule that requires approvals or checks, because the rule refuses every push to it, and leave the number at 0 until the repository can use approvals.

**Don't set `required_checks` in a repository without review.**
The rule refuses every push to its branch, also with 0 approvals, and a merge needs [review enabled](#enable-review-in-a-repository), which no release can do yet.
Storage accepts the rule without a warning, because an admin must be able to set it again after a restore.
With review, a merge also needs a `success` for its source commit from every service account that the rule names, [reported](spec/13-storage-api.md#49-check-results) with the scope `check`.
How much reports slow down pushes to the same repository isn't measured yet.

Start CI work only after storage acknowledges its `pending` report.
A refused report can leave the previous run's success current.
If the pipeline cannot confirm the report, fail the job visibly.

- On 409 `check_busy`, the reporter can resend the identical report at most twice for contention, with increasing randomized backoff within its original deadline.
  Keep the original `id`, `after`, marker, reporter and other values.
  Follow the [restart and lost reply rules](spec/13-storage-api.md#491-reporting).
- Stop on `check_conflict`, even if an older server mentions contention in its message.
  Never advance `after` to publish a stale result.

To unfreeze a branch, an admin of the repository reads the policy, takes `required_checks` out of the rule, and sends the policy back with the revision it had.
Send the other rules along, because a `PUT` replaces all of them.

- With `required_approvals` at 1 or more, the branch still refuses every push and moves only through an approved merge, which needs review.
- With `required_approvals` at 0 and no `required_checks`, everyone with write access can fast-forward the branch with a push again.
  Set it to 0 if review is unavailable, because the branch stays frozen otherwise.

If a `PUT` gives a 409 with the code `manifest_too_large`, [make room in the manifest](recovery.md#make-room-for-a-ref-policy).

These routes need a `host:admin` token:

| Task | Route |
|---|---|
| Issue a service-account token, not `host:admin` | `POST /-/api/v1/tokens` |
| Revoke a token or a subject | `POST /-/api/v1/revocations` |
| [Suspend an account](#suspend-an-account) | `POST /-/api/v1/accounts/suspend` |
| [Reactivate an account](#suspend-an-account) | `POST /-/api/v1/accounts/reactivate` |
| [Remove a signer key](#signer-keys), with a person's token | `DELETE /-/api/v1/signer-keys/<fingerprint>` |
| Read the audit log | `GET /-/api/v1/audit` |
| Verify a repository's signatures and packs | `POST /-/api/v1/repos/<org>/<repo>/verify` |
| Read a repository's storage use | `GET /-/api/v1/repos/<org>/<repo>/usage` |

The Storage API is described in [Spec 13](spec/13-storage-api.md) and `pkg/api/storageapi/v1/openapi.json`.

### Gitea commit statuses

`margit-store serve -gitea-status` enables the Forgejo SDK v3.0.0 version probe, `CreateStatus` and `ListStatuses` ([Spec 13](spec/13-storage-api.md#410-gitea-commit-statuses)).
All three need a token, even for public repositories.
Give the reporting service account `acme/app:status` for `acme/app`.
Add `acme/app:read` only if it also needs to list statuses on that private repository.
A reporter can learn whether the repository has a commit by posting its ID.
Keep credentials out of descriptions, contexts and URLs.

These unsigned rows never satisfy a required check.
A rejected report can leave an earlier `pending` or `success` visible.
A delayed success can appear above a newer failure, and repeating a POST after a lost reply can add a duplicate.
All reporters and contexts share 30 rows per commit, so even a duplicate can evict another reporter's only row.
Use [native checks](spec/13-storage-api.md#49-check-results) for merge rules.

Before `v0.1.0`, use `Recreate` for upgrades, including [release candidates](adr/0070-release-candidates-for-v0.1.0.md).
If you enabled `-gitea-status` on an earlier build of `main` that served only the two GETs, remove the flag before upgrading.
Keep the flag off until every storage pod supports writes and turn it off before rollback ([ADR 0131](adr/0131-gitea-commit-statuses.md)).

## Forge database

Git and the repository browser run without PostgreSQL.
The optional `margit-forge database` commands manage the [collaboration schema](architecture.md#forge-database-migrations).
Use an existing, dedicated database and a role with permission to create the schema and manage its tables.

Mount a private file containing one PostgreSQL URL.
For example, a deployment using a client certificate can use the following form.

```text
postgres://migrator@db.example.org:5432/forge?sslmode=verify-full&sslrootcert=/certs/ca.pem&sslcert=/certs/client.pem&sslkey=/certs/client.key
```

Name the user, host and database explicitly.
Percent-encode special characters in credentials.
Use `sslmode=verify-full` for remote connections.
Only a literal loopback IP address permits `sslmode=disable`.
Unset `PGSERVICE` and supply connection settings in the file.

For a new installation only, run the following command once.

```sh
margit-forge database bootstrap -database-dsn-file /run/secrets/forge-db
```

Before upgrading, [back up the entire database](recovery.md#back-up-the-database), including the migration ledger.
Apply pending migrations and verify the resulting version.

```sh
margit-forge database migrate -database-dsn-file /run/secrets/forge-db
margit-forge database check -database-dsn-file /run/secrets/forge-db
```

Schema version 2 adds the `profiles` table, which stays empty until you turn on [profiles](#profiles).
Version 3 adds the `pull_requests` and `pull_request_versions` tables, which stay empty until you turn on the [pull request API](#pull-request-api).
Version 4 adds `idempotency_keys`, moves the keys of existing pull requests there, and adds `pull_request_comments`, which stays empty until somebody comments through the API.
Version 5 adds the columns `closer_account_id` and `closer_subject` to `pull_requests`, which record who closes a pull request through the API.
They stay null on every pull request that was closed before, including those you closed by hand.
Version 6 adds the column `parent_id` to `pull_request_comments`, for replies.
It is null on every existing comment, and it needs no new grant.
Version 7 adds the `reviewer_listings` and `reviewer_assignments` tables, which stay empty until somebody uses the [reviewer routes](#reviewers) of the API.
Version 8 adds the columns `listing_operation`, `listing_expires_at` and `listing_subject` to `idempotency_keys`, for reviewer listings.
They are null on every existing key.
Version 9 adds the columns `assignment_operation`, `assignment_account_id` and `assignment_subject` to `idempotency_keys`, for reviewer assignments.
They are null on every existing key.
Version 10 adds the columns `description`, `description_revision` and `description_edited_at` to `pull_requests`.
Existing pull requests get an empty description.
Version 11 adds the `pull_request_registrations` table, and the columns `registration_pull_request_id` and `registration_version_id` to `idempotency_keys`, for registering pull requests in storage.
The columns are null on every existing key.
Only a forge that [registers](#register-pull-requests-in-storage) writes them, but the pull request API always reads five columns of the table and both new columns of `idempotency_keys`, and needs new grants for that.
Existing pull requests stay unregistered.
Version 12 adds the `merge_operations` table, the column `merge_operation_id` to `idempotency_keys`, and the states `merging` and `merged` for pull requests.
The column is null on every existing key, and existing pull requests keep their state.
Only a forge that merges through the [API](#merge-through-the-api) or [browser](#merge-in-the-browser), or [recovers merges](#recover-merges) writes them, and its role needs the grants described there.
No other role needs a new grant for them.
Version 13 adds the `automatic_version_requests` table, the columns `org` and `repo` to `pull_requests`, and the column `automatic_source_seq` to `pull_request_versions`, for versions that the forge will register by itself.
The columns are null on every existing row, and existing versions keep their author.
Only a forge that [registers](#register-pull-requests-in-storage) writes `org` and `repo`, and its role needs new grants for them.
Run the block to register again after the migration, before you start the new `serve` pods, also if an earlier build already migrated to version 13.
Without them, opening and refreshing where review is enabled are 503 after storage has registered the version, and the same request finishes once the grants are there.
Only a forge with [automatic versions](#automatic-pull-request-versions) needs grants on the new table and `INSERT` on `automatic_source_seq`.
The role of the pull request API keeps `SELECT` on the whole `pull_request_versions` table, because every route that returns a pull request reads `automatic_source_seq`.
An existing role of `serve` can already insert `automatic_source_seq` through its old grant, so [take that back](#take-back-insert-on-whole-versions).
Version 14 adds the index `automatic_version_requests_pending_idx`, which holds only the pending rows of `automatic_version_requests`, so that looking for them doesn't have to read the whole history of published and ended ones.
It also adds the index `pull_requests_open_idx`, which holds only the open rows of `pull_requests` that have a repository name.
The source poll reads both lists in each round.
The index `pull_request_registrations_opening_idx` holds only the published row that opened each pull request in `pull_request_registrations`, so that finding it doesn't have to read the rows of all refreshes.
The index `merge_operations_canceled_idx` holds only the cancelled rows of `merge_operations`, so that counting those of one version doesn't have to read every merge of the repository.
The forge counts them before sending a request for an automatic version.
Version 14 changes no row and needs no new grant.
The migration blocks writes to all four tables while it builds the indexes.
The entry of a row that no longer belongs in one of the first two indexes can remain until a vacuum.
A scan can visit such an entry, which takes time but doesn't change the result.
Version 15 adds `position_path`, `position_side` and `position_line` to `pull_request_comments`.
They are null on all existing comments and replies.
The migration locks the table against reads and writes while it checks the new constraint.
The existing table grants cover the new columns.
Version 16 adds the approval operation ID, subject, review marker and latest withdrawal sequence to `idempotency_keys`.
They are null on existing keys.
The migration locks the table against reads and writes while it checks the constraints and builds the unique index.
An existing role of the pull request API needs the grant below even if an earlier build already migrated the database to version 16.

Without the API, the role of `serve` needs no grants on these tables.
With it, run the whole [SQL block of the pull request API](#pull-request-api) after the migration, before you start the new `serve` pods.
Also run it if the schema already has version 9 or later but an earlier build served the API, because older blocks have no grants on the reviewer tables.
Run it again if the schema already has version 11 too, because older blocks have no grants for registrations, or lack the one on `expected_version_id`.
Skip that last case for a role that already has the [grants to register](#register-pull-requests-in-storage), because the block would take some of them back.
For such a role, run the [block for versions](#take-back-insert-on-whole-versions), the block to register and this grant for version 16.
It is the only new grant for a role that already has the grants for version 15.

```sql
GRANT SELECT (approval_operation_id) ON margit_collaboration.idempotency_keys TO forge_serve;
```

- Earlier instructions granted `SELECT` and `INSERT` on the whole `pull_requests` table, and such a grant also covers columns added later.
  Until you revoke it, the role can insert a pull request that is already closed and name anyone as its closer.
  The migration doesn't change grants.
- Without the grant on `idempotency_keys`, every attempt to open, refresh or close a pull request, comment or approve a version is 503, retries included, but listing and reading still work.
  Without `SELECT` on `approval_operation_id`, reserving or retrying an approval is 503 before the forge submits it to storage.
  Without the one on `pull_request_comments`, adding and listing comments is 503.
  Without `UPDATE` on `state` and the closer columns, only closing is 503.
  Without `UPDATE` on `current_version_id`, only refreshing is 503.
  Without those on the three description columns, or `SELECT` on the five columns of `pull_request_registrations`, every route that returns a pull request or a diff is 503.
  Without `SELECT` on the two registration columns of `idempotency_keys`, every request that starts a registration is 503 and stores nothing, and so is every retry of one that started earlier.
  Without those on `reviewer_listings` and `reviewer_assignments`, the reviewer routes are 503, except `GET {repo}/reviewers/self`, which returns the consent value without using the database.
  Earlier builds with version 5 had a block without one or both of these grants, so run the block again if you used it.
  Successful reads therefore don't show that the upgrade is complete.

After the upgrade, a build that knows only an earlier version reports `incompatible collaboration schema`.
With [profiles](#profiles) on, the profile page returns 503 and sign-ins create no profiles on pods whose build doesn't match the schema.
The pull request API returns 503 there too.
To go back to the earlier build, [restore the backup from before the migration](recovery.md#restore-the-database), which loses everything written since.

A failed command can leave earlier migration steps committed.
After a lost connection, check the ledger before retrying.
If an existing installation reports a missing schema, stop and investigate the target and backups.
Bootstrapping an empty replacement cannot restore collaboration data.
[recovery.md](recovery.md#forge-database) describes restores, drills and partial failures.

### Take back INSERT on whole versions

Earlier instructions granted `INSERT` on the whole `pull_request_versions` table, which also covers `automatic_source_seq` from schema version 13.
With that grant, whoever has the credentials of the role can add an automatic version for any pending row in `automatic_version_requests`, even though the role can't use that table.
PostgreSQL checks a foreign key without the privileges of the role, so the key doesn't stop this.
The migration doesn't change grants.

Run this block for every role of `serve` that has used the pull request API, unless you run the [block of that API](#pull-request-api), which contains the same statements.
Run it as the owner of the tables:

```sql
BEGIN;
REVOKE INSERT ON margit_collaboration.pull_request_versions FROM forge_serve;
GRANT INSERT (repository_id, pull_request_id, id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
  ON margit_collaboration.pull_request_versions TO forge_serve;
COMMIT;
```

- The `REVOKE` is needed because a grant on columns doesn't narrow a grant on the whole table.
- Run this before turning on [automatic versions](#automatic-pull-request-versions), either before or after the migration to version 13.
  If polling is already on, stop it first and reapply its grants before restarting it, because the block also takes back `INSERT` on `automatic_source_seq`.
- The grants to [register](#register-pull-requests-in-storage), to [merge](#grants-to-merge) and to [recover merges](#recover-merges) stay.
  Registering needs `INSERT` on `created_at`, which the block includes.
- To check the result, run the query of the [pull request API](#pull-request-api) with the lines for the other grants that the role has.
  With polling off and the old grant it lists `column pull_request_versions.automatic_source_seq` with `INSERT`.

## Web UI

`margit-forge serve` is an optional process that shows repositories in a browser ([ADR 0074](adr/0074-web-ui-architecture.md)).
A visitor picks a repository on the front page and browses its branches, tags, directories, text files, commit history and commit diffs.
Anyone can browse public repositories.
With [sign-in](#sign-in) turned on, users can also browse the private repositories they can read.
With the [pull request API](#pull-request-api) turned on too, signed-in users can read [pull requests](#pull-request-pages).
Releases don't include it, so build it with `just build`.

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `:8090` | Listen address, plain HTTP |
| `-admin-listen` | none | Listen address for [metrics](#forge-metrics), plain HTTP without authentication |
| `-trace-collector` | none | In-cluster HTTPS origin for [request tracing](#forge-request-tracing) |
| `-trace-ca-file`, `-trace-cert-file`, `-trace-key-file` | none | Dedicated CA bundle, client certificate chain and matching private key, all in PEM files |
| `-trace-percent` | `1` | Percentage of requests to sample when tracing is on, from 1 to 100 |
| `-storage-url` | none, required | URL of `margit-store`, `https://host[:port]` |
| `-clone-url` | `-storage-public-url` | Storage's `-public-url`, as `https://host[:port]`, from which users clone. The page of a repository's root directory shows it, and has no Clone control without either flag. `-storage-public-url` also turns on [approval links](#approval-links) and needs the pull request API |

- Give it a host name of its own, apart from the one of `margit-store`, and terminate TLS at the ingress.
- It needs no bucket access, signing keys or token keys, and a database only for [profiles](#profiles) and the [pull request API](#pull-request-api).
- It calls the Storage API anonymously for visitors who aren't signed in, and with a short-lived read token for those who are.
  It never forwards the browser's cookies or headers.
  Only the pull request API forwards a caller's own access token.
- Set request rate and connection limits per address at its ingress.
  A branch or tag page makes two Storage API calls, the first page of a history four, a file page five, and a repository or directory page six.
  A directory page makes one more if the directory has a README.
  A commit page makes two, or one for an initial commit.
  The page that compares two revisions makes four to nine, and storage runs git for up to four of them.
  A search for files makes two, each time the visitor stops typing, and needs storage with the `paths` route.
  A tag page makes one more if storage can't answer with the signatures, and a branch page if it can't answer with the commits.
  An organization page makes one for every 30 repositories.
  The front page makes one, for which storage reads up to 500 repositories from the bucket, and three times as many objects or more in a pod that has started since.
  Each of these pages makes one more call when the visitor is signed in, which reads two objects from the bucket.
  The [profile page](#profile-page) makes two and reads the forge database.
  A list of pull requests makes four, the session's included, or six with the [form to open one](#forms-to-open-and-refresh), and reads the forge database.
  The [pull request pages](#pull-request-pages) of one pull request make four to eleven, or up to thirteen with the [forms](#pull-request-forms) on, and read it too.
  A history, commit, compare or tag page with [signed](#signer-keys) commits or tags reads the forge database too, if the visitor is signed in.
  It waits at most a second and works without an answer.
  Storage sees them all coming from the forge.
  Opening the file page of a directory makes one more.
  The last commit of a file or directory comes from its history.
  Git reads the whole history of the ref if only one commit changed that path, and the page waits at most 3 seconds for it.
- Each image that a Markdown file shows from its repository is one more Storage API call, or two when the visitor is signed in, on every view.
  A raw file and the page of an image file cost the same.
  A pod serves 8 images and raw files at once, which takes up to 40 MiB of memory.
  A `file failed` line in the log means that storage or the limit refused one.
  The visitor sees the alternative text of an image, or an error for a raw file.
- Leave room for 512 MiB of memory and 2 more processes with their threads in each pod.
  The forge starts its own binary to format Markdown and color code, at most twice at a time.
  Without that room the kernel can stop the whole container.
- A `render text` line in the log means that a page shows some text unformatted, and gives the reason and the route.
  `all children are busy` on many pages means that slow files keep both processes occupied.
- The front page needs storage with the `/-/api/v1/repos` route, and otherwise asks for the name of an organization.
  A `list repositories` line in the log means that it did so because storage or a limit refused the list, or because the list took more than 10 seconds.
  A pod makes at most 4 front pages at once, so they can't block the other pages.
- With `-browser-pull-requests`, the front page of a signed-in person makes one more storage call and one database query.
  The query reads the whole `reviewer_assignments` table.
  A `list waiting pull requests` line in the log means that storage or the database failed or took more than 2 seconds.
  The page then says so and still lists the repositories.
- Use `GET /-/assets/style.css` as a probe, because it answers without calling storage.
  Don't use `GET /`, which makes storage read every repository's state for each probe.

To try it locally without sign-in, point the forge at the HTTPS origin of your store and open <http://localhost:8090>.

```sh
just run margit-forge serve -listen=localhost:8090 -storage-url=https://git.example.com
```

### Forge request tracing

Use the [shared tracing flags and collector policy](#request-tracing) with `margit-forge serve`.
The forge traces public requests except `/-/assets/`, with or without a database or metrics listener.
A `storage.call` ends at the response headers or a transport error, so it leaves out time spent reading a large body.

### Forge metrics

With `-admin-listen`, for example `-admin-listen=:8091`, each forge pod serves Prometheus metrics at `/metrics` on that address, and nothing else.
The flag is off by default ([ADR 0129](adr/0129-forge-metrics-listener.md)).

Anyone who can reach the port can read merge counts and the load of the database.
Keep it off the ingress, and add a NetworkPolicy before you set the flag:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: margit-forge
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: margit-forge
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ingress-nginx
      ports:
        - port: 8090
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
      ports:
        - port: 8091
```

- The forge exits at startup if it can't open the address.
  If the listener fails later, the log has a `metrics listener` line and the forge keeps serving.
- It isn't a probe.
  A failed scrape says nothing about the public listener.
- A scrape reads only the pod's memory, so it works while the database or storage is down.

| Metric | Type | Watch for |
|---|---|---|
| `margit_forge_merge_request_duration_seconds{result}` | histogram | `pending` and `error`, and slow `committed` requests |
| `margit_forge_merge_duration_seconds{result}` | histogram | `canceled`, which are merges that people asked for and didn't get |
| `margit_forge_db_transaction_duration_seconds{operation,result}` | histogram | `error` and `timeout`, and slow `ok` transactions |
| `margit_forge_db_connections_in_use` | gauge | Staying at `margit_forge_db_connections_max`, which is 10 |
| `margit_forge_db_connections_open`, `margit_forge_db_connections_idle` | gauge | Context for the one above |
| `margit_forge_db_connection_waits_total` | counter | Any steady increase |
| `margit_forge_db_connection_wait_seconds_total` | counter | Its rate divided by that of the waits is the average wait |
| `margit_trace_spans_dropped_total{reason}` | counter | `active_limit` for concurrent requests, `span_limit` for excess steps, `sealed` for late steps or `queue_full` for a backlog |

Without `-database-dsn-file`, the metrics that start with `margit_forge_db_` are absent.
[Spec 12](spec/12-operations.md#517-forge-metrics) defines each metric, its label values and its buckets.

#### Find out why a merge didn't finish

`margit_forge_merge_duration_seconds_count{result="committed"}` counts the landed merges that the forge recorded, each at most once over all forge pods.
If a pod loses the database's reply to its commit or stops before it counts the merge, no pod counts it.
A request that ended as `pending` can still land, so don't count requests for that.
To find the cause of `pending` requests, compare them with [storage's results](#approvals-and-merges) for `operation="merge"` at the same time.

| Forge | Storage or database | Cause |
|---|---|---|
| `pending` | `denied` or `conflict` in storage | Storage refused the merge, for example for a missing approval. The forge cancels it after 15 minutes |
| `pending` | `unknown_outcome` or `error` in storage | The object store or git failed in storage |
| `pending` | `committed` in storage, `error` or `timeout` for `operation="write"` in the forge | The merge landed, but the forge couldn't confirm that it recorded it. If the database doesn't have the outcome, recovery records it once the database is back. If only the reply to the commit was lost, the outcome is there, but no pod counts the merge |
| `pending` | nothing in storage | The forge can't reach storage |
| `error` | `error` or `timeout` in the forge's transactions | The database is down or slow, or its records contradict each other |
| `error` | `ok` in the forge's transactions | Storage didn't answer the checks before the merge, or the check of the caller's access after it |

An `error` alone doesn't tell whether the merge landed, because the forge can fail after it recorded the outcome.
`margit_forge_merge_duration_seconds_count` counts the merge in that case.

If requests are `pending` and no merge is ever recorded as `committed` or `canceled`, check that [`-recover-merges`](#recover-merges) is on and that the forge can reach storage.

#### Tell a slow database from a full pool

```promql
histogram_quantile(0.95, sum by (le, operation) (rate(margit_forge_db_transaction_duration_seconds_bucket[5m])))
sum by (operation, result) (rate(margit_forge_db_transaction_duration_seconds_count[5m]))
rate(margit_forge_db_connection_wait_seconds_total[5m]) / rate(margit_forge_db_connection_waits_total[5m])
```

- `error` on a few transactions while the others are `ok` can mean that records contradict each other, for example after a restore.
  The forge's log can have a line with `inconsistent records` then, but it reports some of these errors only as `the database failed`.
- `error` on every transaction means that the database is down, refuses the forge, or has the schema of another build.
  Run `margit-forge database check` to see which.
- `timeout` or slow transactions without waits for a connection mean that the database or the network to it is slow.
- Slow transactions with waits mean that the pool is full.
  The duration includes the wait, so look at the average wait before you blame the database.
- `rolled_back` is normal.
  The database worked, and the request asked for something that isn't there or isn't allowed.
- With `-recover-merges`, each pod reads the database at least every 10 seconds or so, so an outage shows without any visitors.

The first event with a label value on a pod is [missing from `rate()` and `increase()`](#measure-a-pipeline-or-a-poller), so use the form described there in an alert on a rare result.

### Sign-in

Sign-in is off by default ([ADR 0075](adr/0075-browser-sessions.md)).
It needs [human login](#human-login) on storage, and storage applies the same groups claim and scope map to it.

- A session lasts 8 hours and is never extended.
- The tokens of a session can only read.
  Every repository scope of the user becomes `read` on the same target, and `host:admin` is dropped.
  With the [pull request forms](#pull-request-forms) on, storage also records where the user could write, and the forge can only ask about it.
- The scopes are fixed at sign-in, so a change to a user's groups or to the scope map applies from the next sign-in.
- The browser holds only a cookie with the session ID and a random secret.
  Storage tokens stay in the forge, live at most 5 minutes and serve one page request each.
- Any forge pod can serve any request, so no sticky routing is needed.

#### OIDC client

Register a third client at the IdP, separate from those in `-oidc-client-id` and `-oidc-cli-client-id`:

- It is confidential and uses the authorization code flow with PKCE (S256).
- Use `client_secret_basic` or, if the issuer advertises only that option for client secrets, `client_secret_post`.
  The forge defaults to HTTP Basic when discovery omits the authentication methods.
- Its redirect URI is `<forge public URL>/-/callback`, with the host in lowercase and without `:443`.
- Its ID tokens carry the claim in storage's `-oidc-groups-claim`.
  If the IdP adds that claim only for a certain scope, add the scope to the forge's `-oidc-scopes`.
- It needs no refresh scope.

#### Flags

Storage needs these flags besides those for human login:

| Flag of `margit-store serve` | Default | Meaning |
|---|---|---|
| `-oidc-forge-client-id` | empty | The forge's client ID, which turns on `/-/sessions` |
| `-session-secret-file` | empty | File with the session secret, required with `-oidc-forge-client-id` |
| `-previous-session-secret-file` | empty | File with a second accepted session secret, only while it rotates |

The forge needs every flag here except the last two, or none of them:

| Flag of `margit-forge serve` | Default | Meaning |
|---|---|---|
| `-public-url` | empty | The forge's own external URL, `https://host[:port]` |
| `-oidc-issuer` | empty | The same issuer URL as on storage |
| `-oidc-client-id` | empty | The forge's client ID, the value of storage's `-oidc-forge-client-id` |
| `-oidc-client-secret-file` | empty | File with that client's secret |
| `-session-secret-file` | empty | File with the session secret, the same as on storage |
| `-login-key-file` | empty | File with the key that encrypts the login cookie |
| `-csrf-key-file` | empty | File with the key that protects the sign-out and pull request forms, and makes the intent and consent values of the [pull request API](#pull-request-api) |
| `-oidc-scopes` | `openid` | Comma-separated scopes to request, `openid` included |
| `-oidc-algorithms` | As on storage | Accepted ID token signature algorithms, which must match storage's if you set them there |

#### Secrets

| Secret | Storage pods | Forge pods |
|---|---|---|
| Session secret | Yes | Yes |
| OIDC client secret of the forge | No | Yes |
| Login key | No | Yes |
| CSRF key | No | Yes |

The session secret, the login key and the CSRF key are each 32 random bytes in unpadded URL-safe base64.
Generate each one separately, because the forge refuses to start when two of them are equal:

```sh
umask 077
for f in session-secret login-key csrf-key; do
  openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > "$f"
done
```

- Every forge pod needs the same files.
- Mount them from Secrets, one for storage with only the session secret and one for the forge with all four.
- Both processes read the files only at startup, so a changed Secret needs a rollout.
- The session secret grants no repository access by itself.

#### Rollout

Before enabling sign-in, exclude `sessions/*` from both [backup](recovery.md#backup) and [restore](recovery.md#restore-a-bucket).
Restoring a session without its logout marker can restore access.

If storage has an [account directory](#initialize-the-account-directory), read `forge_client_id` in its current pin before you change any flag.
Storage's `-oidc-forge-client-id` must equal that value exactly, or the pod starts with [closed accounts](#close-accounts) and nobody can sign in, including CLI users.

- If the pin names a client ID, use that ID for the forge's OIDC client and on both storage and the forge.
  Storage pods with open accounts already have it, together with `-session-secret-file`.
- If the pin has `forge_client_id=""`, don't enable browser sign-in.
  No command can add a client ID to an existing directory yet.
  Leave both flags off storage, and don't edit the pin or initialize another directory.

If you plan to enable accounts later, choose the forge's client ID first and pass it to `account init`.

Enable sign-in on storage first.

1. Upgrade every storage pod to a build with `/-/sessions`, and wait until no older pod runs.
   An older pod exits on the new flags and doesn't serve the endpoints.
1. Register the OIDC client, with the client ID from the pin if there is one, and create the two Secrets.
   Keep the session secret that storage already uses.
1. Add `-oidc-forge-client-id` and `-session-secret-file` to storage if they aren't set, and wait until every pod has them.
   With accounts on, also wait until every pod logs `account directory confirmed`.
1. Add the sign-in flags to the forge and roll it out.
   A forge pod fetches the issuer's discovery document at startup, so it can't start while the IdP is unreachable.
1. Sign in, open a private repository, sign out, and check that the same URL then shows "Not found".

While the forge rolls out, a sign-in that reaches a pod without the flags fails, and the user can start it again.

#### Turn sign-in off

Start with the forge.
[Profiles](#profiles) and the [pull request API](#pull-request-api) need sign-in, so a forge pod that keeps their flags doesn't start without it.

1. If the forge polls, [stop automatic versions](#automatic-pull-request-versions) and take back their grants while keeping any shared grants for merging or recovery.
1. If the forge's database role has any [grants to merge](#grants-to-merge), [take them back](#take-back-the-grants-to-merge) while the forge still has all its flags.
   Don't continue while a merge is pending.
1. In one rollout of the forge, remove the sign-in flags together with all of these that are set:
    - `-database-dsn-file` and every `-profile-*` flag
    - `-reviewer-secret-file`, `-forge-credential-file`, `-recover-merges` and `-api-merges`
    - `-browser-pull-requests`, `-storage-public-url` and `-browser-merge`
1. If the forge registered pull requests, take back the grants to register as in [Register pull requests in storage](#register-pull-requests-in-storage).
   A request whose registration is still pending can't finish until the flags are back.
1. Remove `-oidc-forge-client-id` and the session secret flags from storage only if its pods have no account pin.
   With a pin, keep them, because removing them closes accounts.

The database keeps its profiles and pull requests.

To go back to a storage build without `/-/sessions`, turn sign-in off on the forge first.
Such a build has no account enforcement either, so with a pin, do the downgrade as part of [Roll back account enforcement](#roll-back-account-enforcement).
Remove the storage flags that the older build doesn't know in the same rollout that starts it, and leave the pin file and the directory unchanged.

#### Network

- Terminate TLS in front of the forge, because browsers send its cookies only over HTTPS.
- Pass the `Cookie`, `Origin` and `Sec-Fetch-Site` headers through unchanged, because sign-out and the [pull request forms](#pull-request-forms) check them.
- Leave the query string of `/-/callback` out of the ingress's access log, because it holds the login code.
  The forge's own log leaves it out.
- Don't log the `Location` header of the forge's answers.
  The answer that sends a person to storage to confirm a merge has the merge ticket there ([ADR 0113](adr/0113-browser-merge-handoff.md#the-ticket)).
  No release serves that route yet.
- The forge connects to `-storage-url`, the issuer, and the token and JWKS endpoints that the issuer's discovery document names, all over HTTPS.
  With [request tracing](#forge-request-tracing), it also connects directly to the collector over mutual TLS.
- Only the forge calls `/-/sessions`.
  If it reaches storage through an internal HTTPS origin, block that path at the public ingress.

#### Rotation

Storage accepts two session secrets, so rotating that secret interrupts nobody:

1. On storage, set `-session-secret-file` to the new secret and `-previous-session-secret-file` to the old one, and roll out.
1. On the forge, set `-session-secret-file` to the new secret and roll out.
1. On storage, remove `-previous-session-secret-file` and roll out.

After a leak, replace the secret on both sides without `-previous-session-secret-file`.
Signed-in pages, sign-in and sign-out then fail until both rollouts finish, and sessions continue afterwards.

The forge accepts one value of each of its other secrets:

| Secret | Effect of replacing it |
|---|---|
| Login key | Sign-ins in progress fail, and the user starts again |
| CSRF key | Sign-out from a page loaded before the change is refused until the page is reloaded. A comment or close from such a page is refused once, and the answer has a new form. A description is refused, and the answer links to the pull request. The [pull request API](#pull-request-api) refuses every earlier intent and consent value with 409 |
| OIDC client secret | Sign-ins fail on pods whose secret the IdP doesn't accept, so let the IdP accept both during the rollout if it can |

None of them ends a session.
While a rollout replaces the login key or the CSRF key, sign-in or sign-out can also fail when two requests reach pods with different keys.
While the CSRF key is replaced, the API can answer 409 to a valid intent value for the same reason.

Keep storage pod clocks within one minute of each other and of the object store.
A slower pod can reject a newly created session or read token if the issuing pod is more than a minute ahead.

#### Ending sessions

- **Sign out** ends the session on every storage pod, and leaves the user's session at the IdP alone.
  If storage can't confirm it, the forge says so and keeps the cookie, so the user can try again.
- `margit admin token revoke --id <session ID>` ends one session.
  The ID is in the `session_grant` audit event, and in storage's `created browser session` log line.
- `margit admin token revoke --subject <subject>` ends the sessions and access tokens of [that exact subject](#identify-a-human-subject).
  [Revoke each subject](#end-access-without-accounts) if the person's clients have different ones.
- A revocation reaches every pod within 10 seconds plus one bucket GET.
- When storage can't check a session, the forge answers 503 and keeps the cookie.
  It never falls back to anonymous access.
- GC deletes the objects under `sessions/` once the session has expired and they are older than 7 days.
  Don't delete the `ended` objects by hand, because that can bring a signed-out session back until it expires.

### Profiles

A profile gives a person a readable handle, without a registration form ([ADR 0082](adr/0082-forge-profiles.md)).
Profiles are off by default.
They need [sign-in](#sign-in), the [forge database](#forge-database) and [accounts](#enable-accounts) on the storage pods.
Without accounts a sign-in creates no profile.

| Flag of `margit-forge serve` | Default | Meaning |
|---|---|---|
| `-database-dsn-file` | empty | File with the PostgreSQL URL, which turns profiles on |
| `-profile-assign-handles` | `false` | Create profiles for people who have none |
| `-profile-handle-claim` | none | ID token claim that new handles are made from |
| `-profile-handle-format` | none | `full` for the whole claim or `local-part` for the text before the `@`, required with a claim |
| `-profile-reserved-handles` | none | Comma-separated handles that no claim can take, besides `admin` and `margit` |

The forge refuses to start when these flags contradict each other or the DSN file is unusable.
It doesn't connect to PostgreSQL at startup, so run `margit-forge database check` before a rollout.

#### Handles

Without a claim, a handle is `user-` and 16 characters derived from the account ID, so it reveals nothing about the person.
With a claim, the forge lowercases the text, replaces each run of characters other than `a-z` and `0-9` with `_`, and trims `_` from both ends.
A person still gets the `user-` handle when the claim is missing, isn't a string or ASCII, or gives a handle that is empty, over 64 characters, reserved or taken.
The `email` claim also needs `email_verified` to be `true`.

This example makes `kn_netic_dk` from the verified address `kn@netic.dk`:

```sh
margit-forge serve ... \
  -oidc-scopes=openid,email \
  -database-dsn-file=/run/secrets/forge-serve-db \
  -profile-assign-handles \
  -profile-handle-claim=email \
  -profile-handle-format=full \
  -profile-reserved-handles=root,support
```

- The example exposes the address through the handle, so use it only where people may see each other's addresses.
- **A handle is permanent.**
  A changed address, another login of the same account and new flags don't change it, and no command renames it.
  Check that the ID tokens hold the claim before you turn on assignment, because a missing claim gives people permanent `user-` handles.
  Roll out the required scopes on every forge pod with assignment disabled.
  Wait ten minutes after the last old pod stops so its login cookies expire before you enable assignment.
- Select a claim that users can't edit, because the first person with a name keeps it.
- A handle proves no identity and grants no access.
- People see their own handle on the [profile page](#profile-page), and nobody else's.
  A person who registers a [signer key](#signer-keys) agrees that signed-in visitors see the handle beside the commits and tags signed with it, in every repository they can read.
  Later, others will also see it beside a collaboration record in a repository they can read.

#### Sign-in with profiles

- Every sign-in makes two more Storage API calls, and refuses the user when storage refuses the session or names another subject.
  Give the forge the same `-oidc-issuer` as storage, character by character, or every sign-in fails.
- Upgrade every storage pod to a build with `GET /-/api/v1/caller` first.
- The forge spends at most two seconds on the profile.
  If storage or PostgreSQL doesn't answer in time, the user is signed in without a profile, and the next sign-in tries again.
  The log then has a `signed in without a profile` line, without the user's identity.

#### Profile page

With profiles on, the header links signed-in users to `/-/profile`, which shows their handle.
The page never creates a profile, and works while handle assignment is off.

| Status | Meaning |
|---|---|
| 401 | The visitor isn't signed in, or storage refused the session |
| 403 | Storage denied the request for the caller's identity |
| 404 | The user has no storage account or no profile, or profiles are off |
| 503 | Storage or PostgreSQL failed or took over two seconds, the schema doesn't match the build, or a storage pod lacks `GET /-/api/v1/caller` |

The forge logs the cause of a 503 without the user's identity.

#### Database role

Give `serve` a role of its own that can't change the schema or existing profiles.
It must have no administrative attributes, own nothing and be a member of no other role:

```sql
GRANT USAGE ON SCHEMA margit_collaboration TO forge_serve;
GRANT SELECT ON margit_collaboration.schema_migrations TO forge_serve;
GRANT SELECT, INSERT ON margit_collaboration.profiles TO forge_serve;
```

Each forge pod opens at most 10 connections.

#### Restore safety

A database restore, or a failover to a standby that lacks commits, can lose handles that people already have, and the forge can't detect that.
A new person could then take somebody else's handle.

- Before you set `-profile-assign-handles`, set up the [history of the `profiles` table](recovery.md#restore-missing-handles).
- Before any pod uses a restored database, or a promoted standby that lacks commits, remove `-profile-assign-handles` from every pod and stop the pods that still run with it.
  Existing profiles are kept, and sign-in works without creating new ones.
- Set the flag again only after you have restored the missing handles and every forge pod uses that database.
  If you can't restore them, leave it off.

### Pull request API

API clients can open, list, read, refresh, close and, with a flag of its own, [merge](#merge-through-the-api) pull requests, edit their descriptions, read their diffs, approve a version, add and list comments, and [find and assign reviewers](#reviewers) ([Spec 14](spec/14-forge-api.md), [ADR 0076](adr/0076-pull-request-versions.md)).
The API is off by default, and turning it on also turns on the web UI's [pull request pages](#pull-request-pages).

A pull request is eligible for independent review only if the forge [registered it in storage](#register-pull-requests-in-storage) when it was opened, which is off by default.
One that was opened without registration never becomes eligible.
The [approval route](#approve-through-the-forge) is on whenever the pull request API is on.
The API merges only with [`-api-merges`](#merge-through-the-api), which is off by default, and storage decides about every merge.
Any person with an account and write access can close a pull request, and nothing opens it again.
Only the person who opened it can edit its description.
The same people can refresh one after a push, which adds a version with the new commits and keeps the earlier ones.
Comments can't be changed or removed through the API, and responses don't name their authors.
A diff lists commits and changed files, or is a patch of at most 1 MiB for `Accept: text/plain`.
The patch of a single changed file has a route of its own with the same limit ([Spec 14](spec/14-forge-api.md#651-one-file)).
Upgrade every storage pod before the forge, because this route is 422 for every file while a storage pod doesn't know the request.
Every patch is 503 while a storage pod doesn't send the headers `Margit-Merge-Base` and `Margit-Head-Oid`, and the page of a pull request then has a notice in place of the diff of a whole version.
A proxy between the forge and storage has to pass both headers on.

Every diff names its branches and commits in five response headers, which can be almost 3 KiB long together ([Spec 14](spec/14-forge-api.md#65-diff)).
A proxy in front of the forge has to pass on every `Margit-*` response header and accept at least 4 KiB of response headers.
With a lower limit it can refuse diffs between branches with long names.

| Flag of `margit-forge serve` | Default | Meaning |
|---|---|---|
| `-reviewer-secret-file` | empty | File with the reviewer secret, which turns on the API and the web UI's pull request pages. Needs `-database-dsn-file`, and so [sign-in](#sign-in) |
| `-forge-credential-file` | none | File with the forge's own credential, which [registers pull requests in storage](#register-pull-requests-in-storage). Needs `-reviewer-secret-file` |
| `-automatic-versions` | `false` | [Polls for source moves](#automatic-pull-request-versions). Needs `-forge-credential-file`, storage permission and database grants |
| `-recover-merges` | `false` | [Settles pending merges](#recover-merges) in the background. Needs `-forge-credential-file` and grants of its own |
| `-browser-merge` | `false` | [Reserve a merge in the browser](#merge-in-the-browser). Needs `-browser-pull-requests`, `-storage-public-url` and `-recover-merges` |
| `-api-merges` | `false` | Lets people [merge through the API](#merge-through-the-api). Needs `-recover-merges`, grants of its own, and storage pods that all enforce required checks |

The API needs all of these:

- [Accounts](#enable-accounts) on every storage pod, because only a person with an account can open, refresh, describe, close or merge a pull request, approve a version, comment or use the reviewer routes.
- The same reviewer secret on every storage pod, in the flag of the same name on `margit-store serve`.
  While storage has no secret or another one, every attempt to open, refresh, describe, close or merge a pull request, approve a version or comment is 503, and so is every reviewer route.
- The [forge database](#forge-database) at schema version 16.
- These grants besides those for [profiles](#database-role), for a new role and for one from an earlier version.
  Run the block as the owner of the tables, which is the role that ran the migrations:

  ```sql
  BEGIN;
  REVOKE SELECT, INSERT ON margit_collaboration.pull_requests FROM forge_serve;
  GRANT
    SELECT (repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, created_at,
      description, description_revision, description_edited_at),
    INSERT (repository_id, id, opener_account_id, opener_subject, title, description, current_version_id),
    UPDATE (state, current_version_id, closer_account_id, closer_subject,
      description, description_revision, description_edited_at)
    ON margit_collaboration.pull_requests TO forge_serve;
  REVOKE INSERT ON margit_collaboration.pull_request_versions FROM forge_serve;
  GRANT
    SELECT,
    INSERT (repository_id, pull_request_id, id, author_account_id, author_subject,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
    ON margit_collaboration.pull_request_versions TO forge_serve;
  GRANT SELECT, INSERT ON margit_collaboration.pull_request_comments TO forge_serve;
  GRANT SELECT (repository_id, pull_request_id, version_id, expected_version_id, state)
    ON margit_collaboration.pull_request_registrations TO forge_serve;
  REVOKE SELECT ON margit_collaboration.idempotency_keys FROM forge_serve;
  GRANT
    SELECT (repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
      listing_expires_at, listing_subject, assignment_operation, assignment_account_id,
      registration_pull_request_id, registration_version_id, approval_operation_id),
    INSERT
    ON margit_collaboration.idempotency_keys TO forge_serve;
  GRANT
    SELECT (repository_id, account_id, acting_subject, expires_at),
    INSERT (repository_id, account_id, acting_subject, expires_at),
    UPDATE (acting_subject, expires_at),
    DELETE
    ON margit_collaboration.reviewer_listings TO forge_serve;
  GRANT
    SELECT (repository_id, pull_request_id, account_id),
    INSERT (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject),
    DELETE
    ON margit_collaboration.reviewer_assignments TO forge_serve;
  COMMIT;
  ```

  The role can't use `automatic_version_requests`, or `org` and `repo` of `pull_requests`, which only a forge that registers writes.
  It can't insert `automatic_source_seq` either, so it can't add an automatic version, even for a pending row in that table.
  The role can't insert `state` or the closer columns, so every pull request it creates is open and has no closer.
  Closing needs `UPDATE` on those three columns and sets them together.
  Refreshing needs it on `current_version_id`, and editing a description on the three description columns.
  The grant can't limit it to open pull requests, so whoever has the role's credentials can replace the recorded closer of a closed one with another account and subject, or open it again.
  They can also set the states `merging` and `merged`, which stop closing, refreshing, merging and changing the reviewers.
  Only a forge that merges through the [API](#merge-through-the-api) or [browser](#merge-in-the-browser), or [recovers merges](#recover-merges) sets them itself.
  They can also make another version of the same pull request the current one, and replace anyone's description.
  The role can't read the closer columns, and the API never returns them.
  The five columns of `pull_request_registrations` tell whether a person registered a version, and every route that returns a pull request reads them.
  For a version that the forge registered by itself, `automatic_source_seq` and the registration that opened the pull request, the one with a null `expected_version_id`, tell it, so reading one needs nothing on `automatic_version_requests`.
  It reads the two registration columns of `idempotency_keys` because the key of a registered version names only its registration, and a retry finds the version through it.
  With the same five columns, that is also enough to answer a retry with 409 after storage refused the registration, or after a close or another refresh came first.
  The role can't read the rest of a registration, and can't insert, change or delete one.
  A forge that [registers](#register-pull-requests-in-storage) needs more grants.
  A key never changes after its insert, and the role has no `UPDATE` on `idempotency_keys`, so it can't make a retry return another pull request or version.
  For an approval retry the role can read the operation ID, but it can't read `approval_subject`, `approval_marker` or `approval_withdrawal_seq`.
  On the reviewer tables, the role can't change whom a listing or an assignment names.
  It can't read the assigner in `reviewer_assignments`, or the subject that assigned or removed a reviewer in `idempotency_keys`.
  It can still find out which account did either, because `idempotency_keys` names that account, the reviewer and the pull request, and a retry has to read them.
  It reads `acting_subject` and `listing_subject` only because PostgreSQL requires that to list a person or renew a listing.
  Whoever has the role's credentials can still list, assign or remove anyone who has a profile.
  Each `REVOKE` is needed because a column grant doesn't narrow a grant on the whole table.
  They have no effect on a new role.
  They don't remove privileges that the role gets from another role, from `PUBLIC` or from another grantor.
  Such a grant can cover the whole table or a single column, so check that this query returns no rows.
  It lists every privilege on the schema's tables that the role has beyond this block and the one for [profiles](#database-role), whichever grant it comes from.
  `acldefault` names the table privileges that the server knows, so `MAINTAIN` is included from PostgreSQL 17.
  A line that ends in `WITH GRANT OPTION` means that the role can give that privilege to others.
  Remove only that right with `REVOKE GRANT OPTION FOR` if the role needs the privilege itself.
  The query also lists `CREATE` on the schema and every role that the role is a member of, because it can use that role's privileges with `SET ROLE` even when it doesn't inherit them.
  Revoke what it lists, and grant the role directly what it still needs.
  For a role that [registers pull requests](#register-pull-requests-in-storage), change the query first as described there.

  ```sql
  WITH allowed (tab, privilege, cols) AS (VALUES
    ('schema_migrations', 'SELECT', '{*}'::text[]),
    ('profiles', 'SELECT', '{*}'),
    ('profiles', 'INSERT', '{*}'),
    ('pull_requests', 'SELECT',
      '{repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, created_at,
        description, description_revision, description_edited_at}'),
    ('pull_requests', 'INSERT',
      '{repository_id, id, opener_account_id, opener_subject, title, description, current_version_id}'),
    ('pull_requests', 'UPDATE',
      '{state, current_version_id, closer_account_id, closer_subject,
        description, description_revision, description_edited_at}'),
    ('pull_request_versions', 'SELECT', '{*}'),
    ('pull_request_versions', 'INSERT',
      '{repository_id, pull_request_id, id, author_account_id, author_subject,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at}'),
    ('pull_request_comments', 'SELECT', '{*}'),
    ('pull_request_comments', 'INSERT', '{*}'),
    ('pull_request_registrations', 'SELECT', '{repository_id, pull_request_id, version_id, expected_version_id, state}'),
    ('idempotency_keys', 'SELECT',
      '{repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
        listing_expires_at, listing_subject, assignment_operation, assignment_account_id,
        registration_pull_request_id, registration_version_id, approval_operation_id}'),
    ('idempotency_keys', 'INSERT', '{*}'),
    ('reviewer_listings', 'SELECT', '{repository_id, account_id, acting_subject, expires_at}'),
    ('reviewer_listings', 'INSERT', '{repository_id, account_id, acting_subject, expires_at}'),
    ('reviewer_listings', 'UPDATE', '{acting_subject, expires_at}'),
    ('reviewer_listings', 'DELETE', '{*}'),
    ('reviewer_assignments', 'SELECT', '{repository_id, pull_request_id, account_id}'),
    ('reviewer_assignments', 'INSERT',
      '{repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject}'),
    ('reviewer_assignments', 'DELETE', '{*}')
  ), tables AS (
    SELECT oid, relname, relowner FROM pg_class
    WHERE relnamespace = 'margit_collaboration'::regnamespace AND relkind = 'r'
  ), options (opt) AS (VALUES (''), (' WITH GRANT OPTION'))
  SELECT 'role ' || roleid::regrole AS object, 'MEMBER' AS privilege
  FROM pg_auth_members WHERE member = 'forge_serve'::regrole
  UNION ALL
  SELECT 'schema margit_collaboration', privilege
  FROM unnest('{CREATE, CREATE WITH GRANT OPTION, USAGE WITH GRANT OPTION}'::text[]) AS p (privilege)
  WHERE has_schema_privilege('forge_serve', 'margit_collaboration', privilege)
  UNION ALL
  SELECT 'table ' || t.relname, p.privilege_type || opt
  FROM tables t, aclexplode(acldefault('r', t.relowner)) AS p, options
  WHERE p.privilege_type NOT IN ('SELECT', 'INSERT', 'UPDATE', 'REFERENCES') -- checked for each column below
    AND has_table_privilege('forge_serve', t.oid, p.privilege_type || opt)
    AND NOT EXISTS (SELECT FROM allowed a WHERE opt = '' AND a.tab = t.relname AND a.privilege = p.privilege_type)
  UNION ALL
  SELECT 'column ' || t.relname || '.' || c.attname, p.privilege || opt
  FROM tables t
  JOIN pg_attribute c ON c.attrelid = t.oid AND c.attnum > 0 AND NOT c.attisdropped,
    unnest('{SELECT, INSERT, UPDATE, REFERENCES}'::text[]) AS p (privilege), options
  WHERE has_column_privilege('forge_serve', t.oid, c.attnum, p.privilege || opt)
    AND NOT EXISTS (SELECT FROM allowed a WHERE opt = '' AND a.tab = t.relname AND a.privilege = p.privilege
      AND (a.cols = '{*}' OR c.attname = ANY (a.cols)))
  ORDER BY object, privilege;
  ```

The secret is 32 random bytes in unpadded URL-safe base64, made like the [other secrets](#secrets).
The forge refuses to start if it equals the session secret, the login key or the CSRF key.
It reads the file only at startup.
To rotate the secret, let storage accept the old and the new one, roll out the forge with the new one, and then remove the old one from storage.

Every request that opens, refreshes, comments on, describes, closes or merges a pull request needs an intent value in the header `Margit-Write-Intent` ([Spec 14](spec/14-forge-api.md#51-the-intent-value), [ADR 0099](adr/0099-forge-writes-after-restore.md)).
Get it with the same access token before you decide on the change:

```sh
curl --fail-with-body -H @auth-header \
  https://forge.example.com/-/forge/v1/repos/acme/app/write-intent | jq -r .intent > write-intent
```

One value serves all these changes of one account in one repository until the forge's CSRF key is replaced.
Assigning and removing a reviewer need it too, but listing oneself needs [another value](#reviewers).
In the examples below, the file `auth-header` holds the caller's access token as `Authorization: Bearer <token>`.

A client that contacts storage and the forge with separate tokens can check that both resolve to the same account and repository ([ADR 0127](adr/0127-cli-write-destinations.md)).

- Upgrade all forge pods before using `GET {repo}/write-intent/checked`.
  Older pods answer 404.
  Set `Margit-Expected-Account-ID` to the human caller's `account_id` from storage's `GET /-/api/v1/caller`.
  Set `Margit-Expected-Repository-ID` to `id` from storage's `GET /-/api/v1/repos/{org}/{repo}`.
  A proxy must forward both headers and keep them, the token and the intent value out of logs.
- Require 200 and `checked_intent` before deciding on the change.
  Never fall back to `GET {repo}/write-intent` if the check fails.
  A 409 here means `write identity mismatch`.
  Check both hosts, tokens and repository paths before proceeding.
  The forge receives both IDs, and a restored copy can have the same IDs, so check the destinations before sending anything.

Generate an idempotency key once for each pull request, each comment, each refresh, each edit, each close and each merge, and keep it until the request has succeeded:

```sh
uuidgen > idempotency-key
```

The example opens a pull request with that value and key:

```sh
curl --fail-with-body -H @auth-header -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(cat idempotency-key)" \
  -H "Margit-Write-Intent: $(cat write-intent)" \
  -d '{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}' \
  https://forge.example.com/-/forge/v1/repos/acme/app/pulls
```

To read the pull request and comment on it as a developer, put that developer's token in `auth-header` and get a new `write-intent` with it.
Set `pull_id` to the `id` in the response above:

```sh
curl --fail-with-body -H @auth-header \
  "https://forge.example.com/-/forge/v1/repos/acme/app/pulls/$pull_id"
```

To find the versions from before a refresh, add `/versions` to that path.

Set `version_id` to the `version.id` that you reviewed, and generate a separate key for the comment:

```sh
uuidgen > comment-idempotency-key
```

```sh
curl --fail-with-body -H @auth-header -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(cat comment-idempotency-key)" \
  -H "Margit-Write-Intent: $(cat write-intent)" \
  -d "{\"version_id\":\"$version_id\",\"body\":\"Why is this a list?\"}" \
  "https://forge.example.com/-/forge/v1/repos/acme/app/pulls/$pull_id/comments"
```

To reply to a comment, add its `id` to the body as `parent_id`, with the `version_id` that it is on.

To give the pull request a description, add `description` to the body that opens it, or replace the text later as the same person.
Set `revision` to the `description_revision` of the pull request that you read, and generate a separate key:

```sh
uuidgen > description-idempotency-key
```

```sh
curl --fail-with-body -H @auth-header -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(cat description-idempotency-key)" \
  -H "Margit-Write-Intent: $(cat write-intent)" \
  -d "{\"description_revision\":$revision,\"description\":\"Finds a file by its name.\"}" \
  "https://forge.example.com/-/forge/v1/repos/acme/app/pulls/$pull_id/description"
```

A 409 with `the description has changed` means that somebody edited it since, for example in the browser.

- For changes that take an intent value, send the same request with the same key and intent value again after a 429, a 503 or a lost reply.
  A 429 and a 503 can come after the change was stored, and both have a `Retry-After` header with the seconds to wait first.
  The retry returns the first result if the first attempt succeeded, but the description, its revision and the time of its last edit as they are now.
  After an edit, the retry also returns the state as it is now.
  A caller who loses access during a request can get a 401, 403 or 404 after the change was stored, and the same retry returns the result once they have access again.
- A 409 with `intent value is stale` has one of three causes:
    - The CSRF key was replaced since the client got the value.
    - The value is for another account than that of the access token.
    - The value is for another repository.

  If the client sent the key before and got no success, the change may exist, so it must follow the [retry rules of Spec 14](spec/14-forge-api.md#51-the-intent-value) and not only get a new value.
  It must never send an edit of a description again, because a restored database can have another text at the same revision.
- Builds before the intent value ignore the header.
  After a restore, turn the API on only when every forge pod runs a build that checks it.
- The forge sees each caller's token with all of its scopes.
  Terminate TLS in front of the forge, protect the hop behind the ingress, and keep `Authorization` headers out of its logs.
- Opening or refreshing a pull request makes up to six Storage API calls, or up to nine if it is [registered](#register-pull-requests-in-storage), and closing one, commenting on a whole version or editing a description makes four.
  A new line comment makes up to seven, including the comparison and file patch.
  Getting an intent value makes three.
  Reading a pull request makes four, or five if its version is outdated and both branches exist, or if the first 100 branches of the repository don't show whether it is outdated.
  Reading a diff and each kind of list of pull requests or comments make three.
  Opening and refreshing a pull request, reading a diff and that fifth call each compare commits, which takes one of storage's read slots.
  A pod runs 16 of these requests at once, and 16 more of the reviewer routes, and answers 503 to more.
- The log has a `forge api` line with the failed step for a storage or database error, without the caller's identity.
  The warning `submit approval: outcome unknown` means that the forge got no usable answer to its approval POST.
  It names neither the request nor the caller.
  `storage refused the reviewer secret` means that the two sides have different secrets.
  The warning `forge api: fast_forward unknown` means that reading a pull request succeeded, but storage gave no valid comparison of its branches in time, or too little time was left to ask for one.
- Remove the flag from every forge pod before you restore the database, the bucket or one manifest, and follow [Restore with the pull request API](recovery.md#restore-with-the-pull-request-api).
  Follow those steps also if the API was on earlier and is off now.

#### Approve through the forge

`POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/approvals` takes a human reviewer's bearer token with write access.
It needs neither a forge credential nor an intent value.
The browser still uses [storage's approval page](#approval-page).

- Save the forge origin, path, account, login subject, a fresh idempotency key and the [request body](spec/14-forge-api.md#625-approving-a-version) before sending.
  Use the diff headers of the reviewed version, storage's review marker and the latest withdrawal sequence.
  Use 0 only if there was no withdrawal.
- A 200 gives the sequence number at which storage recorded the approval.
  It can have been withdrawn since.
  Only the four exact [storage refusals](spec/14-forge-api.md#625-approving-a-version) with status 409 say that storage refused this send.
  A failed final access check can hide a committed approval.
  After that failure or a lost reply, keep the outcome unknown until a retry with the same key, request and login gets a matching success.
- A success takes five Storage API calls.
  The forge gives the whole request 90 seconds, so approvals that consistently take longer can time out on every attempt.
  `margit approve` sends its approvals directly to storage.

#### Read pull requests with the CLI

`margit pr list` and `margit pr view` need a token with read access even for a public repository ([ADR 0126](adr/0126-cli-pull-request-reads.md)).
They need no profile, reviewer listing or write access.
Check the forge's host before giving it the token, because that host receives the token with all its scopes.
Use HTTPS even on loopback.
Neither command accepts `--host` or uses a stored login, `MARGIT_HOST` or `MARGIT_TOKEN`.

Sign in at `https://<storage host>/-/auth/login` on the storage that the forge uses.
Copy the token when storage shows it, then run these commands with your forge's host and repository.

```sh
read -rs MARGIT_FORGE_TOKEN
export MARGIT_FORGE_TOKEN MARGIT_FORGE_HOST=forge.example.com
margit pr list acme/app --limit 50
```

- The list covers all states and defaults to the newest 30 pull requests.
  The limit can be 1 to 10,000.
  `--json` writes one array, empty as `[]`.
  A notice on stderr says when more items remain, also with `--json`.
- Copy an ID from the list and run `margit pr view acme/app <pull-request-id>` for the description and a branch comparison.
  `--json` writes one object.
  A merged pull request can be outdated because the merge moved the target.
  If `independent_review_eligible` is false, no approval of this version can count as independent review.
  A true value doesn't guarantee that an approval counts.
- Each GET has 60 seconds including the body, so a slow view can time out before the forge's 90 seconds run out.
  A 404 can mean that the API is off, the repository is unavailable to the caller or the pull request is missing.

#### Change a pull request with the CLI

Upgrade all forge pods for the [checked intent](#pull-request-api) first.
Use separate HTTPS origins for storage and the forge, even on loopback.
Check both before giving the CLI either token.
Set `MARGIT_FORGE_HOST` and `MARGIT_FORGE_TOKEN` as [above](#read-pull-requests-with-the-cli), with write access to the repository.
Use a [storage login](#operator-tasks) for the same human account with read access to the repository.
`--host` selects storage only.

To open a pull request, name two different branches in the repository by their full refs.
Use a title of 1 to 256 characters.
The optional `--description-file` takes UTF-8 text.
The 16 KiB limit covers the entire JSON request, including escapes.

```sh
margit pr open acme/app --title 'Add search' --source-ref refs/heads/topic --target-ref refs/heads/main --description-file description.txt --host https://git.example.com
```

Set `PULL_ID` and `VERSION_ID` to the IDs of the pull request and the version you reviewed.
Any writer can refresh an open pull request at its current version.
This records a new version even if neither branch moved.

```sh
margit pr refresh acme/app "$PULL_ID" "$VERSION_ID" --host https://git.example.com
```

For a comment, write UTF-8 text in `comment.txt`.

```sh
margit pr comment acme/app "$PULL_ID" "$VERSION_ID" --body-file comment.txt --host https://git.example.com
```

Add `--parent-id <comment-id>` to reply to a comment on that version.
Newlines are preserved and the 16 KiB limit includes JSON escapes and the other fields.
Success prints the comment ID or, with `--json`, the comment.

To ask a [listed reviewer](#reviewers) other than the opener, or remove an assignment, use the exact handle.
Put `--` before a handle that starts with a dash.
The handle can appear in shell history and process listings.

```sh
margit pr assign acme/app "$PULL_ID" alice --host https://git.example.com
margit pr unassign acme/app "$PULL_ID" --host https://git.example.com -- -reviewer
```

Success prints `assigned`, `already assigned` or `unassigned` and the quoted handle.
`--json` prints an object with the handle or `null` for removal.
A replay reports the original result even if the assignment has changed since.

Any writer can close an open pull request at its current version.
This ends the pull request without merging it.
Only the opener can edit the description, even after a close or merge.

```sh
margit pr close acme/app "$PULL_ID" "$VERSION_ID" --host https://git.example.com
margit pr edit acme/app "$PULL_ID" --host https://git.example.com
```

For `edit`, read the current description and revision on stderr before entering the path to the replacement file.
An empty file clears the description.
The same UTF-8 and size limits apply as for a comment.

`merge` asks storage through the forge to fast-forward the target branch to the source commit of the version you reviewed.
It needs the [API merge rollout](#merge-through-the-api), including `-api-merges`, `-recover-merges` and review enabled in the repository.
No release can enable review yet.

```sh
margit pr merge acme/app "$PULL_ID" "$VERSION_ID" --host https://git.example.com
```

`open`, `refresh`, `close`, `edit` and `merge` print the pull request and version IDs.
`--json` prints the pull request without a branch comparison.
A replay returns the original version with the current description fields and, for an edit, the current state.

For each command, check both hosts and the exact inputs on stderr before typing the code.
Each storage and forge request has three minutes including the response body.
The CLI waits up to two minutes for forge headers.
If the answer is lost, use the [retry command](recovery.md#retry-a-pull-request-change) printed before the send.

#### Register pull requests in storage

Storage takes approvals only for a pull request version that it has registered itself ([ADR 0087](adr/0087-review-storage.md#operations)).
With `-forge-credential-file`, the API registers each new pull request, and the later versions of a registered one, before it shows them ([Spec 14](spec/14-forge-api.md#52-registering-in-storage)).
Without the flag it registers nothing.

Registration also needs review to be enabled in the repository, and no release can enable it yet.
Until then storage names no review marker, and the forge opens and refreshes as before, with one exception.
The forge reads at most 16 MiB of a comparison, and with the flag the comparison for opening a pull request also has a field for the marker, even when there is none.
A comparison just below the limit can then exceed it, and the request is 422 instead of opening the pull request.
With `-browser-pull-requests` too, the flag also turns on the [forms to open and refresh](#forms-to-open-and-refresh), which never work without registration.

The file holds one line, `<client ID>:<secret>`, with the ID and the secret of a [forge client](#forge-clients) on storage.
This writes it for the client ID `forge` from the file `forge-client-secret` made there:

```sh
umask 077
printf 'forge:%s\n' "$(cat forge-client-secret)" > forge-credential
```

- Mount the file from a Secret of the forge, and give every forge pod the same one.
  Never put the credential in a flag or an environment variable.
- The forge refuses to start if the flag is empty, if the file is missing or malformed, or if the secret equals the session secret, the login key, the CSRF key or the reviewer secret.
  It also refuses if the OIDC client secret file contains the secret, as when both flags name the same file, because the forge sends the client secret to the identity provider.
  This check covers the whole file, including the trailing whitespace that the forge trims from the client secret before it uses it.
  The password in the file of `-database-dsn-file` must not contain the secret either, also not percent-encoded.
  An error about the credential file quotes neither its content nor its path.
- It reads the file only at startup, so a changed Secret needs a rollout.
  [Forge clients](#forge-clients) has the steps to rotate the secret.
- The forge doesn't check the credential with storage at startup.

The database role needs these grants besides the block above.
Give them only to the role of a forge that registers, and run this as the owner of the tables:

```sql
BEGIN;
GRANT INSERT (created_at) ON margit_collaboration.pull_requests TO forge_serve;
GRANT INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests TO forge_serve;
GRANT
  SELECT,
  INSERT (repository_id, pull_request_id, version_id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker),
  UPDATE (state, unresolved_sends)
  ON margit_collaboration.pull_request_registrations TO forge_serve;
COMMIT;
```

- Run this block again each time after the block above, whose first `REVOKE` also takes back `INSERT` on `created_at`, `org` and `repo`.
  If the role is to keep the [grants to merge](#grants-to-merge), run that block again too.
  If it also polls, repeat the [automatic version grants](#automatic-pull-request-versions) after the block above, because the API block removes `SELECT` on `org` and `repo` and `INSERT` on `automatic_source_seq`.
- The role stores the repository's name on a pull request when it publishes a registered version.
  Only the poll needs to read the name.
  The name is only for that lookup, and `repository_id` still says which repository the pull request belongs to.
  A pull request that was opened with registration before the upgrade has no name until somebody refreshes it with registration.
  One that was opened without registration never gets a name, also when the forge registers now.
  The API still refreshes it without registration, and the [forms](#forms-to-open-and-refresh) refuse to.
  Don't fill in a name by hand.
- The role can't change what a registration names, insert one that is already published, or delete one.
  It still has no `UPDATE` on `idempotency_keys`.
- Whoever has the role's credentials can mark a pending registration as published, which makes `independent_review_eligible` true.
  Storage still refuses to approve a version that it didn't register.

To check the grants, run the query above with these lines added after the one for `schema_migrations`.
If the forge polls, also add the lines for [automatic versions](#automatic-pull-request-versions).
It must return no rows:

```sql
    ('pull_requests', 'INSERT', '{created_at}'),
    ('pull_requests', 'INSERT', '{org, repo}'),
    ('pull_requests', 'UPDATE', '{org, repo}'),
    ('pull_request_registrations', 'SELECT', '{*}'),
    ('pull_request_registrations', 'INSERT',
      '{repository_id, pull_request_id, version_id, author_account_id, author_subject,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker}'),
    ('pull_request_registrations', 'UPDATE', '{state, unresolved_sends}'),
```

Turn registration on in this order:

1. Upgrade every storage pod to a build that has the registration routes and returns the review marker in a comparison.
   With an older pod, opening a pull request is 503 once the forge has the flag.
1. Add the forge to [`-forge-clients-file`](#forge-clients) on storage, with the ID of every repository where review will be enabled, and roll out storage.
1. [Migrate the forge database](#forge-database) to version 16, and then run the [block of grants of the API](#pull-request-api).
   Do both before you start the new forge pods, because they read `pull_request_registrations` even without the flag.
   Without the grants, every route that returns a pull request or a diff is 503.
1. Upgrade every forge pod to a build that has the flag, because an older one exits on it.
1. Run the block of grants above and the query.
1. Add `-forge-credential-file` to every forge pod, and wait until no pod without it is left.
   Do this before you enable review in a repository, because a pod without the flag opens pull requests that can never become eligible there.

What a 503 leaves behind depends on how far the request came.
The forge commits the pending registration together with the idempotency key before it sends anything to storage, and publishes after storage has answered:

- Before that commit, nothing is recorded under the key.
  A retry starts from the beginning, and if the flag is gone by then, it opens a pull request that can never become eligible.
- After it, the registration stays pending until a retry with the same key finishes it.
  No request with that key opens or refreshes without registration, also when the flag is gone.
- After the publication, the pull request or the new version is there, with its registration.
  The request is still 503 if the reply to the publishing commit is lost, or if storage doesn't answer the last check of read access.
  A retry gets the recorded result.

The 503 doesn't say which of these happened, so keep the flag on until a retry is 201 or 409.
Three 409s don't count, because the registration can still be pending after them:

- `another login of this account started the request, and only that login can finish it`.
  Retry with the login that sent the first request.
- `a merge of the pull request is pending`, for a refresh.
  Retry after the merge has ended.
- `intent value is stale`, which refuses only that send.
  [Spec 14](spec/14-forge-api.md#51-the-intent-value) says how to go on.

[Spec 14](spec/14-forge-api.md#52-registering-in-storage) lists the outcomes that are 409 instead.

| Cause of a 503 where review is enabled | Log line of the forge | Registration after a first request |
|---|---|---|
| The role lacks `INSERT` or the additional `SELECT` on `pull_request_registrations` | `pulls: the database failed` | Not recorded |
| The role lacks `UPDATE` on `pull_request_registrations` | The same | Pending, and not sent to storage |
| Storage doesn't accept the credential, or the client's list lacks the repository | `a registration is pending after status 403 and code "invalid_forge_client" from storage` | Pending |
| The role lacks `INSERT` on `created_at`, or `INSERT` or `UPDATE` on `org` and `repo` | `pulls: the database failed` | Pending, and storage has it |

Correct the cause, and send the same request with the same key again.
If a branch has moved before storage registered the version, the request can stay 503, because storage refuses the recorded commits and the forge can't rule out that an earlier attempt registers them.
Keep the same key for as long as the answer is 503, lost or one of the three 409s above, however long that takes.
A new key starts an independent request and leaves the first one unresolved.
When opening, an overlapping request or a later retry with the first key can then still register and publish, which makes a second pull request for the same branches.
The first request can no longer publish anything once a retry with its key is 409 with one of these messages:

- `storage refused to register the version, so a new request needs a new Idempotency-Key`
- `the pull request was closed, merged or refreshed before the new version was published`, for a refresh

Before turning registration off, [stop automatic versions](#automatic-pull-request-versions) and remove their grants.
Then check whether the role has any of the [grants to merge](#grants-to-merge), also if no build ever used them.
If it does, [take them back](#take-back-the-grants-to-merge) while every forge pod still has the flag.
The forge needs its credential to get the receipt of a pending merge or to cancel it.
Without the credential the pull request stays `merging`, and nobody can close or refresh it.

Then remove the flag from every forge pod.
Registered versions stay eligible, and new ones aren't.
A request whose registration is still pending is 503 until a pod has the flag again.
The exception is a pending refresh when a close, a merge or another refresh has committed first, which is 409 with or without the flag.
Then take the grants to register back:

```sql
BEGIN;
REVOKE INSERT (created_at) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.pull_request_registrations FROM forge_serve;
GRANT SELECT (repository_id, pull_request_id, version_id, expected_version_id, state)
  ON margit_collaboration.pull_request_registrations TO forge_serve;
COMMIT;
```

This block leaves the grants to merge in place.
Run the query of the [pull request API](#pull-request-api) without any added lines.
It must return no rows, and it lists the grants to merge if the role still has them.

#### Automatic pull request versions

With `-automatic-versions`, every forge pod checks the sources of open pull requests at startup and waits 30 seconds after each round.
Several pushes between checks can produce a single version.
The previous versions keep their comments and approvals.
A target move alone does not create a version.
A merge in progress delays publication.
A registered pull request without a stored repository name needs a manual refresh first.

With the flag, the API's GET and the web UI's page of an open, registered pull request also ask storage whether a branch moved and came back ([ADR 0132](adr/0132-matched-branch-movement.md)).
The version is then outdated although both branches are at the recorded commits, because storage refuses to approve it.
Each of them costs up to one extra question, and a reported move up to one more of them and two comparisons.
The page offers a refresh for such a move where [the rules of the form](spec/14-forge-api.md#621-the-refresh-form) allow one.
The form asks again when it is sent, but only if the branches alone would refuse it, with up to two questions and one more comparison.

1. Upgrade every storage pod to `v0.1.0-rc.2` before upgrading to a build that can register automatic versions.
   Use `Recreate`.
   After the first automatic version, that repository needs at least `v0.1.0-rc.2`.
1. Upgrade the forge with [registration](#register-pull-requests-in-storage) enabled.
   Keep the same forge client ID on every pod, including on restarts, so storage can repeat an answer after a lost reply.
1. Add `automatic_versions` to that [client](#forge-clients) on every storage pod and restart storage.
   The forge asks about all eligible repositories.
   Storage refuses those outside the grant, and the round continues with the others.
   Even one such repository causes a `poll for automatic versions` warning on every round on every pod.
   It counts failed pages and requests but describes only the first failure, so an expected refusal can hide another problem.
   A GET or a page of a pull request in such a repository logs `branch moves unknown` and answers from the branches alone.
   A refresh form that the branches alone refuse has the same words in its `refresh refused` line.
   Each such refusal counts toward the limit on how many storage logs.
1. Give only the role of the polling forge the extra grants below.
   Check the grants, then add `-automatic-versions` to every forge pod.

```sql
BEGIN;
GRANT SELECT (org, repo) ON margit_collaboration.pull_requests TO forge_serve;
GRANT SELECT, INSERT, UPDATE (state, retry_wait_seconds, next_send_at)
  ON margit_collaboration.automatic_version_requests TO forge_serve;
GRANT INSERT (automatic_source_seq) ON margit_collaboration.pull_request_versions TO forge_serve;
GRANT SELECT (repository_id, pull_request_id, version_id, state)
  ON margit_collaboration.merge_operations TO forge_serve;
COMMIT;
```

Run the [pull request API query](#pull-request-api) with the lines for registration and the following lines after `schema_migrations`.
Keep any lines for merge or recovery that apply to this role.
The query must return no rows.

```sql
    ('pull_requests', 'SELECT', '{org, repo}'),
    ('automatic_version_requests', 'SELECT', '{*}'),
    ('automatic_version_requests', 'INSERT', '{*}'),
    ('automatic_version_requests', 'UPDATE', '{state, retry_wait_seconds, next_send_at}'),
    ('pull_request_versions', 'INSERT', '{automatic_source_seq}'),
    ('merge_operations', 'SELECT', '{repository_id, pull_request_id, version_id, state}'),
```

To stop polling, remove `-automatic-versions` from every forge pod and wait for the old pods to stop.
Remove the storage grant and restart storage.
Remove the field entirely before rolling back to `v0.1.0-rc.2`.
Pending requests stay in the database for the next time the same client polls.
Keep the last `SELECT` grant on `merge_operations` if the role also merges or recovers merges, by omitting the last `REVOKE`.

```sql
BEGIN;
REVOKE SELECT (org, repo) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.automatic_version_requests FROM forge_serve;
REVOKE INSERT (automatic_source_seq) ON margit_collaboration.pull_request_versions FROM forge_serve;
REVOKE SELECT (repository_id, pull_request_id, version_id, state)
  ON margit_collaboration.merge_operations FROM forge_serve;
COMMIT;
```

#### Grants to merge

A forge that merges records each merge in `merge_operations` before it asks storage for it, and settles it with storage's receipt ([ADR 0092](adr/0092-browser-merge.md#reservation)).
Only a forge with [`-api-merges`](#merge-through-the-api) or [`-browser-merge`](#merge-in-the-browser) reserves merges, so no other role needs all of these grants.
A role that only [recovers merges](#recover-merges) needs fewer.
You can give them before you turn that flag on, but only to the role of a forge that will merge and that already has the [grants to register](#register-pull-requests-in-storage).
Reserving a merge reads the registration of the version and that of the first version, which those grants cover.
For an automatic version it reads only that of the first version, so it needs no grant on `automatic_version_requests`.

Run this as the owner of the tables:

```sql
BEGIN;
GRANT
  SELECT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state),
  INSERT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline),
  UPDATE (state)
  ON margit_collaboration.merge_operations TO forge_serve;
GRANT SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys TO forge_serve;
COMMIT;
```

| Step | Privileges it uses, besides those of the API and of registration |
|---|---|
| Reserve a merge | `INSERT` and `SELECT` on `merge_operations`, and `SELECT` on `merge_operation_id` |
| Answer a retry with the recorded merge | `SELECT` on both |
| Read pending merges | `SELECT` on `merge_operations` |
| Find the merge that a visitor can confirm in the browser | `SELECT` on both |
| Settle a merge | `SELECT` on `merge_operations` and `UPDATE` on its `state` |

- The role can't insert a merge that is already settled, change what a merge names or its deadline, or delete one.
  It still has no `UPDATE` on `idempotency_keys`, so a key always names the same merge.
- Whoever has the role's credentials can mark a pending merge as committed or cancelled without a receipt.
  The forge then shows a wrong state, but storage still decides alone whether the branch moves.

To check the grants, run the query of the [pull request API](#pull-request-api) with the lines for registration and these lines added after the one for `schema_migrations`.
If the forge polls, also add the lines for [automatic versions](#automatic-pull-request-versions).
It must return no rows.
It lists only privileges beyond the blocks, so it doesn't show that one is missing:

```sql
    ('merge_operations', 'SELECT',
      '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state}'),
    ('merge_operations', 'INSERT',
      '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline}'),
    ('merge_operations', 'UPDATE', '{state}'),
    ('idempotency_keys', 'SELECT', '{merge_operation_id}'),
```

To add the grants to a role that already registers:

1. [Migrate the forge database](#forge-database) to version 16, which has the table and the column.
1. If the role still has the old grant on versions, [take it back](#take-back-insert-on-whole-versions).
1. Run only the block above.
   It takes nothing back, so the grants to register stay.
   Don't run the block of the pull request API for this, because it takes back `INSERT` on `created_at`, `org` and `repo`, and `SELECT` on `merge_operation_id`.
1. Run the query with both sets of lines and, if polling is on, the [automatic version lines](#automatic-pull-request-versions).

If you run the block of the pull request API later for another reason, repeat the registration block and then this one.
Repeat the [polling grants](#automatic-pull-request-versions) too if enabled.

#### Recover merges

With `-recover-merges`, every forge pod gets the receipts of pending merges from storage in the background and settles them ([ADR 0092](adr/0092-browser-merge.md#recovery)).
After the deadline of a merge, it cancels the merge if storage has no receipt.
The flag is off by default, because its queries need grants that the role of an existing forge doesn't have.
It depends on no flag that lets people merge, so it can finish earlier merges after merging is turned off.

The forge refuses to start with `-recover-merges` if `-forge-credential-file` is missing.
Besides the grants of the [pull request API](#pull-request-api) and those to [register](#register-pull-requests-in-storage), the role needs only this block, which the [grants to merge](#grants-to-merge) already contain:

```sql
BEGIN;
GRANT SELECT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state)
  ON margit_collaboration.merge_operations TO forge_serve;
GRANT UPDATE (state) ON margit_collaboration.merge_operations TO forge_serve;
COMMIT;
```

The role can't reserve a merge with it.
To check the grants, run the query of the pull request API with the lines for registration and the two lines for `SELECT` and `UPDATE` on `merge_operations` from [Grants to merge](#grants-to-merge).
If the forge polls, also add the lines for [automatic versions](#automatic-pull-request-versions).
It must return no rows.
That query lists only privileges beyond the blocks, so also run this one, which lists every privilege that recovery needs and the role lacks.
It must return no rows either:

```sql
WITH required (tab, privilege, cols) AS (VALUES
  ('schema_migrations', 'SELECT', '{version, name, checksum}'::text[]),
  ('pull_requests', 'SELECT', '{repository_id, id, state, current_version_id}'),
  ('pull_requests', 'UPDATE', '{state}'),
  ('merge_operations', 'SELECT',
    '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state}'),
  ('merge_operations', 'UPDATE', '{state}')
)
SELECT 'schema margit_collaboration' AS missing, 'USAGE' AS privilege
WHERE NOT has_schema_privilege('forge_serve', 'margit_collaboration', 'USAGE')
UNION ALL
SELECT 'column ' || tab || '.' || col, privilege
FROM required, unnest(cols) AS col
WHERE NOT has_column_privilege('forge_serve', 'margit_collaboration.' || tab, col, privilege)
ORDER BY missing, privilege;
```

The block above restores only what is missing on `merge_operations`.
For the other rows, run these as the owner of the tables, and then both queries again:

| Missing on | Run |
|---|---|
| `schema margit_collaboration` or `schema_migrations` | The block of the [database role](#database-role) |
| `pull_requests` | The block of the [pull request API](#pull-request-api), and then the one to [register](#register-pull-requests-in-storage), because the first takes back `INSERT` on `created_at`, `org` and `repo` |
| `merge_operations` | The block above |

If you ran the pull request API block, repeat the [polling grants](#automatic-pull-request-versions) if polling is on.
The block of the pull request API also takes back `SELECT` on `merge_operation_id`.
Recovery doesn't need it, but if the forge merges, run the block of the [grants to merge](#grants-to-merge) last.

Without `UPDATE` on `state` of `merge_operations`, recovery still reads the pending merges and gets or cancels them in storage, but can't record the result, so the pull requests stay `merging`.

Turn recovery on in this order, before any forge pod can reserve a merge:

1. [Migrate the forge database](#forge-database) to version 16.
1. If the role still has the old grant on versions, [take it back](#take-back-insert-on-whole-versions).
1. Run the block above as the owner of the tables, and then both queries.
1. Upgrade every forge pod to a build that has the flag, because an older one exits on it.
1. Add `-recover-merges` to every forge pod.

- A pod starts its first round within 10 seconds, and the next one 5 to 10 seconds after each round ends.
- The forge checks neither the grants nor the database at startup.
  If a grant is missing or the database is down, the log has a `list pending merges` or `recover merge` line with a fixed text, and the pod keeps serving and tries again.
- Recovery shares the pod's 10 database connections with its requests and uses at most 9 of them.
  The source poll can use one more, so with both enabled requests can wait for a free connection.
- When a pod stops, it cancels its running attempts at once.
  The merges stay pending, and another pod or the next start continues with them.

If the log names the code `manifest_too_large`, the merge stays pending until someone [makes room in the manifest](recovery.md#finish-a-merge-at-the-manifest-cap).

Keep the flag on every pod while a merge is pending, and as long as any pod has `-api-merges` or `-browser-merge`.
[Take back the grants to merge](#take-back-the-grants-to-merge) says when to remove it.

#### Merge through the API

With `-api-merges`, people with write access can merge a pull request through the API ([Spec 14](spec/14-forge-api.md#623-merging)).
The flag is off by default, and no other flag turns it on.
Without it the route is 404.
The forge refuses to start with it if `-recover-merges` is missing.

A merge moves a protected branch, and only storage checks its rules.
The forge can't tell which rules a storage pod enforces and doesn't check any of this at startup, so don't set the flag before all of these hold:

- Every storage pod runs a build that enforces [required checks](adr/0098-required-status-checks.md) on every merge, and no older pod is left or can come back, such as from an old ReplicaSet.
  The first release that does is `v0.1.0-rc.2`.
- The forge [registers pull requests](#register-pull-requests-in-storage), and its [forge client](#forge-clients) on storage lists every repository where people will merge.
- [`-recover-merges`](#recover-merges) is on in every forge pod, and the second query there returns no rows.
  The first one lists the grants to merge.
- The role has the [grants to merge](#grants-to-merge), and the query there returns no rows.

A merge also needs review to be enabled in the repository, and no release can enable it yet.
Until then the route reserves nothing, and answers 422 for a version that isn't registered.

A client sends the ID of the version that the person reviewed, with a new idempotency key and an intent value as for [every other change](#pull-request-api).
Without either header the request is 400.

```sh
uuidgen > merge-idempotency-key
```

```sh
curl --fail-with-body -H @auth-header -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(cat merge-idempotency-key)" \
  -H "Margit-Write-Intent: $(cat write-intent)" \
  -d "{\"version_id\":\"$version_id\"}" \
  "https://forge.example.com/-/forge/v1/repos/acme/app/pulls/$pull_id/merge"
```

- A 503 means that the outcome isn't known yet.
  Keep the key and send the same request again until it is 200 or 409, which can take over 15 minutes if storage refused the merge.
- Once the forge reserves a merge, a retry asks for its outcome without sending the merge to storage again.
- A 409 with `intent value is stale` says nothing about the merge, so follow the [retry rules of Spec 14](spec/14-forge-api.md#51-the-intent-value).
- After a 409 that says the merge was cancelled, only a new key starts another merge.
  [Spec 14](spec/14-forge-api.md#623-merging) lists the other answers.

Turn it on in this order:

1. Check the list above again.
1. Upgrade every forge pod to a build that has the flag, because an older one exits on it.
1. Add `-api-merges` to every forge pod.
   Until the rollout ends, a merge that reaches a pod without the flag is 404 and changes nothing, but a retry can get that 404 too.
   Keep the request and its key, and send it again after the rollout.

To turn it off:

1. Remove `-api-merges` from every forge pod, keep `-recover-merges`, and wait until the old pods have stopped.
   Recovery finishes the merges that are still pending.
   A client that retries one gets 404 and has to read the state of the pull request instead.
1. If browser merges are still on, keep all the grants to merge.
   Otherwise [keep only the grants to recover merges](#keep-only-the-grants-to-recover-merges), or [take back all the grants to merge](#take-back-the-grants-to-merge).

#### Merge in the browser

The forge's `-browser-merge` lets a writer reserve a fast-forward merge and follow a link to storage to confirm it ([ADR 0113](adr/0113-browser-merge-handoff.md)).
It is independent of `-api-merges` and off by default.
Keep it off in production pending [independent verification of browser approval](https://github.com/KimNorgaard/margit/issues/1427).

For testing, first meet the [merge prerequisites](#merge-through-the-api), including the database grants, recovery on every forge pod and review enabled in the repository.
Finish the [approval page](#approval-page) rollout and turn on [storage's `-browser-merge`](#merge-confirmation) on every pod before enabling the forge flag.
The forge cannot check storage's configuration at startup.
Without ticket and confirmation support on storage a reservation can block the pull request until recovery cancels it.

Upgrade every forge pod before adding the flag.
The forge refuses to start with it unless `-browser-pull-requests`, `-storage-public-url` and `-recover-merges` are set.
Wait for the required approvals before choosing **Reserve merge**.
The forge hides **Approve** while the merge is pending, even if storage still requires another approval.
After reserving a merge, use the same login to follow **Confirm merge**.
Checking whether to show the link for a pending merge adds up to four storage calls for the caller, repository, write access and final read check.
Only confirmation on storage moves the branch.
An abandoned reservation blocks close, refresh and other merges until recovery cancels it after 15 minutes or later if a service is unavailable.

To stop browser merges, remove `-browser-merge` from every forge pod before removing it from storage.
Keep recovery, the forge client ID, its credential and repository access until all pending operations settle.
Keep the grants to merge while either merge flag is on.

#### Roll back a forge that merges

A forge build works only with its own schema version, which is 16 for this build.
The first builds with `-recover-merges` know only version 12.
On a database at version 16 such a build starts, but every round of recovery fails, so pending merges stay `merging`, and the pull request API is 503.
Having the flag therefore doesn't show that a build can finish a merge.

1. Run the check of the build that you want to go back to, against the production database:

   ```sh
   margit-forge database check -database-dsn-file /run/secrets/forge-db
   ```

   Go on only if it prints `collaboration schema matches this build`.
   With any other result, don't start that build.
   A build that knows only an earlier version needs a [backup from before the migration](recovery.md#restore-the-database), which loses everything written since, including the records of merges.
   Before such a restore, take back all the grants to merge as in the last step, so that no merge is pending, and follow [Restore with the pull request API](recovery.md#restore-with-the-pull-request-api).
1. If the build lacks `-automatic-versions`, [stop polling](#automatic-pull-request-versions) and take back its grants before starting that build.
1. If the build lacks `-browser-merge`, [stop browser merges](#merge-in-the-browser) first.
1. If the build lacks `-api-merges`, [turn merging off](#merge-through-the-api) first, because it exits on the flag.
1. If the build lacks `-recover-merges` too, [take back all the grants to merge](#take-back-the-grants-to-merge), which waits until no merge is pending and removes that flag.

#### Roll back storage after review or merging

Some repositories can never go back to an older storage build.
An older pod can't read their manifests or can't apply their rules, and turning merging off or waiting for pending merges doesn't change that.
Check every repository in the bucket, because one is enough to rule the rollback out:

| The repository has | Don't go back to a release before | Decision |
|---|---|---|
| Review enabled, also without a policy or required checks | N, the first that reads manifest version 3 | [ADR 0087](adr/0087-review-storage.md#rollout) |
| A ref policy, also an empty one | N, the first that enforces manifest version 4 | [ADR 0093](adr/0093-ref-policy.md#consequences) |
| A rule with required checks or a check report, now or at any time in the past | M, the first that enforces them | [ADR 0098](adr/0098-required-status-checks.md#consequences) |
| An automatic version | The first that reads manifest version 5 | [ADR 0112](adr/0112-automatic-pull-request-versions.md#consequences) |

Releases N and M are both `v0.1.0-rc.2`, which is also the first release that reads manifest version 5.
The release after it is the first that can set a policy, so every storage pod must run `v0.1.0-rc.2` or later before an admin sets one.
Release `v0.1.0-rc.2` can't enable review or register an automatic version.

If the table allows the rollback, do these before you roll storage back:

1. If the older build lacks `-browser-merge`, [stop browser merges](#merge-in-the-browser) on every forge pod and then on storage.
   Keep recovery on while any merge is pending.
1. If the older build is from before release M, stop both [browser merges](#merge-in-the-browser) and [API merges](#merge-through-the-api) and wait until [no merge is pending](#take-back-the-grants-to-merge), because a storage pod can still receive one until then.
   This also applies when the table allows the rollback.
   Keep merging off until every storage pod enforces required checks again.
1. If the older build doesn't register automatic versions, remove every `automatic_versions` list from the file of [`-forge-clients-file`](#forge-clients), because such a build refuses to start with one ([ADR 0114](adr/0114-version-five-review-hash.md#consequences)).

#### Take back the grants to merge

Do this before you turn [registration](#register-pull-requests-in-storage) off, or to stop merging and recovery and keep registration.
To stop merging while the forge keeps `-recover-merges`, [keep the grants to recover merges](#keep-only-the-grants-to-recover-merges) instead, because the last block here takes those back too.
Until the last step, keep all of these, because the forge needs them to settle a pending merge ([ADR 0092](adr/0092-browser-merge.md#rollout)):

- `-forge-credential-file` on every forge pod, with the same client ID.
- [`-recover-merges`](#recover-merges) on every forge pod.
- The [forge client](#forge-clients) on storage, with every repository that has a pending merge.
- The grants of the pull request API, and the grants to register, which a forge with that flag needs for its other requests.

1. Remove [`-api-merges`](#merge-through-the-api) and [`-browser-merge`](#merge-in-the-browser) from every forge pod, and wait until the old pods have stopped.
   With the flag but without the grants, a merge is 503.
1. Stop new merges, as the owner of the tables:

   ```sql
   REVOKE INSERT ON margit_collaboration.merge_operations FROM forge_serve;
   ```

   The role can still read and settle the merges that it has reserved.
   An attempt to reserve another one fails and changes nothing.

1. Wait until this query returns no rows:

   ```sql
   SELECT org, repo, pull_request_id, operation_id, deadline
   FROM margit_collaboration.merge_operations WHERE state = 'pending';
   ```

   A merge that has passed its deadline is still pending until storage's receipt settles it.
   Don't change its state by hand, because storage can still commit it.
   After a [restore](recovery.md#restore-with-the-pull-request-api), storage refuses to cancel, so a merge without a receipt stays pending until an operator reconciles it.
   No procedure for that exists yet, so stop here and keep everything in the list above.

1. Remove `-recover-merges` from every forge pod, and wait until the old pods have stopped.
   With the flag but without the grants, a pod logs a failed query in every round.
1. Take the other grants back.
   The block waits for transactions that use the table, and fails without a change if a merge is pending:

   ```sql
   BEGIN;
   LOCK TABLE margit_collaboration.merge_operations IN SHARE MODE;
   DO $$
   BEGIN
     IF EXISTS (SELECT FROM margit_collaboration.merge_operations WHERE state = 'pending') THEN
       RAISE EXCEPTION 'a merge is pending';
     END IF;
   END
   $$;
   REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.merge_operations FROM forge_serve;
   -- Uncomment the next two lines if automatic versions remain enabled.
   -- GRANT SELECT (repository_id, pull_request_id, version_id, state)
   --   ON margit_collaboration.merge_operations TO forge_serve;
   REVOKE SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys FROM forge_serve;
   COMMIT;
   ```

1. Run the query of the pull request API with the lines for registration, but without those for merging.
   Keep the lines for [automatic versions](#automatic-pull-request-versions) if polling stays on.
   It must return no rows.

Merged pull requests stay `merged`.
A retry of an earlier merge request can't read its result without these grants.

#### Keep only the grants to recover merges

Do this to stop merging while every forge pod keeps `-recover-merges`.
It is safe while a merge is pending, because recovery needs neither of the two grants that it takes back.
First remove [`-api-merges`](#merge-through-the-api) and [`-browser-merge`](#merge-in-the-browser) from every forge pod, and wait until the old pods have stopped.
Then run this as the owner of the tables:

```sql
BEGIN;
REVOKE INSERT ON margit_collaboration.merge_operations FROM forge_serve;
REVOKE SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys FROM forge_serve;
COMMIT;
```

Then run both queries of [Recover merges](#recover-merges).
If the second one returns rows, run the blocks that the table there names for them.
A retry of an earlier merge request can't read its result any more.

#### Reviewers

Writers can agree to be found as a reviewer in a repository, search the people who did, and assign them to a pull request ([Spec 14](spec/14-forge-api.md#611-listing-oneself-as-a-reviewer), [ADR 0084](adr/0084-reviewer-search-and-assignment.md)).
The routes come with the API and have no flag of their own.
The web UI has no page for them yet.

- Every route needs an account and write access, also in a public repository.
- Nobody is listed until they list themselves, and nobody can list someone else.
  A listing ends after 30 days unless the person renews it.
- An assignment grants no access and doesn't count as an approval.
  It stays when the listing ends, when the account is suspended and when the person loses access.
- The answers don't say why somebody can't be found or assigned, and the forge logs neither the search nor a handle.
  An ingress that logs URLs records search prefixes, and the handles of removed reviewers.

Both values below depend on the CSRF key, so a [restore](recovery.md#restore-with-the-pull-request-api) makes them stale:

| Routes | Header | Value from |
|---|---|---|
| `POST` and `DELETE {repo}/reviewers/self` | `Margit-Reviewer-Consent` | `GET {repo}/reviewers/self` |
| `POST {repo}/pulls/{id}/reviewers` and `DELETE {repo}/pulls/{id}/reviewers/{handle}` | `Margit-Write-Intent` | `GET {repo}/write-intent` or `GET {repo}/write-intent/checked` |

Before you list yourself, note that every writer of the repository can then find your handle and assign you, and that assignments stay visible to writers after the listing ends.

People list themselves and withdraw with the `margit` CLI ([ADR 0124](adr/0124-cli-forge-destination.md)):

1. Sign in at `https://<forge host>/-/login` in a browser, and check that `/-/profile` there shows a handle.
   Without a profile, the forge refuses the opt-in with 422.
1. Open `https://<storage host>/-/auth/login`, on the storage that the forge uses, and sign in as the same person.
   Storage shows an access token once, which works for 8 hours.
1. Give the CLI that token and the forge's host, and run the command:

   ```sh
   read -rs MARGIT_FORGE_TOKEN
   export MARGIT_FORGE_TOKEN MARGIT_FORGE_HOST=forge.example.com
   margit pr reviewer opt-in acme/app
   ```

`margit pr reviewer opt-out acme/app` withdraws the listing.

- Both variables are required, and the host must use HTTPS, also on a loopback address.
  The commands refuse `--host`, and never use `MARGIT_HOST`, `MARGIT_TOKEN` or a stored login.
- The CLI can't check that `MARGIT_FORGE_HOST` is your forge.
  A wrong value gives your token, with all its scopes, to that host.
- A token from `margit admin token issue` gets 403, because it belongs to a service account.
- Once the forge has answered, the command shows a new code, and you type it back exactly as shown to confirm.
  Any other answer sends nothing, no flag skips the question, and `yes` piped to the command doesn't confirm it.
- After a lost reply it repeats the same request, up to three sends in all.
  If it then reports that you may be listed or not, run it again to decide anew.
  An earlier request can still arrive after that.

Without the CLI, get the consent value first, decide, and then send it with a new idempotency key:

```sh
curl --fail-with-body -H @auth-header \
  https://forge.example.com/-/forge/v1/repos/acme/app/reviewers/self | jq -r .consent > consent
uuidgen > listing-idempotency-key
```

```sh
curl --fail-with-body -X POST -H @auth-header \
  -H "Idempotency-Key: $(cat listing-idempotency-key)" \
  -H "Margit-Reviewer-Consent: $(cat consent)" \
  https://forge.example.com/-/forge/v1/repos/acme/app/reviewers/self
```

To withdraw, send a `DELETE` to the same path with another new key.
Another writer then finds the person by the start of the handle, and assigns them by the whole one, with that writer's own token and `write-intent`:

```sh
curl --fail-with-body -H @auth-header \
  'https://forge.example.com/-/forge/v1/repos/acme/app/reviewers?q=bo'
uuidgen > assignment-idempotency-key
```

```sh
curl --fail-with-body -H @auth-header -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $(cat assignment-idempotency-key)" \
  -H "Margit-Write-Intent: $(cat write-intent)" \
  -d '{"handle":"bob"}' \
  "https://forge.example.com/-/forge/v1/repos/acme/app/pulls/$pull_id/reviewers"
```

A `GET` of that path lists who is assigned, and a `DELETE` of it with `/bob` added removes the assignment.

- A 409 with `consent value is stale` after an earlier send with the same key means that it is unknown whether that send took effect.
  Get a new value and decide again.
- Getting a consent value, listing and withdrawing make three Storage API calls, and reading or removing reviewers makes four.
  Assigning makes five, and a search makes four or more, one for each 100 listings it reads.
- A person who has lost write access can't withdraw through the API.
  On their request, [remove them by hand](#remove-a-reviewer-by-hand).

To roll out the routes, upgrade every storage pod, then migrate the database and run the SQL block above, and then upgrade the forge.
Until every forge pod has the new build, an older one answers these paths with 404.
Going back to an older forge build with the same schema version turns the routes off and keeps the listings and assignments.

#### Remove a reviewer by hand

Use this only for a person who asks to withdraw and can't do it through the API.

1. Look up the [repository ID](recovery.md#find-the-repository-id), and the person's account ID, which is in the `profiles` table next to their handle.
   The deletion needs both, because the account ID alone also matches the person's listings in other repositories.
1. Set `pull_request_ids` to `none` to remove only the listing.
   If the person also asks to be removed from pull requests, set it to the IDs of those they name, separated by single spaces.
   Set it to `all` only if they want all their assignments in that repository removed.
1. Run the block with the [`forge` service](recovery.md#forge-database), as the owner of the tables.
   It shows where it is connected and what it would delete, and waits for your answer:

   ```sh
   repository_id=
   account_id=
   pull_request_ids=none
   psql -X -v ON_ERROR_STOP=1 -d service=forge \
     -v repository_id="${repository_id:?set it to the repository ID}" \
     -v account_id="${account_id:?set it to the account ID}" \
     -v pull_request_ids="${pull_request_ids:?set it to none, all or the IDs}" <<'SQL'
   \conninfo
   BEGIN ISOLATION LEVEL REPEATABLE READ;
   SET LOCAL synchronous_commit = on;
   SELECT repository_id, account_id, expires_at
   FROM margit_collaboration.reviewer_listings
   WHERE repository_id = :'repository_id' AND account_id = :'account_id';
   SELECT pull_request_id, account_id, created_at
   FROM margit_collaboration.reviewer_assignments
   WHERE repository_id = :'repository_id' AND account_id = :'account_id'
     AND (:'pull_request_ids' = 'all' OR pull_request_id = ANY (string_to_array(:'pull_request_ids', ' ')))
   ORDER BY pull_request_id;
   \prompt 'Type remove to delete these rows on this server: ' answer
   SELECT :'answer' = 'remove' AS confirmed \gset
   \if :confirmed
   DELETE FROM margit_collaboration.reviewer_listings
   WHERE repository_id = :'repository_id' AND account_id = :'account_id';
   DELETE FROM margit_collaboration.reviewer_assignments
   WHERE repository_id = :'repository_id' AND account_id = :'account_id'
     AND (:'pull_request_ids' = 'all' OR pull_request_id = ANY (string_to_array(:'pull_request_ids', ' ')));
   COMMIT;
   \else
   ROLLBACK;
   \echo 'Nothing was deleted.'
   \endif
   SQL
   ```

   The two IDs are empty on purpose, so the command fails until you fill them in.

1. Before you answer, compare the database, host, address and port with the DSN file of `margit-forge serve`.
   After a failover, compare the address with the promoted server too, because the `forge` service or a host name can still lead to the old one.
   Check that the rows are those the person asked about.
   No rows means that there is nothing to remove or that an ID is wrong.
   If anything is wrong, press Enter, which deletes nothing.
1. Save the rows with their times, and then type `remove`.
   `psql` must print `DELETE` twice, with the numbers of listings and assignments it showed, and then `COMMIT`.
1. After `COMMIT`, run the block again with the same values, and compare the server as before.
   Another writer can have assigned the person while the first run waited for your answer, and that run doesn't delete such an assignment.

    - If there are no rows, press Enter and tell the person that what they asked for is removed.
      Don't tell them before this.
    - If there are any rows, press Enter, tell the person what is left, and ask what they want now.
      Treat the answer as a new request, and repeat all these steps for it.

If you typed `remove` and `COMMIT` is missing, the rows can be gone or still there.
The person can also have listed themselves again since, so don't answer `remove` a second time without this check:

1. Run the block again and compare the server as before.
1. Compare the rows with the saved ones, including the times.
   A new or renewed listing has another `expires_at`, and a new assignment another `created_at`.

    - If there are no rows, the person is removed.
      Press Enter.
    - If every row is among the saved ones, nothing is new.
      Type `remove`, and make the check after `COMMIT` as above.
    - If any row is new or has another time, or you don't have the saved rows, press Enter and ask the person what they want now.
      Treat the answer as a new request.

The transaction deletes only rows that it has shown.
Rows added while it waits for your answer stay, and it still prints `COMMIT`.
If a row that it has shown changes in that time, it fails with `could not serialize access` and deletes nothing.
Keep the block as it is and don't type the statements into an interactive `psql`, which can reconnect to another server by itself.
If the server, database or role defaults `synchronous_commit` to `off`, a crash soon after the commit could bring the listing back, so the block sets it to `on`.

#### Pull request pages

With the API on, every page of a repository except an error page links to `/{org}/{repo}/pulls`, which lists its pull requests.
The page of a pull request shows its branches, its recorded commits and the comments on its current version.
It also shows the diff of that version, of all its commits or of a selected one.
If the diff can't be read, the page has a notice in its place, and unless the diff is only too large the log has a `pull request page without a diff` line.
If the page can't show the diff but knows the files, it links to a list of the changed files, and each text file there links to its diff.
A link to that list keeps showing the same version after a refresh.
The page also links to `/{org}/{repo}/pulls/{id}/versions`, which lists the versions, and each one opens with its own diff and comments but without forms.
Every change to a pull request needs the API, unless the [pull request forms](#pull-request-forms) for it are on.
The pages need no flag, grant or secret besides those for the API.
With one more flag, they [link to storage's approval page](#approval-links).

| Status | Meaning |
|---|---|
| 401 | The visitor isn't signed in, or storage refused the session |
| 404 | There is no such pull request, the user can't read the repository, the URL's `cursor`, `commit`, `path` or `old_path` is invalid or repeated, the URL's `version` is invalid, the version doesn't list the `commit`, or the API is off |
| 409 | The pull request was refreshed while the page read it, or since the previous page of its comments or of the list of versions. The page links to the current version |
| 422 | The recorded commits of the version can't be compared. Use git to compare them |
| 503 | Storage or PostgreSQL failed or is busy, the schema doesn't match the build, or a storage pod lacks `GET /-/api/v1/caller` |

- An anonymous visitor gets the 401 for public repositories too, whether or not the repository exists.
- The page of a pull request makes a comparison and reads a patch, one after the other, and each takes one of storage's read slots.
  It makes one more comparison when the first 100 branches of the repository don't show whether the version is outdated, or when an open pull request is outdated and both branches exist.
  In the second case that comparison gets at most 10 seconds, and is left out when less than 30 of the page's 40 seconds remain.
  If it fails, the page asks the visitor to reload, and the log has a `pull request page without a comparison of the branches` line.
- The list of changes and the diff of a file each include a comparison, which takes one of storage's read slots.
  The list of changes includes a second one when it tries to show the diff of a single file with few changed lines.
- With the session's call included, the page of a pull request makes up to ten Storage API calls, or eleven when it needs the extra comparison.
  A merge that is cancelled while the page is read adds up to two more.
  The [forms](#pull-request-forms) and the [merge link](#merge-in-the-browser) can add further calls.
  The list of changes makes five, or nine when it tries to show a diff itself, even if the diff turns out to be too large to show.
  The diff of a file makes five.
  The list of versions makes four, and the page of a version up to nine, with a comparison and a patch of its own.
- These pages count toward the web UI's limit of 16 pages at once, apart from the 16 requests of the API.

#### Approval links

A person approves a version in the browser on a page that storage serves, after signing in to storage ([ADR 0091](adr/0091-browser-approval.md)).
The forge can link to that page from the page of a pull request ([Spec 14](spec/14-forge-api.md#622-the-approval-link)).

| Flag of `margit-forge serve` | Default | Meaning |
|---|---|---|
| `-storage-public-url` | none | Storage's `-public-url`, as `https://host[:port]`, which turns the links on. Needs `-reviewer-secret-file`, and another host than the forge's own `-public-url`, because cookies ignore ports |

With this flag set, both URLs need a host name in ASCII, with `xn--` for other characters, or an IP address in its usual form.
The forge then refuses to start with a spelling such as `3221225985` or `192.0.2.001`, which browsers both read as `192.0.2.1`.

Leave approval links off in production pending [independent verification](#approval-page).
To show the Clone button without approval links, set `-clone-url` to storage's public URL.

For testing, set the flag last, when every storage pod serves the [approval page](#approval-page) on its public origin.
A storage pod without the page answers 404 to the link.
No release can enable review yet, so no version is registered and no pull request has the link.

- The flag sets the target of approval links and, with `-browser-merge`, of the redirect to storage for confirmation.
  The forge sends its own requests to `-storage-url`, which can be an internal origin or the same one.
  The forge's sign-in and its registered callback URL stay as they are.
- The flag doesn't need `-browser-pull-requests`.
- An open pull request has the link if its current version was [registered in storage](#register-pull-requests-in-storage) and both branches now point at its commits.
  Without a registration, or on a pull request that is outdated or not open, there is no link.
- Storage refuses a version if either branch has moved since the registration, even if it has moved back.
  The pull request has the link again in that case, but only a new version can be approved.
  The refresh form refuses a version with the same commits, so add it [through the API](#pull-request-api).
- Closing a pull request removes the link and doesn't tell storage.
  Storage can still accept an approval from a person who opened the link before, or who has its URL.
- Everyone who can read the pull request sees the link, because the sign-in at storage can select another account.
  Storage decides who may approve, and can refuse a version that has a link.
- To turn the links off, [stop browser merges](#merge-in-the-browser) first and keep recovery running.
  Then remove the flag from every forge pod.
  Storage's page still works for anyone who has its URL.

#### Pull request forms

Signed-in users with an account and write access can comment on the current version of a pull request in the browser, reply to its comments and close it ([Spec 14](spec/14-forge-api.md#69-the-comment-form), [ADR 0090](adr/0090-browser-review-actions.md)).
Whoever opened the pull request can also edit its description ([ADR 0105](adr/0105-pull-request-description.md)).
Nothing opens a closed pull request again.
They can also [list themselves as reviewers](#reviewer-listing-page) and [find, assign and remove reviewers](#reviewers-page).
With `-forge-credential-file` set as well as `-browser-pull-requests`, they can [open and refresh](#forms-to-open-and-refresh) pull requests too.
They approve on the [approval page](#approval-page) of storage, which the forge can [link to](#approval-links).

| Flag of `margit-forge serve` | Default | Meaning |
|---|---|---|
| `-browser-pull-requests` | `false` | Turns on the forms to comment, reply, close and edit the description, the reviewer listing page, the reviewers page and the list of waiting pull requests on the front page, and with `-forge-credential-file` the forms to open and refresh. Needs [sign-in](#sign-in) and `-reviewer-secret-file` |

Before you turn the flag on, upgrade every storage pod to a build with `/-/sessions/write-access` and `/-/sessions/active-accounts`, and wait until no older pod runs.
With the flag on, a sign-in, the reviewer listing page, the reviewers page or a form that reaches an older pod is 503.
To go back to an older storage build, [stop browser merges](#merge-in-the-browser) first, keep recovery running and remove `-browser-pull-requests` from every forge pod.

- Users who signed in before the flag was on have to sign in again to comment, close or use either reviewer page.
- After you remove the flag, the forms and their routes are gone.
  Sessions keep the right to prove write access for up to 8 hours.
  If a cookie may be stolen, revoke its subject before you set the flag again.
- With the forms on, the page of a pull request makes two more Storage API calls.
  If storage refuses the session in either call, the whole page is a 401 that offers a new sign-in.
  If the user may not write, or a call fails in another way, the page stays readable with a note in place of the forms.
  Only a failed call leaves a `pull request page without a comment form` line in the log.
  In that line, `no_route=true` means that a storage pod lacks the route.
- Posting a comment, closing or saving a description makes five calls, the session's included, and counts toward the web UI's limit of 16 pages at once.
- The log has a `comment failed`, `close failed` or `description failed` line for each 503, and the same with `refused` for every other refusal.
  None has the text, the account or the repository.

After a 401, 403, 404, 429, 503 or a lost reply, the comment may exist.
The page then has an empty form, and sending the same text with it posts the comment at most once.
After a reply, the form also asks for the ID of the comment to reply to, which the page of the pull request shows.
If the pull request was refreshed meanwhile, that page shows other comments, and only the API still lists the earlier ones.
The page with the form names the original version and the API path that lists its comments, which needs an [access token](#pull-request-api).
If the user enters the ID of another comment, the retry is refused and the form is gone.

After the same answers to a close, the pull request may be closed, and the page has a button that sends the same close again.
A 409 means that this form closed nothing.
If the page says that a merge is pending, it keeps the button, which works if the merge is cancelled.
Otherwise the pull request was closed by another request, merged or refreshed after the page was loaded, or the form's key was already used for another request, such as one through the API.

After the same answers to an edit of the description, the text may be stored, and the page links to the pull request, which shows it.
It has no form, because an empty one would erase the text.
If the forge knows that the attempt ended before its commit was sent, for example because the visitor had signed out, storage refused write access or the time ran out, the page says that this attempt stored nothing.
If the commit failed in any other way, the page says that the text may have been stored, even if the database rolled it back.
A 409 means that the form stored nothing, usually because the description was edited in another tab.

#### Forms to open and refresh

With both `-browser-pull-requests` and `-forge-credential-file`, a writer can open a pull request from the list of a repository, and refresh an open one from its page once a branch has moved ([Spec 14](spec/14-forge-api.md#620-the-form-to-open-a-pull-request)).
If the branches have diverged, the page has the form only after the source branch has moved, and it has none while the target contains the source ([Spec 14](spec/14-forge-api.md#621-the-refresh-form)).
With only one of the flags, neither the forms nor their routes exist.

The forms register in storage with the visitor's session, and never open or refresh without that.
No release can enable review yet, so for now every such form is 422 and its page names the API route.
The same goes for refreshing a pull request that was opened without registration.

To turn the forms on, or to upgrade from a build without them with both flags set:

1. Upgrade every storage pod to a build with `/-/sessions/register-pull-request` and `/-/sessions/register-version`.
   An older pod answers 404, which the forge reports as 503, and the registration stays pending.
1. Set the timeout of the ingress for a response from the forge to at least 120 seconds.
   If the ingress gives up earlier, the visitor gets its error page and not the one with the form to retry.
1. Set `terminationGracePeriodSeconds` of the forge pods to at least 120.
   The forge finishes running requests before it exits, and a form that is cut off leaves the visitor without an answer and can leave its registration pending.
1. Roll out the forge, depending on whether the API already registers pull requests:
    - If `-forge-credential-file` isn't set yet, follow the steps to [register pull requests in storage](#register-pull-requests-in-storage), which include the grants of the database role.
      Then set `-browser-pull-requests` if it isn't set yet.
    - If it is set and the role has the grants from those steps, upgrade every forge pod to a build with the forms, and set `-browser-pull-requests` if it isn't set yet.
      Don't repeat those steps, because the forms need no other grants.
      The [block of grants of the API](#pull-request-api) takes back `INSERT` on `created_at`, `org` and `repo`, and until the block for registration runs again, opening a pull request where review is enabled is 503 after storage has registered it.

A form has these time limits:

| Step | Limit |
|---|---|
| Read the request | 10 seconds |
| Exchange the session, register and publish | 95 seconds, of which registering and publishing get at most 90 |
| Record that a send registered nothing | 10 seconds, also after the limit above has passed |
| Send the answer | 2 minutes from the start of the request, as for every page |

- Each pod runs at most 4 of these forms at once, and answers 503 to more.
  They count toward the web UI's limit of 16 pages at once.
- A form makes up to ten Storage API calls, the session's included, and one of them is a comparison, which takes one of storage's read slots.
  It makes the tenth only if the same form is sent twice at once, because the later request can first look up the registration of the other.
  With `-automatic-versions`, a refresh can make up to three more, and one of those is a comparison.
- If storage can't say whether the visitor may write, the list of pull requests has a note in place of the form, and the log has a `pull request list without a form` line.
- The log has an `open failed` or `refresh failed` line for each 503, and a `refused` line for every other refusal.
  None has the title, the description, a branch, the account or the repository.
  The [causes of a 503](#register-pull-requests-in-storage) are those of the API.

After a 401, 403, 404, 429, 503 or a lost reply, the pull request or the version may exist, or its registration may be pending.
No page shows a pending registration.
The page has a form that repeats the same request, which opens or adds at most one.

| Page | What the visitor does |
|---|---|
| The outcome is unknown | Sends the form of that page again. To open a pull request, they enter the same values as before |
| 403, the form belongs to another account, repository or pull request | Gets no form to repeat. An earlier attempt can still open a pull request that the list doesn't show, so a new form could open a second one |
| 409, the form was sent with other values | Enters the values of the first request, which can still be pending. A new form could open a second pull request |
| 409, another login of the account sent the form first | Signs in with that login in a new tab, and then sends the form again |
| 409, storage refused the registration | Starts again with a new form, because this one can't succeed anymore |
| 409, the pull request was closed or refreshed | Opens the pull request to see its current state |
| 422, storage can't register the pull request | Uses the API, whose pull request or version then can't get independent review |
| 422, neither branch has moved from the version | Has nothing to refresh, for example because a branch moved back. Only the API adds a version with the same commits |
| 422, the source branch needs a rebase | Rebases the source branch onto the target branch, pushes it and refreshes from the page of the pull request |
| 422, the target contains the source | Has nothing to refresh. The pull request stays open until someone closes it |

A retry can go to any forge pod with both flags.
A pod without them answers 405 and changes nothing, which can happen during a rollout.

To turn the forms off, [stop browser merges](#merge-in-the-browser) first and keep recovery running.
Then remove `-browser-pull-requests` and keep `-forge-credential-file`.
This also turns off the other [pull request forms](#pull-request-forms), the reviewer listing page and the reviewers page.
Don't remove `-forge-credential-file` for this, because the API then stops registering too.
Where review is enabled, it would open pull requests that can never get independent review.

A form whose registration is still pending can finish in the browser only once both flags are back.
Without `-forge-credential-file`, nothing can finish it until that flag is back.

If only `-browser-pull-requests` is gone, the API can finish it too.
Prefer to set the flag again and send the same form, because the API doesn't refuse everything that the form refuses.
If the first request failed before the forge recorded its key, the API handles the retry as a new request:

- If storage can't register the pull request or the version, the API opens or refreshes without registration.
  A pull request opened that way can never get independent review.
- If neither branch has moved, the source needs a rebase or the target contains the source, the API still adds a version, and the page of the pull request no longer shows the comments on the earlier one.

The page with the form can't tell whether the key was recorded.

The API finishes the request only with the form's own key and, for a refresh, its `version_id`, and only for the same account ID and repository ID as the form ([Spec 14](spec/14-forge-api.md#51-the-intent-value)).
After a restore, the same login and repository name can lead to other IDs.
The key is unknown under those, so the request would open a second pull request.
The user does this with an access token of the login that sent the form:

1. Copy the hidden fields `idempotency_key` and `context` from the page with the form, and for a refresh `version_id` too.
1. Get a new [intent value](#pull-request-api).
1. Get the current `account_id` from `GET /-/api/v1/caller` and the repository's `id` from `GET /-/api/v1/repos/<org>/<repo>`, both on storage.
1. Compute the checksum of the form with these IDs.
   To open a pull request, `action` is `open`, and `pull_id` and `version_id` are empty.
   For a refresh, `action` is `refresh`, `pull_id` is the ID in the path of the form and `version_id` is the form's.

   ```sh
   printf '%s\0%s\0%s\0%s\0%s\0%s' "$idempotency_key" "$account_id" "$repository_id" "$action" "$pull_id" "$version_id" |
     openssl dgst -sha384 -binary | openssl base64 -A | tr '+/' '-_'
   ```

1. If the result isn't exactly the form's `context`, or a hidden field is missing, don't send the request.
   Check the pull requests of the repository, and make a new change with a new key only if a duplicate is acceptable.
1. If the two are the same, decide again whether to make the change, because the forge handles the request as new if it never recorded the key or a restore lost it.
   Don't send it if a pull request or version without registration, or a version with the same commits, isn't acceptable.
   Then send the [API request](#pull-request-api) with the new intent value, the form's `idempotency_key` as the `Idempotency-Key` header and the values of the first request, which for a refresh is the form's `version_id`.

#### Reviewer listing page

With `-browser-pull-requests` on, a writer can open `/<org>/<repo>/reviewers` to list themselves as a [reviewer](#reviewers), renew the listing or withdraw it ([Spec 14](spec/14-forge-api.md#615-the-forms-of-the-listing-page), [ADR 0095](adr/0095-browser-reviewer-assignment.md)).
The list of pull requests links to it.

- The page needs the same [grants](#pull-request-api) and the same storage build as the reviewer routes and the other forms.
- Listing needs a [profile](#profiles).
  Without one the form is 422.
- The page and each form make four Storage API calls, the session's included, and count toward the web UI's limit of 16 pages at once.
- The page doesn't say whether the visitor is listed.
- A user who can read the repository but not write to it gets a 403.
  A person who lost write access can't withdraw, so [remove the listing by hand](#remove-a-reviewer-by-hand) on request.
- After a 401, 403, 404, 429, 503 or a lost reply, the change may have been made, and sending the same form again makes it at most once.
  A retry doesn't undo a newer decision, so a user who wants the change now sends a new form from the listing page.
- After a new sign-in or a new CSRF key, a form to list oneself from before is 403, and the user starts again from the listing page.
- The log has a `list reviewer failed` or `withdraw reviewer failed` line for each 503, and a `refused` line for every other refusal.
  None has the account or the repository.

#### Reviewers page

With `-browser-pull-requests` on, a writer can open `/<org>/<repo>/pulls/<id>/reviewers` to see who is assigned to a pull request and remove them, and to search the people who listed themselves in the repository and assign them ([Spec 14](spec/14-forge-api.md#616-the-reviewers-page), [ADR 0095](adr/0095-browser-reviewer-assignment.md)).
The page of the pull request links to it for writers.

- The page needs the same [grants](#pull-request-api) as the reviewer routes.
- It makes five Storage API calls, the session's included, and counts toward the web UI's limit of 16 pages at once.
  A search makes one more for every further 100 listings that it reads.
- Assigning makes six calls and removing makes five, and both count toward the same limit.
- A user who can read the repository but not write to it gets a 403, and one who can't read it gets a 404.
- If storage lacks `/-/sessions/active-accounts` or refuses the reviewer secret, a search or an assignment is a 503 and the log says which.
  The assigned reviewers and a removal need only `/-/sessions/write-access`.
- Only a person with an unexpired listing and an active account can be assigned, and not the one who opened the pull request.
  The answer is the same 422 for everyone else, so the page doesn't say why.
- After a 401, 403, 404, 429, 503 or a lost reply, the change may have been made.
  The page asks for the reviewer's handle again, and sending the same one makes the change at most once, unless a restored database lacks the record of the first attempt.
  Another handle is refused and the form is gone, so the user starts again from the reviewers page.
- While a merge is pending, both are a 409 that changes nothing, and the page keeps the form, which works if the merge is cancelled.
- After a new sign-in or a new CSRF key, a form from before is 403 and changes nothing.
  Its page asks for the handle again, and sending it is a new decision.
  After a restore it can repeat a change that was undone, so the page tells the user to look at who is assigned first.
- The log has an `assign reviewer failed` or `remove reviewer failed` line for each 503, and a `refused` line for every other refusal.
- The log has no search, handle, account or repository.
  An ingress that logs URLs records what users search for.

## Webhooks

`-webhooks` names a JSON file with the webhooks that receive push events ([ADR 0024](adr/0024-webhooks.md), [Spec 10](spec/10-webhooks.md)).
It requires `-public-url`, which the payload's `clone_url` is built from.

```json
{
  "webhooks": [
    {
      "name": "tekton",
      "url": "http://el-margit.tekton-pipelines.svc:8080",
      "repos": ["apps/*", "infra/cluster-config"],
      "secret_file": "/etc/margit/webhooks/tekton"
    }
  ]
}
```

- `name` is 1 to 63 characters of `a-z`, `0-9` and `-`, unique in the file.
- `url` is `http` or `https`, with no user, query or fragment.
  Plain `http` is allowed for in-cluster receivers.
- `repos` holds `<org>/<repo>` and `<org>/*` patterns.
- `secret_file` holds the HMAC secret, at least 32 bytes, for example from `openssl rand -hex 32`.
  Trailing whitespace is trimmed, and leading whitespace is kept.
- An unknown field, a duplicate name or a short secret stops the pod at startup.

Delivery is at least once, so a receiver deduplicates by `X-GitHub-Delivery`, the event ID.
Each request carries `X-Hub-Signature-256` and `X-Signature`, which Tekton's GitHub interceptor and Flux's `github` and `generic-hmac` receivers accept.
The [Flux pilot](flux-pilot.md) shows how to configure a Receiver for a private repository and test recovery through polling.
The [Tekton pilot](tekton-pilot.md) follows signed pushes through concurrent updates to a shared deployment branch.
The [GitOps recovery pilot](gitops-recovery-pilot.md) checks Git history and pending delivery after replacing every storage pod.
Any answer other than 2xx is retried with backoff from 1 second up to 5 minutes, without end.
Each webhook gets each repository's events in order.
Each webhook gets events of several repositories at once, so a receiver can get several requests at once, each for a different repository.
Each request can wait up to 10 seconds.
Every webhook has its own queue, so a slow receiver delays only its own events.
Its repositories take turns of about 5 seconds each ([ADR 0057](adr/0057-webhook-queues.md)).

The pushing pod delivers the event right away when it can.
Otherwise the pod that holds `events/lease` queues it on its next sweep, every 10 seconds ([ADR 0039](adr/0039-concurrent-sweeps.md)).

| Flag | Default | Meaning |
|---|---|---|
| `-sweep-workers` | `16` | Repositories each sweep handles at once, and requests each webhook gets at once from one pod |

A sweep that takes longer than 10 seconds delays delivery, which `margit_eventbridge_sweep_duration_seconds` shows.
More workers shorten the sweep and raise the peak rate of store requests.
Each webhook adds up to that many senders, and each holds one WAL entry in memory, which takes several MiB for a push of tens of thousands of refs (unmeasured).
Webhooks that match the same repository write its cursor one after another, so each one adds a little to the time until a push is recorded for all of them.

## Review markers

`-review-markers-file` names a JSON file that gives repositories a marker ([ADR 0087](adr/0087-review-storage.md#marker)).
Pull request reviews will use the marker to detect that a repository was restored from an older copy.
The flag is optional, and it doesn't enable review.
You need the file for every [restore of a manifest or the bucket](recovery.md#stop-storage-for-a-restore), also if review was never enabled.
No release can enable review yet, but a build of `main` can, and [enabling it](#enable-review-in-a-repository) needs the file too.
With an `initial-` marker, hourly [GC](#maintenance) already checks the repository for review index nodes that an abandoned enable left.

| Flag | Default | Meaning |
|---|---|---|
| `-review-markers-file` | none | JSON file that maps repository IDs to markers, at most 1 MiB |

```json
{
  "01JF0000000000000000000001": "initial-01JF000000000000000000000A",
  "01JF0000000000000000000002": "restored-01JF000000000000000000000B"
}
```

- The key is the [repository's ID](recovery.md#find-the-repository-id), not its name.
- The marker is `initial-` or `restored-` and a new ULID, in uppercase.
  Use `initial-` only for a repository that was never restored.
  Every restore needs a new `restored-` marker, also when the repository already has one from an earlier restore.
  This prints a new ULID to put after the prefix:

  ```sh
  echo "0$(LC_ALL=C tr -dc '0-9A-HJKMNP-TV-Z' < /dev/urandom | head -c 25)"
  ```

- Never use a marker again or go back to an earlier one.
- A new marker doesn't stop a write that a pod sent before a restore, because storage compares markers only before it sends one.
  Such a write can land after the restore, so [stop storage and get the provider's confirmation](recovery.md#stop-storage-for-a-restore) first.
  Without the confirmation, don't restore, and keep every storage pod stopped.
- Keep the file with the deployment configuration, outside the bucket and the forge database.
  A restore of either would otherwise bring an old marker back.
- The pod refuses to start, before it sends any request to the bucket, if the flag is empty, the file can't be read or is over 1 MiB, or it isn't a JSON object with at least one marker.
  It also refuses a repository ID that appears twice and a malformed ID or marker.
  The error gives the position of the entry, counted from 1, and never quotes the file, because the flag could name a file with secrets by mistake.
- The pod doesn't check that the repositories exist.

### Size of the marker file

The limit of 1 MiB (1,048,576 bytes) is fixed, and it also limits how many repositories you can restore at once.
A restore of the bucket needs a `restored-` marker for every repository in it, including those where review was never enabled.

- In compact JSON, without any whitespace, a `restored-` entry takes 67 bytes with its comma.
  The file then holds at most 15,650 of them.
- Spaces, line breaks and escaped characters count too, so an indented file like the example holds fewer.
- Plan for all repositories in the bucket, not only those with an entry today.
  With more than 15,650, the file can't hold the markers that a bucket restore needs.

### Roll out a marker file

- Upgrade every storage pod before you add the flag, because an older pod exits on it.
  Remove the flag before you go back to such a release.
- The pod reads the file only at startup, so a changed file needs a rollout.
- Give every pod the same file.
  During a rollout, old and new pods hold different markers.
- Once review can be enabled, don't remove the `initial-` marker of an enabled repository, and change it only for a restore or to [give up its review index](recovery.md#give-up-a-review-index).
  While the repository's review index is complete, a pod that holds no marker for it, or another `initial-` marker, refuses pushes and changes of its visibility or default branch.

### Enable review in a repository

`margit-store review enable` turns on review storage for one repository ([ADR 0087](adr/0087-review-storage.md)).
No release has the command yet, so don't run a build of `main` against a production bucket for it.
No command turns review off again, and storage can't go back to a release before `v0.1.0-rc.2` afterwards ([Roll back storage](#roll-back-storage-after-review-or-merging)).

Check these conditions first, because the command can't.

- The repository was never restored from an older copy, on its own or with the whole bucket.
  margit can't detect a restore, and a restored repository can count a withdrawn approval.
  A restore of only the forge database doesn't rule out a repository where review was never enabled, because it [affects only enabled ones](adr/0087-review-storage.md#restore).
- Every storage pod runs `v0.1.0-rc.2` or later.
- Every storage pod has [accounts enabled](#enable-accounts) with `-account-pin-file`.
  The command checks the directory that the pin names, but not the pods' flags.
- Every storage pod has restarted with a `-review-markers-file` that has an `initial-` marker for the repository.
  A pod without that marker refuses pushes to the repository as soon as review is enabled.
- If a forge uses this storage, every step to [turn registration on](#register-pull-requests-in-storage) is done.
  Every forge pod has `-forge-credential-file`, no pod without it is left, and the forge client on storage lists the repository's ID.
  A pod without the flag opens pull requests that can never get an independent review.
- No [recovery](recovery.md#recover-the-account-directory) of the account directory is in progress, because its fence covers this command too.
- Large imports are done.
  Afterwards, storage refuses a push that introduces more than 1,000 commits.

1. Add an `initial-` marker for the [repository's ID](recovery.md#find-the-repository-id) to the marker file, and [roll it out](#roll-out-a-marker-file) to every pod.
1. Run the command in a storage pod with the pod's own flags and files.
   `-pin-file` takes the file of `-account-pin-file`.

   ```sh
   margit-store review enable -repo=acme/app \
     -store=s3 -bucket=live \
     -review-markers-file=/etc/margit/review-markers.json \
     -pin-file=/etc/margit/account.pin \
     -signing-key-dir=/run/secrets/signing -trusted-key-ids="$TRUSTED_IDS" \
     -oidc-issuer=https://id.example.org -oidc-client-id=storage \
     -oidc-cli-client-id=cli -oidc-forge-client-id=forge \
     -archive-bucket=account-backup -archive-region=eu-north-1 \
     -archive-endpoint=https://backup.example.org \
     -archive-credentials-file=/run/secrets/archive \
     -confirm-never-restored
   ```

   Pass `-revoked-key-ids` too if the pods have it.

1. With status 0, review is enabled, and the command has printed the repository ID and the marker.
   With any other status, keep the message and follow the steps below.

An error says what this run did.
It doesn't show that review is disabled, because an earlier run whose outcome was unknown, or another operator's run, can have enabled it.
Only `review already enabled` and `review is enabled` settle that.

- `review is enabled` means that this run enabled review but couldn't print its result, and you are done.
  The message has the repository ID, the marker, and the epoch, the generation and the SHA-384 of the account directory that the run confirmed.
- `review already enabled` means that the repository has review state, and the rest of the message says whether pods with the same marker file can use it.
  The command doesn't read the index, so only [`margit admin verify`](recovery.md#check-the-bucket) finds a lost or damaged node.

    - After `and the index is complete`, the markers match and you are done.
    - After `the pod's marker isn't the manifest's`, pods with this file refuse review operations, and also pushes while the index is complete.
      If the repository was never restored and never had a `restored-` marker, put the marker from the message back in the file, [roll it out](#roll-out-a-marker-file) and run the command again.
      Otherwise never put it back, and follow [Markers in a restore](#markers-in-a-restore).
    - After `the index is incomplete`, review stays refused with any marker, and no command repairs that.
      Pushes work, as after you [give up a review index](recovery.md#give-up-a-review-index).

- `don't run review enable again` means that the account directory didn't load.
  Stop and investigate both buckets as after a [failed `account add`](#add-an-account-before-its-first-sign-in), and do the same if the command was killed or its message is lost.
  The failed run may have found an archive record that is gone since, and another run would write it again and hide the loss.
- `before you run it again` means that the directory was sound and something failed after that.
  The message names the epoch, the generation and the SHA-384 of the directory that the run confirmed.

    1. With read-only credentials, check that `auth/accounts` in the live bucket still has that SHA-384, and that the backup bucket still holds the record `accounts/<directory-id>/<epoch>/<generation>`, with the generation padded to 20 digits.
       If the directory has changed, compare it with the [evidence](recovery.md#keep-the-evidence-current) of the change.
       If the record is gone, or the directory is older or has changed without an explanation, investigate as above.
    1. Fix the cause that the message names, and run the command again.
       After `review may be enabled` the outcome is unknown, and the next run enables review or answers `review already enabled`.
       After `manifest changed by another write` this run didn't enable review and never will.
       The other write can be any change to the manifest, such as a push, a compaction, a change of the visibility or the default branch, or another enable, and the message doesn't say which.
       The next run starts from the new manifest, and answers `review already enabled` if that has review state.

- Any other message means that the command stopped before it accessed the account directory.
  Fix the cause it names and run the command again.

The repository changes with one write, so review is never half enabled.
A failed run can leave review index nodes, which [GC](#maintenance) deletes after 7 days while the pods hold the `initial-` marker.

The command first checks whether review is already enabled, which needs only the live bucket.
It then loads the account directory as `account add` and a starting pod do.
It reads every archive record of the current epoch, which can take a while.
If the record of the live generation is missing from the archive, the command adds it, even if it then refuses to enable review.
It never changes the live directory.
If you suspect that archive records were lost, compare both buckets with [your evidence](recovery.md#keep-the-evidence-current) before you run it, because the export hides the loss.

### Markers in a restore

Never do a restore with a rolling restart.
A pod with the old marker would still accept what the new marker is meant to stop.
Follow the [restore steps in ADR 0087](adr/0087-review-storage.md#restore), which stop every pod and wait for the store's provider to confirm that no earlier write can still land.

- Before you restore, give every affected repository a new `restored-` marker, even if review was never enabled there.
  Never use an `initial-` marker for this, not even a new one.
- Start the pods only after the restore, all with the new file.
- Direct pushes work again once the pods run.
  A pod that holds a `restored-` marker accepts them and leaves the review index as it is.
  If the repository has an index, the first commit then leaves a gap in it that never closes, and after that pushes work whatever marker the pod holds.
- Working pushes therefore don't show that the marker is right or that review works.
  Review stays refused while the pods hold the `restored-` marker, and after the gap it stays refused with any marker.
  Never put the old marker back, because before that first commit it could still match the restored manifest.

## Approval page

`-review-forge-url` turns on the page of storage where a person approves a pull request version in the browser ([ADR 0091](adr/0091-browser-approval.md), [Spec 9](spec/09-auth.md#88-routes-of-the-approval-page)).
The reviewer signs in to storage and confirms each approval there.
Keep the page off in production until [#1427](https://github.com/KimNorgaard/margit/issues/1427) verifies that the forge cannot approve on the reviewer's behalf.
The flag is off by default, and it doesn't enable review.
No release can enable review yet, so no deployment needs the flag.

| Flag | Default | Meaning |
|---|---|---|
| `-review-forge-url` | empty | The forge's external URL, `https://host[:port]`, the same as `-public-url` of `margit-forge`. The page links back only there |

The pod refuses to start if the flag is empty or malformed, or if one of these is missing:

- [OIDC login](#human-login), with `-public-url`.
- [Accounts](#enable-accounts), with `-account-pin-file`.
- Different hosts in `-review-forge-url` and `-public-url`.
  Another port isn't enough, because cookies ignore ports, and the forge would get the cookie that confirms an approval.
  Write a host with other characters than ASCII in its `xn--` form, and an IPv4 address as four decimal numbers without leading zeros, in both flags.
- A port from 1 to 65535 in both flags, if they have one.

To turn the page on:

1. Upgrade every storage pod, because an older pod exits on the flag.
1. Route `/-/review/` and `/-/auth/callback` on the host of `-public-url` to `-listen`.
   Pass the `Cookie`, `Origin` and `Sec-Fetch-Site` headers through unchanged, because the form is refused without them.
   The IdP already has the callback as a redirect URI.
1. Leave the query strings of `/-/review/approve`, `/-/review/merge` and `/-/auth/callback` out of the ingress's access log.
   The first holds the pull request and version IDs, also of a sign-in that the person abandons.
   The second holds a merge ticket, which anybody can decode to the repository's name and the same IDs.
   The third holds the login code.
1. Set the flag on every pod.
   During the rollout, a sign-in that reaches a pod without the flag fails and gives no credential, and the person opens the link again.
1. Set [`-storage-public-url`](#approval-links) on every forge pod, which turns on the links to the page.

The page's Git commands count toward `-max-reads`, and a request that gets no slot within 30 seconds is 429.
Each sign-in writes a `review_grant` event to the audit log.
Its token ID is what [`margit-store token revoke`](#commands-in-a-pod) takes to end one confirmation, which otherwise lasts 30 minutes.
Suspending the account ends it too.

Before turning the page off, remove `-browser-merge` from every forge pod and then from every storage pod.
Keep [merge recovery](#recover-merges) running.
Remove `-storage-public-url` from every forge pod first, and then `-review-forge-url` from every storage pod.
A confirmation from before then works only on a pod that still has the flag.
Recorded approvals stay.

## Merge confirmation

Storage's `-browser-merge` turns on merge tickets, sign-in for one merge and the page that confirms it ([ADR 0092](adr/0092-browser-merge.md)).
Leave it off in production pending [independent verification of browser approval](https://github.com/KimNorgaard/margit/issues/1427).

For an isolated test, first upgrade every storage pod and finish the [approval page](#approval-page) rollout.
Configure [forge clients](#forge-clients) and enable review in the test repository.
Storage refuses to start with `-browser-merge` without `-review-forge-url` and `-forge-clients-file`.
Storage also checks at startup that browser merges use admission and enforce ref policy.
Keep ticket URLs and redirect headers out of logs.
Enable the flag on every storage pod before [enabling browser merges on the forge](#merge-in-the-browser).
Stop browser merges on every forge pod before disabling confirmation on storage.
Keep the client and its access until recovery settles pending operations.

## Forge clients

`-forge-clients-file` names a JSON file with the forges that may send review requests, and the repositories each may act on ([ADR 0087](adr/0087-review-storage.md#forge-credential)).
The flag is optional.
Only the routes for registrations, moved versions, automatic versions, merges, merge cancellations, merge receipts and merge tickets take the credential.
`margit-forge` sends it for registrations if it has [`-forge-credential-file`](#register-pull-requests-in-storage).
The routes for a person's registrations and merges check the caller's access token or browser session and their access to the repository first, and answer 401 or 403 without the code below if either fails.
After that they answer 403 with the code `invalid_forge_client` to a request without a valid credential for the repository, which on a pod without the file is every request.
The routes that cancel a merge, read merge receipts, issue merge tickets, report moved versions and register automatic versions take only this credential.
They answer 401 to a request without a valid one or with an `Authorization` header, and 403 if the client may not act on the repository ([ADR 0101](adr/0101-forge-cancellation-actor.md), [ADR 0108](adr/0108-merge-receipt-credentials.md), [ADR 0110](adr/0110-merge-ticket-credential.md)).
A proxy that adds an `Authorization` header therefore breaks them.
If it can read the repository's manifest, the route for merge tickets then answers 501 unless [merge confirmation](#merge-confirmation) is on ([ADR 0092](adr/0092-browser-merge.md#rollout)).
The routes for moved and automatic versions also require an explicit grant for the client and repository.
Without it, even a valid client for that repository gets 403.

Leave this grant off until every storage pod has upgraded first to `v0.1.0-rc.2` and then to a build that supports the grant, and you have upgraded the forge.
Use `Recreate` for storage.
Turn on [polling](#automatic-pull-request-versions) last.
The grant alone lets anyone with the forge credential and the relevant IDs check branch movement and register a version after a source push, without a person's token.
It grants no right to approve a version ([ADR 0112](adr/0112-automatic-pull-request-versions.md#storage-routes)).

| Flag | Default | Meaning |
|---|---|---|
| `-forge-clients-file` | none | JSON file with the forge clients, at most 1 MiB |

```json
{
  "clients": [
    {
      "id": "forge",
      "secret_sha384": ["<96 lowercase hex digits>"],
      "repositories": ["01JF0000000000000000000001"]
    }
  ]
}
```

- `id` is 1 to 64 characters of `a-z`, `0-9` and `-`.
  Never change it or give it to another forge, because records in storage will name it.
- `secret_sha384` holds the digest of the client's secret, and a second one while it rotates.
- `repositories` holds [repository IDs](recovery.md#find-the-repository-id), not names.
  Patterns aren't accepted, and the pod doesn't check that the repositories exist.
- `automatic_versions` is optional.
  List each repository ID at most once and only if it also appears in this client's `repositories`.
  Omit the field or give it `[]` to grant nothing.
  The pod refuses `null`.
- The file holds no secret, but whoever can change it can add a client.

The secret is 32 random bytes in unpadded URL-safe base64.
The digest is over the bytes, not over the base64 text.
This writes the secret to a file and prints its digest.
It prints no digest if the file doesn't hold exactly 32 bytes, for example because `openssl rand` failed:

```sh
umask 077
secret_bytes() { { tr -d '\n' < forge-client-secret | tr -- '-_' '+/'; echo '='; } | openssl base64 -d -A; }
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > forge-client-secret &&
  test "$(secret_bytes | wc -c)" -eq 32 &&
  secret_bytes | openssl dgst -sha384 -r | cut -d ' ' -f 1
```

- Generate it separately from every other secret.
  The pod refuses to start if two clients share a secret, or if one equals a session secret, a reviewer secret or the secret in `-oidc-client-secret-file`.
- The pod also refuses to start if the flag is empty, or if the file can't be read, is over 1 MiB or is malformed.
  The error never quotes the file.
  For an invalid ID, digest or repository ID it gives the position of the client, counted from 1.
  For a JSON syntax error, an unknown or repeated member or a value of the wrong type, it says only that the file isn't a JSON object of the expected form.
- The pod reads the file only at startup, so a changed file needs a rollout.
- Upgrade every storage pod before you add the flag, because an older pod exits on it.

To rotate a secret without an interruption:

1. Add the digest of the new secret next to the old one, and roll out storage.
1. Write the new secret to the file of the forge's [`-forge-credential-file`](#register-pull-requests-in-storage), with the same client ID, and roll out the forge.
1. Remove the old digest, and roll out storage.

After a leak, replace the digest at once instead.
The forge's credential is then refused until it has the new secret.

## Maintenance

Every pod runs maintenance, and the holder of `maintenance/lease` does the work ([ADR 0029](adr/0029-compaction-and-gc.md), [ADR 0039](adr/0039-concurrent-sweeps.md)).

| Flag | Default | Meaning |
|---|---|---|
| `-sweep-workers` | `16` | Manifests each sweep reads at once, shared with the webhook sweep |
| `-max-compactions` | `2` | Compactions that run at once on the lease holder |

- Every minute it reads each repository's manifest, and queues a repository with 16 packs or more, or 256 WAL entries or more, for compaction.
  Compaction merges only the small packs, so a busy repository is not rewritten whole each minute.
  Up to `-max-compactions` compactions take repositories from the queue in order, so a long one delays no other.
- Once an hour it runs GC, which deletes replaced packs, orphan uploads, probe objects and expired browser sessions older than 7 days.
  It deletes nothing in a repository whose manifest an older release wrote, until the next write to it.
  In a repository with an `initial-` [review marker](#review-markers), it also deletes nodes of a [review index](adr/0094-review-node-retention.md) older than 7 days that an abandoned enable left.
  No release can enable review yet, so there are none to delete.
- History is kept forever.
  Compaction never drops an object.

Compaction downloads the repository into the cache volume of the lease holder and uploads a new pack, so it needs the volume space in [Sizing](#sizing).
Each compaction makes every pod that serves the repository download it again.

## Sizing

[performance.md](performance.md#limits-for-operators) lists the measured limits.
The ones that shape a deployment are:

- One branch takes about one update per second, and one repository about 2.6 pushes per second, regardless of the number of pods.
- On Google Cloud Storage, plan for one push per second per repository, across all branches and pods.
  GCS throttles faster writes to one object, and every push writes the repository's manifest.
  A throttled push waits and sends its write again up to three times, which takes up to 3.5 seconds.
  After that it fails with an unknown outcome, so sustained load above the rate still fails pushes.
  Spread busy bots over several repositories, or use S3.
- A pod with an empty cache downloads a repository's whole pack set before its first answer, after every start, eviction and compaction.
- With the default `-sweep-workers`, the webhook sweep takes longer than its 10-second interval above about 1,700 repositories.

The scale targets are 3 pods typically and 10 at most, and 1,000 repositories ([performance.md](performance.md#scale-targets)).
Memory per pod in a real deployment hasn't been measured yet.
