# Deploy storage on Kubernetes

A `margit-store` deployment consists of one object store bucket and two or more identical, stateless `margit-store serve` pods behind an HTTPS ingress.
Pods share no volumes and open no connections to each other; every pod can serve any repository from the bucket, while bucket leases (`events/lease` and `maintenance/lease`) select one pod at a time to run webhook sweeps and background compaction.

Before deploying, review [Limitations and scale](../concepts/limitations.md) to confirm your repository sizes and write rates fit margit's architecture.
For a complete flag table, see [Server flags and config files](../reference/server-configuration.md).

## Container image and verification

Tagged releases publish `ghcr.io/kimnorgaard/margit-store:<tag>` for `linux/amd64` and `linux/arm64` on [GitHub Releases](https://github.com/KimNorgaard/margit/releases).

- The image is based on Alpine Linux and ships only `margit-store`, `git`, and `tini`.
- It runs as non-root UID and GID `65532`.
- Keep the default entrypoint (`/sbin/tini -- /usr/local/bin/margit-store`) so `tini` runs as PID 1 and reaps orphaned `git` child processes when request process groups are terminated; container `args` begin with the subcommand (`serve`).

Verify the build provenance attestation before deploying, pinning both `--signer-workflow` and `--source-ref` so attestations from other workflows cannot pass, then reference the image by digest in your Kubernetes manifest:

```sh
tag=<tag>
gh attestation verify "oci://ghcr.io/kimnorgaard/margit-store:$tag" -R KimNorgaard/margit \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
  --source-ref "refs/tags/$tag"
```

### Install storage from a private mirror

This example covers the storage image in the 0.1.x series.
Start in an empty directory.
Check that the [release](https://github.com/KimNorgaard/margit/releases) is published, verify its signed tag with a trusted maintainer key and set `tag` to that tag and `commit` to its full commit ID.
Set `digest` to the storage image's **index** digest including `sha256:`.
On the connected host, authenticate to GHCR and verify that exact digest before copying it.

```sh
set -e
image=ghcr.io/kimnorgaard/margit-store
gh attestation verify "oci://$image@$digest" -R KimNorgaard/margit \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
  --source-ref "refs/tags/$tag" --source-digest "$commit"
gh attestation download "oci://$image@$digest" -R KimNorgaard/margit
gh release download "$tag" -R KimNorgaard/margit \
  -p "margit-store_${tag#v}_linux_amd64_sources.tar.gz" \
  -p "margit-store_${tag#v}_linux_arm64_sources.tar.gz" \
  -p "margit_${tag#v}_provenance.sigstore.json"
skopeo copy --all --preserve-digests "docker://$image@$digest" "oci:storage:$tag"
```

Transfer the complete `storage` directory, the downloaded `$digest.jsonl` bundle, the signed tag and commit, and the [release sources and provenance](../dependencies.md#verifying-a-release) to the disconnected site.
Bring the verified digest separately through a trusted channel.
Keep both architectures and their SBOMs.
The OCI copy does not carry the GitHub verification result.

On the importing host, verify the signed tag again and set `tag`, `commit` and `digest` as above.
Set `roots` to a trusted Sigstore root file obtained independently.
Trust the mirror's CA and authenticate with a registry writer account.
Check the local index **before** importing and read the digest back from the mirror.

```sh
set -e
skopeo inspect --raw "oci:storage:$tag" > index.json
test "sha256:$(openssl dgst -sha256 -r index.json | cut -d' ' -f1)" = "$digest"
gh attestation verify index.json -R KimNorgaard/margit \
  --bundle "$digest.jsonl" --custom-trusted-root "$roots" \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
  --source-ref "refs/tags/$tag" --source-digest "$commit" --format json
```

Check that the signed subject names `ghcr.io/kimnorgaard/margit-store` and matches the expected index digest.
Verify the release file provenance against the same commit.

```sh
set -e
for arch in amd64 arm64; do
  archive="margit-store_${tag#v}_linux_${arch}_sources.tar.gz"
  gh attestation verify "$archive" -R KimNorgaard/margit \
    --bundle "margit_${tag#v}_provenance.sigstore.json" --custom-trusted-root "$roots" \
    --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
    --source-ref "refs/tags/$tag" --source-digest "$commit" --format json > "$arch.json"
done
```

In each JSON result, find the archive by its exact name in `verificationResult.statement.subject` and compare the signed SHA-256 digest with the local file.
Stop if either name or digest differs.
Copy the image and fetch all its contents back into a fresh directory.

```sh
set -e
mirror=registry.example.org/git/margit-store
skopeo copy --all --preserve-digests "oci:storage:$tag" "docker://$mirror:$tag"
skopeo copy --all --preserve-digests "docker://$mirror:$tag" "oci:readback:$tag"
skopeo inspect --raw "oci:readback:$tag" > mirrored.json
test "sha256:$(openssl dgst -sha256 -r mirrored.json | cut -d' ' -f1)" = "$digest"
```

Stop if any referenced manifest or blob is missing, its digest or size differs, or either Linux architecture (`amd64`, `arm64`) or its SBOM is absent.
Configure the container runtime on **each node** to trust the mirror's CA.
Provision a pull-only registry Secret named `mirror` in the deployment namespace.
A pull Secret supplies credentials and cannot establish TLS trust.
Use the verified digest in the storage pod spec.
Keep the registry writer credentials off the cluster.

```yaml
spec:
  imagePullSecrets:
    - name: mirror
  containers:
    - name: margit-store
      image: registry.example.org/git/margit-store@sha256:<verified-index-hash>
```

Before deploying, run a disposable pod with the same image and pull Secret, `imagePullPolicy: Always`, `restartPolicy: Never` and `args: ["version"]`.
Check for a successful pull and the expected release version on each node architecture.
A cached image alone cannot confirm that a replacement node can pull every layer.

### Upgrade storage for SSH signer pins

Deploy [release N](webhooks-and-checks.md#required-ssh-signatures) on every storage pod before N+1 or later can add signer pins.
Use `Recreate` with identical [signature settings](../reference/server-configuration.md#required-ssh-signatures) across pods.
After the first use of pins, never roll back below N, even if you have removed every pin.
Earlier readers refuse policies with pins, including in WAL history.

### Enable signed pushes

1. Deploy `v0.1.0-rc.5` on every storage pod first, using `Recreate`.
   It can read push certificate records but cannot write them.
1. With [accounts enabled](authentication.md#canonical-account-directory), [initialize the signing key registry](authentication.md#ssh-commit-signing-keys) if new and have users register their signing keys.
   Warn users with `push.gpgSign=if-asked` that Git will start signing and an unsupported or unregistered key can break their pushes.
1. Mount the [shared seed](keys-and-secrets.md#push-certificate-seed) and deploy a release that supports signed pushes.
   Use `Recreate` and identical [settings](../reference/server-configuration.md#push-certificates) on every pod, including for changes.
   The following `margit-store serve` arguments allow Ed25519 and RSA with SHA-512.

    ```text
    -push-cert-seed-file=/run/secrets/push-cert/seed
    -push-cert-signatures=ssh-ed25519,rsa-sha2-512
    ```

Test [a signed push](authentication.md#sign-a-push) before announcing support.
To disable it or roll back to `v0.1.0-rc.5`, remove both flags and use `Recreate`.
After the first signed push, keep `v0.1.0-rc.5` as the rollback floor because earlier readers cannot check the certificate field in WAL history.

## Pod security context and Git sandbox

`margit-store` writes only inside `-cache-dir`, so run the container with a read-only root filesystem, all capabilities dropped, and the container runtime's default seccomp profile:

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

### Git sandbox requirements

Every `git` subprocess starts through `margit-store git-sandbox`, which applies `RLIMIT_CPU` (`-git-max-cpu`, default `1h`), `RLIMIT_DATA` (`-git-max-memory`, default `4294967296`), a seccomp filter, and a Landlock filesystem ruleset before `exec`ing `git`.
Read operations get read-only access to their single cached repository directory and no access to hooks; only `receive-pack`, compaction, and `margit admin verify --git` get write access to their working directories, and no `git` process can open network sockets or escape its process group.

Node and pod requirements for the sandbox:

- **Linux 5.19 or newer** with Landlock enabled in the kernel LSM list (Landlock ABI 2+) and a runtime seccomp profile that permits `landlock_create_ruleset`, `landlock_add_rule`, and `landlock_restrict_self` (permitted by default in recent containerd and Docker releases).
- At startup, `margit-store` runs `git --version` inside the sandbox and exits immediately if any layer fails; no flag disables the sandbox.
- Mount key and secret volumes **outside** `/usr`, `/bin`, `/lib`, and `/lib64`, because sandboxed `git` processes must read system binaries and libraries under those paths.
- Configure pod memory limits and kubelet `podPidsLimit` (`RLIMIT_NPROC` cannot be set inside the sandbox because it counts all threads of UID `65532`).
- Avoid running sidecars that expose pathname Unix sockets writable by UID `65532` in the same pod.

## Object store backend

`margit-store` supports S3-compatible object stores (`-store=s3`) and Google Cloud Storage (`-store=gcs`):

```sh
margit-store serve \
  -store=s3 \
  -bucket=margit-prod \
  -s3-endpoint=https://s3.example.internal \
  -s3-path-style \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_KEY_IDS" \
  -token-key-dir=/run/secrets/tokens \
  -token-issue-key-id="${TOKEN_KEY_ID:?Set the token key ID first}"
```

### Conditional writes and tested stores

Every manifest update relies on atomic conditional writes (`If-None-Match: *` and `If-Match` on S3, or generation preconditions on GCS).
At startup, each pod runs 28 conditional-write checks, including concurrent four-writer races, against temporary `probe/<id>` objects and exits if any check fails.

| Store | Status and operator notes |
|---|---|
| AWS S3 | Reference implementation for S3 conditional writes (verify IAM permissions below) |
| Google Cloud Storage | Supported; throttles single-object overwrites above ~1 write/s, limiting each repository to ~1 push/s across all branches |
| SeaweedFS, RustFS | Tested in CI backend contract suites when storage code changes |
| VersityGW | Tested on every pull request; keep POSIX storage off `btrfs`, where `LIST` can miss an object during replacement |
| Ceph RGW | Tested without versioning; **never enable versioning or Object Lock on Ceph RGW**, which loses concurrent pushes ([#543](https://github.com/KimNorgaard/margit/issues/543)) |

### Credentials and bucket policy

- **S3:** uses the standard AWS SDK v2 credential chain (EKS Pod Identity, IRSA web identity, or `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` plus `AWS_REGION`).
  Grant `s3:GetObject`, `s3:PutObject`, `s3:DeleteObject`, and `s3:ListBucket` on the bucket.
- **GCS:** uses Application Default Credentials (such as GKE Workload Identity Federation) with `roles/storage.objectUser` (`devstorage.read_write`).

Dedicate the bucket exclusively to margit.
Do **not** configure lifecycle rules that expire current objects.
On stores other than Ceph RGW, enable bucket versioning for disaster recovery and configure a lifecycle rule that expires *noncurrent* versions after 7+ days so garbage-collected packs do not accumulate indefinitely; see [Back up and restore](recovery.md#versioning-and-object-lock).

## Local cache volume and sizing

Mount a per-pod `emptyDir` (with `sizeLimit`) or a StatefulSet `ReadWriteOnce` PVC at `-cache-dir` (default `/var/lib/margit/repos`).
The release image runs as UID and GID `65532` and cannot create `/var/lib/margit` on its own.
If startup reports `cache: mkdir /var/lib/margit: permission denied`, check the volume mount and [pod security context](#pod-security-context-and-git-sandbox).

- **Never share a cache volume (`ReadWriteMany`) across pods:** pods wipe `-cache-dir` on startup and coordinate `git` access with in-memory per-pod locks.
- **Keep `exec` mount permissions:** Git executes margit's `pre-receive` hook from the cache volume; on a `noexec` filesystem (such as Docker `--tmpfs` without `:exec`), `margit-store` refuses to start because Git would silently skip `pre-receive`.

Always set `-cache-max-bytes` in production so LRU eviction frees inactive repositories before the kubelet evicts the pod.
Because spooled push bodies, active compactions, and `margit admin verify --git` runs also use disk space outside `-cache-max-bytes`, size the volume as:

```text
sizeLimit >= -cache-max-bytes + (-max-pushes * 4 GiB) + ((-max-compactions * 2 + 1) * largest_repo_size)
```

For example, with a 20 GiB cache budget (`-cache-max-bytes=21474836480`), default `-max-pushes=4`, default `-max-compactions=2`, and a 1 GiB largest repository, set `sizeLimit: 41Gi`:

```yaml
containers:
  - name: margit
    args:
      - serve
      - -cache-max-bytes=21474836480
      # ... store and key flags
    volumeMounts:
      - name: cache
        mountPath: /var/lib/margit/repos
volumes:
  - name: cache
    emptyDir:
      sizeLimit: 41Gi
```

With [Git over SSH](authentication.md#enable-git-over-ssh), add `(-max-reads + -max-pushes) * largest_repo_size` to this estimate.
Each command downloads a private copy outside the eviction budget, even on a warm pod.
With the default 16 read and four push slots, the example above needs another 20 GiB.
Allow for the extra bucket reads and transfer costs.

## Networking, ingress, and consistent hashing

`margit-store` serves plain HTTP on two ports; terminate TLS at your ingress or gateway:

- **`:8080` (`-listen`):** expose through the ingress for Git Smart HTTP, the Storage API (`/-/api/v1/`), OIDC callbacks (`/-/auth/`), and the optional review (`/-/review/`) and SSH login (`/-/ssh/`) pages.
  Configure the ingress to accept request bodies up to `2 GiB` (`git push` sends one `POST`) and response timeouts long enough for your largest clone.
  If `margit-forge` reaches `margit-store` over an internal cluster Service, block `/-/sessions` at the public ingress.
- **`:8081` (`-admin-listen`):** unauthenticated `/livez`, `/readyz`, and `/metrics`; keep off the public ingress and restrict to kubelet probes and Prometheus via `NetworkPolicy`.

For SSH, add a TCP Service and allow that port in the network policy below.
Forward raw TCP to `-ssh-listen` so clients see the storage host key.
Allow for five minutes of silence during client push preparation.
On the HTTPS ingress preserve `Cookie`, `Origin` and `Sec-Fetch-Site` and keep cookies, form bodies and callback queries out of logs.

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: margit-store
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: margit-store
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

If you restrict pod egress as well, allow DNS (`53`), your object store endpoint (`443`), cloud metadata/STS endpoints if using workload identity, your OIDC issuer and JWKS hosts (`443`), configured webhook receivers, and your mutual-TLS trace collector if tracing is enabled.

### Optional repository-affinity routing

Any pod serves any request accurately, so round-robin load balancing is always safe.
In larger clusters, consistent-hashing requests by `<org>/<repo>` (the first two path segments, stripping `.git`) raises local cache hit rates and sends both requests of a `git fetch` (`GET .../info/refs` and `POST .../git-upload-pack`) to the same pod.
For Envoy (`RING_HASH` or `MAGLEV`), rewrite `:path` in `hash_policy`:

```yaml
hash_policy:
  - header:
      header_name: ":path"
      regex_rewrite:
        pattern:
          regex: '^/([^/]+)/([^/?]+?)(?:\.git)?(?:[/?].*)?$'
        substitution: '\1/\2'
```

## Health probes, shutdown, and resource sizing

- `/livez` always returns `200` once the admin listener opens (even while startup probes the object store), so no separate `startupProbe` is required.
- `/readyz` returns `200` after startup verifies keys, wipes the local cache, passes the conditional-write store probe, publishes signing keys, and discovers the OIDC provider.
  Test SSH separately because a failed SSH registry check leaves HTTP readiness unchanged.
  Neither probe queries the object store afterwards, preventing a transient S3 blip from dropping every pod out of the Service at once.
- On `SIGTERM`, the pod releases any held bucket lease, stops accepting new connections, and drains active Git streams.
  SSH stops taking new commands even on open connections and drains active commands alongside HTTP.
  Add a `preStop` sleep so load balancers stop sending traffic before the listener closes, and set `terminationGracePeriodSeconds` long enough for active clones and pushes:

```yaml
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

Start with `0.5` CPU and `512Mi` memory requests and a `2Gi` memory limit per pod (setting `GOMEMLIMIT` below the container limit so sandboxed `git` processes have headroom), scaling up for repositories larger than 50 MiB or higher `-max-pushes` / `-max-reads` concurrency.

## Bootstrap the first organization and repository

Set `-token-issue-key-id` on every storage pod to the [token key ID](keys-and-secrets.md#generate-and-rotate-token-hmac-keys) before starting this procedure.
Without it, the Storage API returns HTTP 501 when you request the organization token.

A fresh bucket has no organizations, and the HTTP Storage API never issues `host:admin` tokens.
Open a fresh shell on a trusted workstation with shell tracing off.
Set `TOKEN_KEY_ID` to the same key ID as the storage pods.
The pod prints the bootstrap token ID on standard error.
The shell captures the token itself.
All four tokens expire after 15 minutes.

```sh
set -e
MARGIT_TOKEN=$(kubectl exec deploy/margit-store -- margit-store token issue \
  -store=s3 -bucket=margit-prod -s3-endpoint=https://s3.example.internal -s3-path-style \
  -signing-key-dir=/run/secrets/signing \
  -token-key-dir=/run/secrets/tokens \
  -key-id="${TOKEN_KEY_ID:?Set the token key ID first}" \
  -name=bootstrap-admin \
  -scope=host:admin \
  -ttl=15m)
export MARGIT_TOKEN
```

Create the organization and a private repository.
Use the host token to issue [service-account tokens](authentication.md#service-account-tokens) and the organization token to create the repository.

```sh
export MARGIT_HOST=https://git.example.com
margit org create acme
ORG_TOKEN=$(margit admin token issue --name acme-admin --scope 'acme/*:admin' --ttl 15m)
MARGIT_TOKEN="$ORG_TOKEN" margit repo create acme/cluster-config
WRITE_TOKEN=$(margit admin token issue --name trial-writer --scope acme/cluster-config:write --ttl 15m)
READ_TOKEN=$(margit admin token issue --name trial-reader --scope acme/cluster-config:read --ttl 15m)
unset MARGIT_TOKEN ORG_TOKEN
```

### Verify a private push

In the same shell, change to an empty directory.
Check that an anonymous request for Git refs returns HTTP 401.
The temporary Git helper supplies the token only to the configured host and saves nothing.

```sh
url="$MARGIT_HOST/acme/cluster-config.git"
status_code=$(curl -q -sS -o /dev/null -w '%{http_code}' "$url/info/refs?service=git-upload-pack")
test "$status_code" = 401

trial_git() {
  git -c credential.helper= \
    -c "credential.$MARGIT_HOST.helper="'!f() { if test "$1" = get; then printf "username=margit\npassword=%s\n" "$TRIAL_TOKEN"; fi; }; f' \
    "$@"
}
TRIAL_TOKEN="$WRITE_TOKEN" trial_git clone "$url" first
git -C first -c user.name=Trial -c user.email=trial@example.invalid \
  commit --allow-empty -m 'Verify private push'
TRIAL_TOKEN="$WRITE_TOKEN" trial_git -C first push origin HEAD:refs/heads/main
unset WRITE_TOKEN
TRIAL_TOKEN="$READ_TOKEN" trial_git clone "$url" second
pushed=$(git -C first rev-parse HEAD)
cloned=$(git -C second rev-parse HEAD)
test "$pushed" = "$cloned"
```

On a disposable installation, restart the deployment with the same bucket and Secrets.
After all replacement pods are ready, repeat the read-only clone in a new directory and compare its commit with `$pushed`.
Run `unset READ_TOKEN` when finished.
