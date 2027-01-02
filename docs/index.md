# Self-hosted Git on object storage

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="brand/svg/lockup/margit-lockup-horizontal-light.svg">
    <img alt="margit" src="brand/svg/lockup/margit-lockup-horizontal-navy.svg" height="120">
  </picture>
</p>

margit is a self-hosted Git server built on object storage.
Stateless `margit-store` pods serve Git over Smart HTTP and optional SSH and keep all durable Git state in an S3-compatible bucket or Google Cloud Storage.
There is no shared filesystem to run and no database on the Git read or write path.

Every repository change is recorded in a signed write-ahead log (WAL) inside the bucket and published by a conditional write on a small manifest.
If a pod crashes or a node disappears, the remaining pods keep serving traffic from the bucket without failover coordination.

An optional second process, `margit-forge`, adds a server-rendered web UI for browsing repositories and reviewing pull requests.
When configured with PostgreSQL, it stores user handles, pull requests, and review comments, while `margit-store` continues to enforce repository access and branch protection rules on its own.

!!! warning "Development status"

    margit is not ready for production workloads.
    Test only with repositories you can afford to lose.
    Before `v0.1.0`, any release, including a release candidate (`v0.1.0-rc.N`), may change bucket formats, APIs, flags or configuration.
    Check the [release notes](https://github.com/KimNorgaard/margit/releases) for required upgrade steps and whether you must recreate the bucket.
    Use `Recreate` for upgrades because rolling upgrades are unsupported.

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

### Choose a deployment

| Goal | What you need | Steps |
|---|---|---|
| Disposable local trial | [Local tools](tutorials/quickstart.md#prerequisites) including Docker Compose | Try a [private push](tutorials/quickstart.md) or [review a pull request](tutorials/full-stack.md) with development credentials |
| Storage · HTTPS Git and the Storage API | [Linux sandbox](how-to/deploy-storage.md#git-sandbox-requirements), a dedicated [bucket with conditional writes](how-to/deploy-storage.md#object-store-backend), per-pod cache and HTTPS ingress | [Prepare keys](how-to/keys-and-secrets.md), [deploy storage](how-to/deploy-storage.md), [check readiness](how-to/deploy-storage.md#health-probes-shutdown-and-resource-sizing) and [push to a private repository](how-to/deploy-storage.md#bootstrap-the-first-organization-and-repository) |
| Standard · Private browsing and Git over SSH | Storage plus a separate HTTPS hostname for the forge, OIDC, an S3 Object Lock archive for accounts and a TCP listener for SSH | [Build the forge](how-to/deploy-forge.md) from the storage release tag, [configure OIDC](how-to/authentication.md#human-oidc-login-and-scope-mapping), [initialize accounts](how-to/authentication.md#canonical-account-directory), [enable browser sign-in](how-to/deploy-forge.md#browser-oidc-sign-in) and [set up SSH login keys](how-to/authentication.md#ssh-login-registry) |
| Full · Profiles and pull requests | Standard plus PostgreSQL, a forge credential and review enabled for each participating repository | [Prepare PostgreSQL](how-to/deploy-forge.md#forge-postgresql-database), [configure handles](how-to/deploy-forge.md#user-profiles-and-handles), [enable pull requests](how-to/deploy-forge.md#pull-request-api), [register them in storage](how-to/deploy-forge.md#register-pull-requests-in-storage) and [enable browser forms](how-to/deploy-forge.md#browser-forms-approval-links-and-reviewers) |

Storage, Standard and Full describe Kubernetes setups you assemble from the guides.
The binaries have no profile switch.
For Standard and Full, register the forge OIDC client and prepare the shared session secret **before** creating the account pin.
On the first start with the pin, pass the matching `-oidc-forge-client-id` and `-session-secret-file` to every storage pod.
Wait for each pod to log `account directory confirmed` before enabling forge sign-in.
[Verify SSH access](how-to/authentication.md#register-and-use-a-login-key) separately because storage can report ready while SSH is unavailable.
For Full, [automatic versions](how-to/deploy-forge.md#automatic-pull-request-versions) require a grant for each repository and additional database permissions.

For private browsing alone, [enable browser sign-in](how-to/deploy-forge.md#browser-oidc-sign-in) without setting up accounts or PostgreSQL.
Git works without the forge or PostgreSQL.
Keep browser approvals and merges off in production until the [rollout requirements](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout) are met.

### How-to guides

Task-oriented procedures for deploying and operating margit:

- [Manage keys and secrets](how-to/keys-and-secrets.md) covers generating, rotating, and revoking signing keys and token HMAC keys.
- [Configure authentication and accounts](how-to/authentication.md) covers service-account tokens, OIDC login, Git credential helpers, canonical accounts, account suspension, SSH commit signing keys and [Git over SSH](how-to/authentication.md#enable-git-over-ssh).
- [GitOps with Flux and Tekton](tutorials/gitops.md) connects Flux receivers and Tekton triggers to signed push webhooks and exercises pod loss.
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

- [CLI (`margit`)](reference/cli.md) and [Server configuration](reference/server-configuration.md).
- [Cryptography and FIPS 140-3](reference/cryptography.md), [Threat model](reference/threat-model.md), and [NIST SP 800-53 mapping](reference/nist-800-53.md).
- [Specifications 1 to 15](spec/01-overview.md) define wire formats, bucket keys, HTTP and SSH protocols, and durability rules.
