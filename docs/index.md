# Self-hosted Git on object storage

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="brand/svg/lockup/margit-lockup-horizontal-light.svg">
    <img alt="margit" src="brand/svg/lockup/margit-lockup-horizontal-navy.svg" height="120">
  </picture>
</p>

margit is a self-hosted Git server built on object storage.
Stateless `margit-store` pods serve Git over Smart HTTP and optional SSH and keep all durable state in an S3-compatible bucket or Google Cloud Storage.
There is no shared filesystem to run and no database on the Git read or write path.

Every repository change is recorded in a signed write-ahead log (WAL) inside the bucket and published by a conditional write on a small manifest.
If a pod crashes or a node disappears, the remaining pods keep serving traffic from the bucket without failover coordination.

An optional second process, `margit-forge`, adds a server-rendered web UI for browsing repositories and reviewing pull requests.
When configured with PostgreSQL, it stores user handles, pull requests, and review comments, while `margit-store` continues to enforce repository access and branch protection rules on its own.

!!! warning "Development status"

    margit is pre-release software (`0.0.0-*`) and is not ready for production workloads.
    Core Git storage works and is ready for testing against repositories you can afford to lose.
    Storage formats and APIs may still change before `v0.1.0`, and rolling upgrades across breaking pre-releases are not supported.

## When margit fits

margit is designed for organizations that run their own infrastructure and already operate reliable object storage:

- Air-gapped Kubernetes clusters where Flux and Tekton cannot reach hosted Git providers and shared block or POSIX storage is undesirable.
- Internal developer platforms that provision repositories and scoped pipeline tokens through an HTTP API.
- Sovereign clouds and regulated environments that require repository data on operator-controlled storage and an attributable, cryptographically signed log of ref updates.
- Products that embed Git storage behind their own interface using the [Storage API](spec/13-storage-api.md).

margit is a poor fit if you run a single small VM with a local disk (where Gitea or Forgejo is simpler), if your repositories exceed a pod's local cache disk, or if your object store lacks conditional writes.
Issues, wikis, built-in CI runners, and package registries are intentionally out of scope.
See [Limitations and scale](concepts/limitations.md) for architectural bounds and measured throughput.

## Explore the documentation

### Tutorials

Hands-on walkthroughs you can run on a laptop or a disposable Kubernetes cluster:

- [Run margit locally](tutorials/quickstart.md) starts `margit-store` with Docker Compose, creates a repository, pushes a commit, replaces the container to show stateless recovery, and verifies the signed WAL.
- [Review a change end-to-end](tutorials/full-stack.md) runs storage alongside `margit-forge`, PostgreSQL, and a local OIDC provider to walk through branches, pull requests, and approvals.
- [GitOps with Flux and Tekton](tutorials/gitops.md) connects Flux receivers and Tekton triggers to signed push webhooks and exercises pod loss.

### How-to guides

Task-oriented procedures for deploying and operating margit:

- [Deploy storage on Kubernetes](how-to/deploy-storage.md) covers containers, the Linux Landlock and seccomp sandbox, object store backends, cache sizing, networking, and probes.
- [Manage keys and secrets](how-to/keys-and-secrets.md) covers generating, rotating, and revoking signing keys and token HMAC keys.
- [Configure authentication and accounts](how-to/authentication.md) covers service-account tokens, OIDC login, Git credential helpers, canonical accounts, account suspension, SSH commit signing keys and [Git over SSH](how-to/authentication.md#enable-git-over-ssh).
- [Deploy the web UI and forge](how-to/deploy-forge.md) covers `margit-forge`, browser sessions, PostgreSQL schema management and least-privilege SQL grants, profiles, and pull requests.
- [Configure webhooks, branch rules, and checks](how-to/webhooks-and-checks.md) covers webhook delivery, protected branches, required CI checks, and Gitea-compatible commit statuses.
- [Monitor metrics, logs, and traces](how-to/observability.md) covers Prometheus metrics, diagnostic PromQL queries, structured logs, and OpenTelemetry tracing.
- [Back up and restore](how-to/recovery.md) covers bucket versioning, backups, object and manifest restores, PostgreSQL recovery, and clearing full manifests.
- [Migrate off margit](how-to/migrate.md) covers moving repositories to another Git server from a running deployment or directly from a bucket backup.

### Concepts

How margit is put together and why:

- [System overview](concepts/architecture.md) explains the split between `margit-store` and `margit-forge`, failure isolation, and APIs.
- [Storage engine and commit protocol](concepts/storage.md) explains bucket layout, the WAL and manifest compare-and-swap, local caching, compaction, garbage collection, and storage invariants.
- [Identity, access, and change control](concepts/identity-and-policy.md) explains principals, canonical accounts, admission, ref policies, and signed review records.
- [Web UI and pull requests](concepts/forge.md) explains browser sessions, pull request versions, and why approvals confirm on storage's origin.
- [Limitations and scale](concepts/limitations.md) summarizes design trade-offs and benchmark results.

### Reference

Exact command syntax, configuration schemas, security mappings, and protocol specifications:

- [CLI (`margit`)](reference/cli.md) and [Server flags and config files](reference/server-configuration.md).
- [Cryptography and FIPS 140-3](reference/cryptography.md), [Threat model](reference/threat-model.md), and [NIST SP 800-53 mapping](reference/nist-800-53.md).
- [Specifications 1 to 15](spec/01-overview.md) define wire formats, bucket keys, HTTP and SSH protocols, and durability rules.
