# System overview

margit is a Git server designed around one constraint: every durable Git byte lives in an object store bucket, and storage pods share nothing else.
Any `margit-store` pod can serve clones, fetches, and pushes for any repository without a shared POSIX filesystem, block replication, or a SQL database on the Git path.

This page explains how margit's components fit together and why storage and collaboration are separated.
Wire formats, bucket keys, and protocol rules are specified in [Specifications 1 to 15](../spec/01-overview.md).

## Goals and non-goals

margit focuses on a narrow set of guarantees:

- Stateless storage pods backed solely by S3, Google Cloud Storage, or a compatible object store that honors conditional writes.
- Git reads, Git writes, authentication, authorization, and branch protection keep working even when the web UI or its database is down.
- Storage enforces protected branch rules, including [SSH signer pins](identity-and-policy.md#required-ssh-signatures), required approvals and status checks, from signed records in the bucket.
- Cryptographically signed, attributable ref updates in each repository's write-ahead log (WAL).
- Browser actions have corresponding HTTP API routes and CLI commands, except for SSH login key management, which requires a fresh browser sign-in to storage.

Several things are deliberately out of scope:

- Feature parity with full software forges such as GitHub, GitLab, or Gitea (issues, wikis, built-in CI runners, and package registries belong in dedicated tools).
- Exactly-once webhook delivery; margit delivers push events at least once with deterministic event IDs so receivers can deduplicate.
- Repositories larger than a pod's local cache disk.
- Object stores without atomic conditional writes (`If-Match` and `If-None-Match: *`, or GCS generation preconditions).

## Components

A full margit deployment runs two independent server binaries, `margit-store` and `margit-forge`, alongside an OpenID Connect identity provider, an object store, and an optional PostgreSQL database for collaboration metadata.

```mermaid
flowchart TB
    client["git client, Flux, Tekton"]
    cli["margit CLI"]
    browser["Browser"]
    forge["Web UI and Forge API (margit-forge)"]
    forgedb[("Forge PostgreSQL (optional)")]
    idp["OIDC identity provider"]
    recv["Webhook receivers"]

    subgraph pod["Storage pod (margit-store)"]
        http["Smart HTTP, SSH and Storage API"]
        auth["Authn, authz, admission"]
        git["Sandboxed git subprocess"]
        cache[("Disposable local cache")]
        wal["WAL writer"]
        bridge["Event bridge"]
        maint["Compaction and GC"]
    end

    bucket[("Object store bucket")]

    client --> http
    cli --> http
    cli --> forge
    cli -->|"device flow"| idp
    browser --> forge
    browser -->|SSH login keys| http
    forge -->|"Storage API and sessions"| http
    forge -->|"OIDC"| idp
    forge --> forgedb
    http --> auth
    auth -->|"OIDC"| idp
    auth -->|"keys, revocations, accounts, sessions"| bucket
    http --> git
    git --> cache
    cache -->|"reads manifest and packs"| bucket
    git -->|"pre-receive socket"| http
    http -->|"commits push"| wal
    wal -->|"packs, signed WAL entry, manifest CAS"| bucket
    wal -->|"nudge"| bridge
    bridge -->|"reads WAL, updates cursors"| bucket
    bridge -->|"signed push events"| recv
    maint -->|"repacks, checkpoints, deletes"| bucket
```

| Component | Role | Specified in |
|---|---|---|
| `margit-store` | Serves Git Smart HTTP, optional SSH, the Storage API, OIDC login, webhook delivery, compaction, and garbage collection | [Spec 5](../spec/05-wal.md), [Spec 8](../spec/08-git-http.md), [Spec 13](../spec/13-storage-api.md), [Spec 15](../spec/15-git-ssh.md) |
| Object store bucket | Holds all repositories, manifests, signed WAL entries, packs, audit events, revocations, and leases | [Spec 2](../spec/02-object-store.md), [Spec 3](../spec/03-bucket-layout.md), [Spec 4](../spec/04-formats.md) |
| Sandboxed `git` | Runs `git upload-pack` and `git receive-pack` inside Landlock, seccomp, and resource limits against a local bare cache | [Spec 8](../spec/08-git-http.md) |
| `margit-forge` | Optional server-rendered web UI and pull request API; never accesses the bucket or holds storage keys | [Spec 14](../spec/14-forge-api.md) |
| Forge PostgreSQL | Optional database owned by `margit-forge` for user handles, pull requests, versions, comments, and reviewer assignments | [Spec 14](../spec/14-forge-api.md) |
| `margit` CLI | Command-line client for authentication, organizations, repositories, SSH signing keys, pull requests, and host administration | [CLI reference](../reference/cli.md) |

The [SSH session handler](../spec/15-git-ssh.md) in `internal/transport/gitssh` verifies the user signature and asks `authn.SSHAuthenticator` to check the login key.
Before handing off a parsed Git command it checks the same key again for a current grant and the same account.
The [stream handler](../spec/15-git-ssh.md#4-git-streams) runs one stateful Git process, forwards the advertisement and holds the push report for the caller to check.
The [SSH backend](../spec/15-git-ssh.md#5-repository-access) shares authorization, read slots, push turns, push slots and the one-shot hook with Smart HTTP.
Each command gets a private cache so a client waiting to upload cannot hold the shared cache lock.
The hook checks that the advertised manifest version is still current before starting the usual push checks.
The [optional SSH listener](../reference/server-configuration.md#git-over-ssh) and storage login page share one [registry reader](storage.md#ssh-login-registry).

## Why storage and the forge are split

Most Git servers put repository management, web pages, and code review into a single application backed by a relational database and shared disk.
When that database goes down for maintenance or loses a primary, `git clone` and `git push` often fail along with the web UI.

margit draws a strict boundary between storage and collaboration:

1. **`margit-store` is self-contained.**
   Operators can deploy `margit-store` in production without `margit-forge` or PostgreSQL.
   Git clients can use Smart HTTP or SSH, and administrators can use the Storage API.
1. **Browsing works without PostgreSQL.**
   `margit-forge` can run with no database configured, serving public repositories anonymously and private repositories to signed-in users via short-lived read tokens issued by `margit-store`.
1. **PostgreSQL owns only collaboration records.**
   When PostgreSQL is configured on `margit-forge`, it stores user handles, pull request titles and descriptions, version metadata, review comments, and reviewer assignments.
   If PostgreSQL becomes unavailable, pull request operations return HTTP `503`, while Git clones, pushes, and repository browsing stay up.
1. **Storage enforces branch rules on its own.**
   `margit-store` does not trust `margit-forge` or PostgreSQL to decide whether a protected branch may move.
   Pull request registrations, reviewer approvals, and required CI check results are committed as signed records in `margit-store`.
   Even if `margit-forge` or its database were compromised, storage refuses any merge that lacks the required independent approvals or passing checks.

### Reading repository activity

[`margit-forge project`](../how-to/deploy-forge.md#replay-repository-activity) runs once for one repository ID and name with a dedicated database role and a repository-scoped read token.
It reads up to 100 entries at a time through the [Storage API](../spec/13-storage-api.md#9-write-ahead-log).
It checks the applied cursor, if present, and the captured target after each fetch.
A short page contains the newest entries, so the reader halves the window and retries from the same start.
It reads the target separately and compares its entry ID with the captured ID.
A changed history or an inconclusive check yields no batch.
Each run checks the saved positions first and resumes an unfinished target.
If the cursor has reached the target, the reader captures one new head and saves it before fetching entries.
It stops after that target even if new pushes arrive.
After an uncertain commit, the next run reads the database again.
These checks cannot prove the whole history after a restore ([ADR 0138](../adr/0138-projector-replay.md)).

The database library can create an optional `margit_projection` schema alongside `margit_collaboration`.
It takes the same migration lock and commits the projection tables and their version together.
The collaboration ledger stays unchanged.
The control row holds the repository ID, generation, state, target and cursor.
The rebuildable ref index stores raw name bytes and object IDs by repository, WAL sequence and position within the entry.
The control state and used generations must survive index rebuilds.
The operator function checks the expected state and generation under a row lock.
Enrollment starts in `rebuilding`.
Blocking retains the index and assigns a fresh generation.
A confirmed rebuild from `blocked` clears the index and both positions and assigns another fresh generation.
Opening requires confirmation and a cursor equal to the captured target.
Confirmed removal deletes the control row and index together and retains used generation IDs.
The projector can set a target or apply a batch only if the entire control row still matches the one it read.
The database locks that row and commits ref updates and the new cursor together, even for a batch without ref changes.
A confirmed history change blocks the observed generation even if another worker advanced the cursor.
The worker logs failed block attempts and retries even after cancellation until the block commits or a new generation supersedes the evidence.
Before polling a repository, continuing a version registration or recovering a merge, the forge checks the repository's control row against the pod's enrollment list.
A missing schema is allowed only for a repository outside that list.
If the row and list disagree, a read fails or an enrolled repository lacks an open row with both positions, the job waits for another pass.
For a single repository, the Forge API and browser check the same row in the first collaboration transaction after storage confirms access.
Forms and requests that only issue intent or consent values need no collaboration records.
A failed check stops the request before the forge reads or changes collaboration records.
The API returns 503.
Requests and jobs already admitted can finish.
A later read can still return 503 after a write commits.
Retry with the same key once the repository reopens.
The front page checks availability in one batch for the waiting list before asking storage for the repositories the visitor can read.
It omits unavailable rows and marks the list incomplete if the visitor can read one of their repositories.
A database failure replaces only the waiting list with an error.

`margit-forge database bootstrap-projection` creates the optional schema without granting access to the serving role.
Every serving pod reads its expected IDs from repeated `-projected-repository` flags at startup and passes the same set to requests and jobs.
The set is independent of PostgreSQL so that a restore to before enrollment cannot silently reopen a repository.
See [preparing the projection schema](../how-to/deploy-forge.md#prepare-the-projection-schema).

## HTTP surfaces

`margit-store` serves client endpoints on one HTTP listener (`-listen`, default `:8080`) and operational endpoints on a separate unauthenticated listener (`-admin-listen`, default `:8081`):

- `/<org>/<repo>` (with or without `.git`): Git Smart HTTP (`info/refs`, `git-upload-pack`, `git-receive-pack`).
- `/-/api/v1/`: the JSON Storage API, described by an OpenAPI schema (`pkg/api/storageapi/v1/openapi.json`), using the same bearer tokens and authorization rules as Smart HTTP.
- `/api/v1/`: optional Gitea-compatible commit status endpoints (`-gitea-status`) for CI tools that speak the Gitea or Forgejo status API.
- `/-/auth/`: OIDC browser login and token exchange endpoints.
- `/-/ssh/` for [SSH login key management](../how-to/authentication.md#register-and-use-a-login-key) when SSH is enabled.
- `/-/sessions/`: internal session routes called only by `margit-forge`, authenticated with a shared session secret.
- `/-/review/`: optional browser confirmation pages where a person signs directly into `margit-store` to approve a version or confirm a merge.
  For a [browser merge](../adr/0092-browser-merge.md), the forge reserves the pull request.
  The person then follows a link that [redirects the browser to storage with a ticket](../adr/0113-browser-merge-handoff.md).
  The reservation and sign-in leave the target branch unchanged.
  Storage handles the [confirmation form](../spec/09-auth.md#812-route-of-the-merge-page) on its own origin and checks access and branch policy before advancing the target.
  The forge uses the storage receipt to settle the reservation.
- `/livez`, `/readyz`, `/metrics` (on `-admin-listen`): Kubernetes liveness and readiness probes and Prometheus metrics.

`margit-forge` runs on its own origin (`-listen`, default `:8090`), rendering HTML pages for browsers and serving the JSON Pull Request API under `/-/forge/v1/`.
If `-admin-listen` is set on `margit-forge`, it exposes Prometheus metrics on that separate port.
