# Features

A milestone describes a result that can span several workstreams.
Workstreams can progress in parallel.
The [roadmap](../README.md#status) gives the priorities.
Each feature has an issue.
Follow the [ADR criteria](../CONTRIBUTING.md#when-an-adr-is-required) to decide whether it can move directly to Ready.

Start with repository browsing using the built-in authorizer.
The [UI design](ui.md) needs an ADR for browser authentication and API routing.
The first review workflow needs protected refs, approvals and CI checks.
It can use scoped tokens before OpenFGA adds team membership and team-based ownership rules.
The [storage audit](storage-audit.md#entry-and-exit) keeps its own exit criteria.

Everything is Go, and the web UI's stack is still open (see [ui.md](ui.md)).

| Feature | Workstream | Milestone | Notes | Issue |
|---|---|---|---|---|
| Project foundations | All | Foundations | `go.mod`, CI, fake object store, fault-injecting proxy, backend contract tests | [#7](https://github.com/KimNorgaard/margit/issues/7) |
| Versioning and compatibility policy | All | Foundations | Strict SemVer, `0.0.0-` pre-releases until stable, bucket format versions, rolling upgrade rules | [#8](https://github.com/KimNorgaard/margit/issues/8) |
| Release pipeline | All | Core storage | Signed tags, CLI archives, `margit-store` image, signatures, SBOM, build provenance | [#9](https://github.com/KimNorgaard/margit/issues/9) |
| Versioned formats | Storage | Core storage | Typed protobuf WAL entries, attestations and events, schema versions on manifest and admission contract | [#10](https://github.com/KimNorgaard/margit/issues/10) |
| Smart HTTP (clone, fetch, push) | Storage | Core storage | Runs `git upload-pack`/`receive-pack`, push logic in `pre-receive` | [#11](https://github.com/KimNorgaard/margit/issues/11) |
| Object storage backend (S3, GCS) | Storage | Core storage | WAL + manifest CAS | [#12](https://github.com/KimNorgaard/margit/issues/12) |
| Stateless pods, disposable cache | Storage | Core storage | No shared filesystem, no database, per-repository lock per pod | [#13](https://github.com/KimNorgaard/margit/issues/13) |
| Store CAS probe at startup | Storage | Core storage | Refuse to start without conditional writes | [#14](https://github.com/KimNorgaard/margit/issues/14) |
| OIDC login and access tokens | Storage | Core storage | Browser and device flow, HMAC-SHA-384 tokens, scoped service-account tokens, revocation by token ID | [#15](https://github.com/KimNorgaard/margit/issues/15) |
| Signing key set and rotation | Storage | Core storage | Algorithm and key ID on every signature, retired keys stay verify-only | [#16](https://github.com/KimNorgaard/margit/issues/16) |
| Signed WAL entries | Storage | Core storage | Hybrid ML-DSA-87 + ECDSA P-384 | [#17](https://github.com/KimNorgaard/margit/issues/17) |
| Admission and read-authz interfaces | Storage | Core storage | Called from `pre-receive` and on every read | [#18](https://github.com/KimNorgaard/margit/issues/18) |
| Built-in authorizer | Storage | Core storage | Visibility and token scopes | [#19](https://github.com/KimNorgaard/margit/issues/19) |
| Webhooks from WAL | Storage | Core storage | Signed, at-least-once, event IDs. Tekton Triggers, Flux receivers | [#20](https://github.com/KimNorgaard/margit/issues/20) |
| Compaction, retention and GC | Storage | Core storage | One maintenance lease, checkpoints, nothing deleted inside the retention window | [#21](https://github.com/KimNorgaard/margit/issues/21) |
| Default branch and HEAD | Storage | Core storage | Stored in the manifest | [#22](https://github.com/KimNorgaard/margit/issues/22) |
| Audit log | Storage | Core storage | Repository actions as WAL entries, host actions under `audit/` | [#23](https://github.com/KimNorgaard/margit/issues/23) |
| Organizations | Storage | Core storage | `<org>/<repo>`, two levels | [#24](https://github.com/KimNorgaard/margit/issues/24) |
| Repository create | Storage | Core storage | Names map to immutable IDs | [#25](https://github.com/KimNorgaard/margit/issues/25) |
| Public and private repositories | Storage | Core storage | Private by default, anonymous read for public | [#26](https://github.com/KimNorgaard/margit/issues/26) |
| Push concurrency limit | Storage | Core storage | Per pod | [#27](https://github.com/KimNorgaard/margit/issues/27) |
| Health endpoints and metrics | Storage | Core storage | Kubernetes probes, Prometheus metrics for CAS conflicts, store latency, cache size, webhook backlog | [#28](https://github.com/KimNorgaard/margit/issues/28) |
| Storage API | Storage | Core storage | Repos, refs, browse, compare, WAL read, admin, described by an OpenAPI document | [#29](https://github.com/KimNorgaard/margit/issues/29) |
| CLI: auth, org, repo, admin | CLI | Core storage | OIDC device flow, git credential helper | [#30](https://github.com/KimNorgaard/margit/issues/30) |
| Coverage report and continuous fuzzing | All | Core storage | Merged unit and e2e coverage in CI, gate on exported functions with no coverage, scheduled fuzzing | [#71](https://github.com/KimNorgaard/margit/issues/71) |
| Signing key revocation | Storage | Core storage | Revoked key IDs in configuration, entries signed before the cut-off endorsed by a current key | [#101](https://github.com/KimNorgaard/margit/issues/101) |
| Web UI | Forge | Repository access and browsing | Uses only the public APIs. See [ui.md](ui.md) | [#53](https://github.com/KimNorgaard/margit/issues/53) |
| Repository rename and transfer | Storage | Repository access and browsing | Serialized through the manifest, redirects on the old name | [#33](https://github.com/KimNorgaard/margit/issues/33) |
| Point-in-time restore | Storage | Repository access and browsing | Restore a repository to any WAL sequence inside the retention window | [#34](https://github.com/KimNorgaard/margit/issues/34) |
| Purge objects | Storage | Repository access and browsing | Admin removes named objects that no ref reaches, such as a leaked secret, from packs and the bucket, overriding retention for them | [#147](https://github.com/KimNorgaard/margit/issues/147) |
| Host baseline policy | Policy | Reviewed changes | Applies to every repo, repo policy can only tighten it | [#35](https://github.com/KimNorgaard/margit/issues/35) |
| In-repo ref policy | Policy | Reviewed changes | Protected refs, fast-forward only, approvals and checks. Signature requirements depend on the corresponding verifier (#37 or #47) | [#36](https://github.com/KimNorgaard/margit/issues/36) |
| Approval attestations | Policy | Reviewed changes | WAL entries bound to a head commit, posted through the Storage API | [#39](https://github.com/KimNorgaard/margit/issues/39) |
| Required status checks | Policy | Reviewed changes | WAL entries, posted through the Storage API | [#40](https://github.com/KimNorgaard/margit/issues/40) |
| Commit status compat API | Storage | Reviewed changes | Gitea-compatible subset, so Tekton posts checks unmodified | [#41](https://github.com/KimNorgaard/margit/issues/41) |
| WAL projector to Postgres | Forge | Reviewed changes | Reads the WAL through the Storage API, idempotent | [#49](https://github.com/KimNorgaard/margit/issues/49) |
| Forge API | Forge | Reviewed changes | Pull requests, versions, reviews, comments | [#50](https://github.com/KimNorgaard/margit/issues/50) |
| Pull requests | Forge | Reviewed changes | Diff, comment, approve, fast-forward merge | [#51](https://github.com/KimNorgaard/margit/issues/51) |
| ReBAC via OpenFGA | Policy | Relationship-based access and policy | Behind the `authz` interfaces, contextual tuples for margit-owned facts | [#31](https://github.com/KimNorgaard/margit/issues/31) |
| Organization members and teams | Policy | Relationship-based access and policy | Stored in OpenFGA, managed through the Storage API membership endpoints | [#32](https://github.com/KimNorgaard/margit/issues/32) |
| Workload identity | Storage | Relationship-based access and policy | CI workloads exchange their platform's JWT for a short-lived access token. Organization admins manage identities through the Storage API | [#593](https://github.com/KimNorgaard/margit/issues/593) |
| CODEOWNERS | Policy | Relationship-based access and policy | Read from the target ref's tip, team entries through OpenFGA | [#42](https://github.com/KimNorgaard/margit/issues/42) |
| External admission webhooks | Policy | Relationship-based access and policy | Secret scanning and org-specific checks | [#43](https://github.com/KimNorgaard/margit/issues/43) |
| SSH transport | Storage | Git compatibility | Same git commands and hooks as HTTP, shared host key, keys stored in the bucket | [#45](https://github.com/KimNorgaard/margit/issues/45) |
| Trusted-proxy authn | Storage | Git compatibility | mTLS or shared secret, for Envoy/Istio edges | [#46](https://github.com/KimNorgaard/margit/issues/46) |
| Commit signature verification (GPG, x509, gitsign) | Policy | Git compatibility | | [#47](https://github.com/KimNorgaard/margit/issues/47) |
| Git LFS | Storage | Git compatibility | Presigned transfers with checksums bound, referenced LFS objects recorded in WAL entries, no cross-repo dedup | [#48](https://github.com/KimNorgaard/margit/issues/48) |
| Commit signature verification (SSH) | Policy | Git compatibility | Per-algorithm allowlist | [#37](https://github.com/KimNorgaard/margit/issues/37) |
| Push certificates | Storage | Git compatibility | `git push --signed`, shared nonce seed, verified in `pre-receive` | [#38](https://github.com/KimNorgaard/margit/issues/38) |
| CLI: status, approve | CLI | Review tooling | | [#44](https://github.com/KimNorgaard/margit/issues/44) |
| CLI: pr | CLI | Review tooling | | [#52](https://github.com/KimNorgaard/margit/issues/52) |
| Scheduled mutation testing | All | Storage assurance | Storage, authentication and authorization packages, report surviving mutants, per-package target score for the storage audit, never a CI gate | [#72](https://github.com/KimNorgaard/margit/issues/72) |
| Protobuf breaking-change check | All | Storage assurance | `buf breaking` against `main` in CI, enforcing the evolution rules in Spec 4 | [#357](https://github.com/KimNorgaard/margit/issues/357) |
| Traceability drift check | All | Storage assurance | CI fails when a MUST line in `docs/spec/` or a storage invariant has no matching row in `docs/traceability/` | [#369](https://github.com/KimNorgaard/margit/issues/369) |
| Formal model of the commit protocol | Storage | Storage assurance | TLA+ or P model of commit, compaction, retention, GC and cache reconcile, with and without a bucket writer, checked against histories from the Go code | [#447](https://github.com/KimNorgaard/margit/issues/447) |
| Crash failpoints | Storage | Storage assurance | Failpoints between the steps of push, compaction and GC, a kill at each one, readers never see a partial state, restart recovers | [#448](https://github.com/KimNorgaard/margit/issues/448) |
| Image package check | All | Storage assurance | Pins `git` in the `margit-store` image, tests against it, and reports daily when Alpine has newer versions of `git`, the libraries it links or the root certificates | [#449](https://github.com/KimNorgaard/margit/issues/449) |
| Git check in admin verify | Storage | Storage assurance | Optional mode of `margit admin verify` that finds missing objects and forged pack indexes with git | [#652](https://github.com/KimNorgaard/margit/issues/652) |

## Later

Not scheduled.
None of these change the storage format if the versioned formats from core storage are in place.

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
