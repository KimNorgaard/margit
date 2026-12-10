# Features

Phases follow the build order.
Phases 1 to 3 cover the core use case: Flux and Tekton on Kubernetes with enforced ref rules.
Everything is Go, and the web UI's stack is still open (see [ui.md](ui.md)).

| Feature | Part | Phase | Notes |
|---|---|---|---|
| Project foundations | All | 0 | `go.mod`, CI, fake object store, fault-injecting proxy, backend contract tests |
| Versioning and compatibility policy | All | 0 | Strict SemVer, `0.0.0-` pre-releases until stable, bucket format versions, rolling upgrade rules |
| Release pipeline | All | 1 | Signed tags, CLI archives, `margit-store` image, signatures, SBOM, build provenance |
| Versioned formats | Storage | 1 | Typed protobuf WAL entries, attestations and events, schema versions on manifest and admission contract |
| Smart HTTP (clone, fetch, push) | Storage | 1 | Runs `git upload-pack`/`receive-pack`, push logic in `pre-receive` |
| Object storage backend (S3, GCS) | Storage | 1 | WAL + manifest CAS |
| Stateless pods, disposable cache | Storage | 1 | No shared filesystem, no database, per-repository lock per pod |
| Store CAS probe at startup | Storage | 1 | Refuse to start without conditional writes |
| OIDC login and access tokens | Storage | 1 | Browser and device flow, HMAC-SHA-384 tokens, scoped service-account tokens, revocation by token ID |
| Signing key set and rotation | Storage | 1 | Algorithm and key ID on every signature, retired keys stay verify-only |
| Signed WAL entries | Storage | 1 | Hybrid ML-DSA-87 + ECDSA P-384 |
| Admission and read-authz interfaces | Storage | 1 | Called from `pre-receive` and on every read |
| Built-in authorizer | Storage | 1 | Visibility and token scopes |
| Webhooks from WAL | Storage | 1 | Signed, at-least-once, event IDs. Tekton Triggers, Flux receivers |
| Compaction, retention and GC | Storage | 1 | Per-repo leases, checkpoints, nothing deleted inside the retention window |
| Default branch and HEAD | Storage | 1 | Stored in the manifest |
| Audit log | Storage | 1 | Repository actions as WAL entries, host actions under `audit/` |
| Organizations | Storage | 1 | `<org>/<repo>`, two levels |
| Repository create | Storage | 1 | Names map to immutable IDs |
| Public and private repositories | Storage | 1 | Private by default, anonymous read for public |
| Push concurrency limit | Storage | 1 | Per pod |
| Health endpoints and metrics | Storage | 1 | Kubernetes probes, Prometheus metrics for CAS conflicts, store latency, cache size, webhook backlog |
| Storage API | Storage | 1 | Repos, refs, browse, compare, WAL read, admin |
| CLI: auth, org, repo, admin | CLI | 1 | OIDC device flow, git credential helper |
| ReBAC via OpenFGA | Policy | 2 | Behind the `authz` interfaces, contextual tuples for margit-owned facts |
| Organization members and teams | Policy | 2 | Stored in OpenFGA, managed through the Storage API membership endpoints |
| Repository rename and transfer | Storage | 2 | Serialized through the manifest, redirects on the old name |
| Point-in-time restore | Storage | 2 | Restore a repository to any WAL sequence inside the retention window |
| Host baseline policy | Policy | 3 | Applies to every repo, repo policy can only tighten it |
| In-repo ref policy | Policy | 3 | Protected refs, fast-forward only, required signatures, approvals and checks |
| Commit signature verification (SSH) | Policy | 3 | Per-algorithm allowlist |
| Push certificates | Storage | 3 | `git push --signed`, shared nonce seed, verified in `pre-receive` |
| Approval attestations | Policy | 3 | WAL entries bound to a head commit, posted through the Storage API |
| Required status checks | Policy | 3 | WAL entries, posted through the Storage API |
| Commit status compat API | Storage | 3 | Gitea-compatible subset, so Tekton posts checks unmodified |
| CODEOWNERS | Policy | 3 | Read from the target ref's tip, team entries through OpenFGA |
| External admission webhooks | Policy | 3 | Secret scanning and org-specific checks |
| CLI: status, approve | CLI | 3 | |
| SSH transport | Storage | 4 | Same git commands and hooks as HTTP, shared host key, keys stored in the bucket |
| Trusted-proxy authn | Storage | 4 | mTLS or shared secret, for Envoy/Istio edges |
| Commit signature verification (GPG, x509, gitsign) | Policy | 4 | |
| Git LFS | Storage | 4 | Presigned transfers with checksums bound, referenced LFS objects recorded in WAL entries, no cross-repo dedup |
| WAL projector to Postgres | Forge | 5 | Reads the WAL through the Storage API, idempotent |
| Forge API | Forge | 5 | Pull requests, versions, reviews, comments |
| Pull requests | Forge | 5 | Diff, comment, approve, fast-forward merge |
| CLI: pr | CLI | 5 | |
| Web UI | Forge | 6 | Uses only the public APIs. See [ui.md](ui.md) |

## Later

Not scheduled.
None of these change the storage format if the versioned formats from phase 1 are in place.

| Feature | Notes |
|---|---|
| Server-created merge commits | Needs a margit merge key in the trust root and a rule for matching merged and approved trees |
| Reviewer-signed approvals | Approvals signed with the reviewer's own key |
| Forks | Copy-based forks are cheap. Forks that share packs need GC that counts references |
| Delete, restore and archive | Soft delete with a retention window. Archive is a read-only manifest flag |
| Quotas and limits | Push size, repository size, per-principal rate limits, enforced at admission |
| Mirroring | Pull mirrors for migrating off other hosts, push mirrors for DR copies |
| Declarative configuration | Orgs, repositories, teams and policy as Kubernetes CRDs or a Terraform provider |
| SCIM provisioning | Sync users and groups from the IdP into OpenFGA |
| Merge queue | For busy repositories, built on the CAS ref update |
| Notifications | Email and Slack, built from the event stream |
| Tracing | OpenTelemetry traces |
| Code search | Index fed from WAL events |

## Out of scope

| Feature | Use instead |
|---|---|
| Issues and wikis | Jira, Linear, GitHub Issues |
| Built-in CI | Tekton or any CI, through webhooks and the status API |
| Package and release registry | An OCI registry such as Harbor or Zot |
| Server-side hook scripts | External admission webhooks and event webhooks |
