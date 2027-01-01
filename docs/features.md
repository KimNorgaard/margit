# Features

A milestone describes a result that can span several workstreams.
Workstreams can progress in parallel.
The [milestones](../README.md#status) describe the outcomes and the [release roadmap](#release-roadmap) groups issues by target version.
Each feature has an issue.
Follow the [ADR criteria](../CONTRIBUTING.md#when-an-adr-is-required) to decide whether it can move directly to Ready.

## Release roadmap

These are proposed targets.
An issue can span releases when older pods need to read a format before newer pods write it.
The [project board](https://github.com/users/KimNorgaard/projects/2) tracks feature progress.
Filter by **Target release** to see the features planned for a version across milestones.
For work that spans releases, the board shows the main delivery target.
Items under [Later](#later) and release checks such as [#1513](https://github.com/KimNorgaard/margit/issues/1513) stay off the board.
The [release notes](../CHANGELOG.md) record what shipped.

### v0.1.0 — Storage and API compatibility

The goal is to let operators upgrade without recreating repositories.
The stability decision covers bucket formats and the Storage API.
The first review workflow needs protected refs, approvals and CI checks.
It works with scoped tokens before OpenFGA adds team membership.
The [review workflow](review-workflow.md) and [storage audit](storage-audit.md#entry-and-exit) track their own acceptance criteria.

| Candidate | Scope |
|---|---|
| rc.4 | Enable approval requirements [#39](https://github.com/KimNorgaard/margit/issues/39) and required CI checks [#40](https://github.com/KimNorgaard/margit/issues/40) for protected branches. The [pull request workflow](https://github.com/KimNorgaard/margit/issues/51) is available for testing. |
| rc.5 | Add readers for [push certificates](adr/0139-ssh-push-certificates.md) under [#38](https://github.com/KimNorgaard/margit/issues/38). Deploy the readers everywhere before enabling writers. |
| Later candidate | Advertise and record verified signed pushes under [#38](https://github.com/KimNorgaard/margit/issues/38) when enabled. Run this candidate before deciding whether to tag it as v0.1.0. |

[ADR 0070](adr/0070-release-candidates-for-v0.1.0.md#from-rc-to-v010) requires a separate stability ADR recording how long the final candidate ran.
No critical or high finding may remain open.
If a bucket format, Storage API or configuration change lands after the candidate, cut another candidate.
The stable tag must point to the exact final candidate commit.
Before choosing the final candidate, check the existing repository, organization and ref policy APIs against their published contracts ([#1534](https://github.com/KimNorgaard/margit/issues/1534)).
Record retry and concurrency limits, including partial success when editing two repository settings.
This review can proceed before the v0.2.0 configuration ADR.
Audit server defaults and record when temporary rollout flags can be retired ([#1540](https://github.com/KimNorgaard/margit/issues/1540)).
Compare help, argument parsing and exit codes across all three binaries ([#1541](https://github.com/KimNorgaard/margit/issues/1541)).
Record compatibility blockers before selecting the final candidate.
Resolve the [stable tag check](https://github.com/KimNorgaard/margit/issues/1513) before cutting the final candidate.
The release workflow runs from the tagged revision, which must already support the stable release process.
Apply the [compatibility rules](adr/0003-versioning.md#from-v010) from v0.1.0, including checks against the previous release.

Production browser approval and merge remain gated by [#1510](https://github.com/KimNorgaard/margit/issues/1510) and the other [rollout requirements](review-workflow.md#production-rollout), regardless of the storage version.

### v0.2.0 — Private GitOps pilot and web settings

Run a private repository in an air-gapped Kubernetes cluster with Tekton publishing changes and Flux consuming them.
Use OpenFGA for repository access ([#31](https://github.com/KimNorgaard/margit/issues/31)) and organization and team membership ([#32](https://github.com/KimNorgaard/margit/issues/32)).
Give operators Storage API operations to grant and revoke predefined repository roles for people and teams under [#32](https://github.com/KimNorgaard/margit/issues/32).
Show people their organizations and teams and let authorized administrators see which direct or team grants explain repository access ([#1525](https://github.com/KimNorgaard/margit/issues/1525)).
This first view is read-only.
Start with scoped pipeline tokens.
If the [workload identity proposal](adr/0064-workload-identity.md) is accepted, add readers for its new records ([#593](https://github.com/KimNorgaard/margit/issues/593)).
Use pilot measurements to decide whether to prioritize further push or queue work.

The [Deployment and operations milestone](https://github.com/KimNorgaard/margit/milestone/11) covers getting the services running.
Publish a verified forge image alongside storage ([#1542](https://github.com/KimNorgaard/margit/issues/1542)).
Decide how server configuration files, flags and existing environment variables interact before implementing file support ([#1543](https://github.com/KimNorgaard/margit/issues/1543)).
Use the same rules for offline validation and for showing effective settings without secrets ([#1544](https://github.com/KimNorgaard/margit/issues/1544)).

Provide a first-party Helm chart for connected and air-gapped clusters ([#1545](https://github.com/KimNorgaard/margit/issues/1545)).
Test three example deployments ([#1546](https://github.com/KimNorgaard/margit/issues/1546)) and guide a new operator through the first private push ([#1547](https://github.com/KimNorgaard/margit/issues/1547)).

| Planned profile | What the example enables |
|---|---|
| Storage | Git over HTTPS and the Storage API without the forge or PostgreSQL |
| Standard | Storage plus OIDC, accounts, repository browsing and Git over SSH with a provisioned host key and login registry |
| Full | Standard plus PostgreSQL, pull requests, comments and reviewer assignment |

These profiles describe chart examples.
They leave standalone binary defaults and repository policy unchanged.
Keep browser approval and merge off in production until the [rollout requirements](review-workflow.md#production-rollout) are met.

Use the [Configuration management milestone](https://github.com/KimNorgaard/margit/milestone/10) to agree how clients read settings, detect conflicting edits and recover from lost replies ([#1533](https://github.com/KimNorgaard/margit/issues/1533)).
Start with ref policy in the Go client and CLI ([#1535](https://github.com/KimNorgaard/margit/issues/1535)), repository settings ([#1536](https://github.com/KimNorgaard/margit/issues/1536)) and a separate Crossplane provider ([#1537](https://github.com/KimNorgaard/margit/issues/1537)).
Demonstrate that the provider can adopt an existing policy without writing and can detect a competing edit from the UI or CLI.
Apply the conventions to organization, team and grant operations ([#1538](https://github.com/KimNorgaard/margit/issues/1538)) alongside [#31](https://github.com/KimNorgaard/margit/issues/31) and [#32](https://github.com/KimNorgaard/margit/issues/32).

Make approvals, merge confirmation and SSH key management feel consistent with the rest of the web UI ([#1515](https://github.com/KimNorgaard/margit/issues/1515)).
Build on the [approval window](https://github.com/KimNorgaard/margit/issues/1349) with consistent styling, navigation and a clear way back to the pull request.
Link to SSH key management from account settings and use branch protection as the first repository setting.
Storage still serves SSH key management and sensitive confirmations on its own origin.
Changes to origins, privileges, confirmation, status disclosure or administration need an accepted ADR first.
The [configuration plan](configuration-plan.md) proposes which service owns each setting.

### v0.3.0 — Repository administration, policy and signing

Let repository administrators grant and revoke access for people and teams ([#1527](https://github.com/KimNorgaard/margit/issues/1527)).
Show which permissions remain after a grant changes.
The tokens the forge receives from [browser sessions](adr/0075-browser-sessions.md) remain read-only under [ADR 0090](adr/0090-browser-review-actions.md).
Before adding forms to manage grants or repositories, obtain an accepted ADR on how to authorize those changes.
Use the existing management APIs for private repository creation, default branch changes and visibility in the browser ([#1528](https://github.com/KimNorgaard/margit/issues/1528)).
Support repository rename and transfer ([#33](https://github.com/KimNorgaard/margit/issues/33)) and reversible read-only archive ([#1524](https://github.com/KimNorgaard/margit/issues/1524)).
Soft deletion and restore need a separate decision on retention and name reuse.

Issue short-lived pipeline credentials under [#593](https://github.com/KimNorgaard/margit/issues/593) only after all pods can read the records.
Apply a host baseline ([#35](https://github.com/KimNorgaard/margit/issues/35)) that repository policies can only tighten.
Extend branch protection ([#36](https://github.com/KimNorgaard/margit/issues/36)) and SSH signature verification ([#37](https://github.com/KimNorgaard/margit/issues/37)) to let operators require trusted signers.
Use team membership for code ownership ([#42](https://github.com/KimNorgaard/margit/issues/42)).

Add deployment diagnostics that distinguish live service checks from offline validation ([#1548](https://github.com/KimNorgaard/margit/issues/1548)).
Use the installation trials to simplify defaults and command help, and retire only rollout controls that meet their compatibility and safety requirements ([#1549](https://github.com/KimNorgaard/margit/issues/1549)).

Extend the [configuration plan](configuration-plan.md) to cover the source of each effective policy restriction and the behavior of delegated edits.
Evaluate additional Crossplane resources against the pilot results.

For features that introduce stored fields or entry types, [readers must ship before writers](spec/04-formats.md#62-release-compatibility-policy).
A target version can therefore deliver only the reader.

### No target release yet

Support for `ssh-mldsa87-p384` in push certificates remains deferred under [ADR 0139](adr/0139-ssh-push-certificates.md).

| Area | Issues |
|---|---|
| Storage operations | Soft deletion and restore [#1531](https://github.com/KimNorgaard/margit/issues/1531), point-in-time restore [#34](https://github.com/KimNorgaard/margit/issues/34) and object purge [#147](https://github.com/KimNorgaard/margit/issues/147) |
| Performance | AWS S3 measurements [#631](https://github.com/KimNorgaard/margit/issues/631), push latency [#1254](https://github.com/KimNorgaard/margit/issues/1254), branch queues [#1395](https://github.com/KimNorgaard/margit/issues/1395) and scheduling across pods [#1396](https://github.com/KimNorgaard/margit/issues/1396) |
| Integrations | External admission [#43](https://github.com/KimNorgaard/margit/issues/43), trusted proxies [#46](https://github.com/KimNorgaard/margit/issues/46), additional signature formats [#47](https://github.com/KimNorgaard/margit/issues/47), Git LFS [#48](https://github.com/KimNorgaard/margit/issues/48) and additional post-quantum SSH support [#1507](https://github.com/KimNorgaard/margit/issues/1507) |
| Browser | Blame [#1240](https://github.com/KimNorgaard/margit/issues/1240), withdrawing approvals [#1327](https://github.com/KimNorgaard/margit/issues/1327) and reading back approval status in the forge [#1349](https://github.com/KimNorgaard/margit/issues/1349) |
| Identity | Provider restrictions [#722](https://github.com/KimNorgaard/margit/issues/722), multiple issuers [#723](https://github.com/KimNorgaard/margit/issues/723), identity links [#724](https://github.com/KimNorgaard/margit/issues/724), migration [#725](https://github.com/KimNorgaard/margit/issues/725), group mapping [#726](https://github.com/KimNorgaard/margit/issues/726), username changes [#727](https://github.com/KimNorgaard/margit/issues/727), self-service linking [#728](https://github.com/KimNorgaard/margit/issues/728), SCIM [#729](https://github.com/KimNorgaard/margit/issues/729) and SAML [#731](https://github.com/KimNorgaard/margit/issues/731) |
| Profiles | Display names [#1529](https://github.com/KimNorgaard/margit/issues/1529), preferences [#730](https://github.com/KimNorgaard/margit/issues/730) and commit author matching [#733](https://github.com/KimNorgaard/margit/issues/733) |
| Account lifecycle | Account closure, personal data export and erasure [#1526](https://github.com/KimNorgaard/margit/issues/1526) are required future work. No release has been selected |
| Repository information | Short descriptions [#1530](https://github.com/KimNorgaard/margit/issues/1530) |

## Features by milestone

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
| Web UI | Forge | Repository access and browsing | Repository pages use only the public APIs, except for storage's session routes, signer handles, the reviewer listing page and the [pull requests waiting on the front page](adr/0120-pull-requests-waiting.md). The forge can show signed-in visitors [verified signers' handles](adr/0104-ssh-commit-signatures.md#web-ui) from local profiles. Pull request pages run the Forge API's code in the same process and offer only its operations and collaboration data. The UI offers forms to open, comment, refresh and close ([ADR 0090](adr/0090-browser-review-actions.md)), to edit the description as the opener ([ADR 0105](adr/0105-pull-request-description.md)) and to list and assign reviewers ([ADR 0095](adr/0095-browser-reviewer-assignment.md)). It links to storage's approval page ([ADR 0091](adr/0091-browser-approval.md)). See [ui.md](ui.md) | [#53](https://github.com/KimNorgaard/margit/issues/53) |
| Web navigation and settings | Forge | Repository access and browsing | Consistent navigation, styling and return paths for review and SSH key management. Start with account settings and branch protection ([#1536](https://github.com/KimNorgaard/margit/issues/1536)). | [#1515](https://github.com/KimNorgaard/margit/issues/1515) |
| Last commits in the file browser | Forge | Repository access and browsing | Message and age of the last commit that changed each file and directory, found by git on each request without an index | [#732](https://github.com/KimNorgaard/margit/issues/732) |
| Go to file | Forge | Repository access and browsing | Search field that finds a file by any part of its path, over a bounded list of the file paths at a revision, from the Storage API | [#1215](https://github.com/KimNorgaard/margit/issues/1215) |
| Last commit on the Branches page | Forge | Repository access and browsing | Subject and age of the commit at the tip of each branch, in name order, from the Storage API | [#1216](https://github.com/KimNorgaard/margit/issues/1216) |
| Compare branches and tags | Forge | Repository access and browsing | Commits and diff between two branches, tags or commits, from the compare route of the Storage API | [#1247](https://github.com/KimNorgaard/margit/issues/1247) |
| Repository list on the front page | Forge | Repository access and browsing | Repositories that the visitor may read, grouped by organization, with a filter | [#1226](https://github.com/KimNorgaard/margit/issues/1226) |
| Rendered Markdown and code highlighting | Forge | Repository access and browsing | GitHub Flavored Markdown for files and pull request comments, and colored source, rendered on the server with a tag allowlist ([ADR 0103](adr/0103-rendered-repository-text.md)). Mermaid needs its own decision | [#1003](https://github.com/KimNorgaard/margit/issues/1003) |
| Repository rename and transfer | Storage | Repository access and browsing | Serialized through the manifest, redirects on the old name | [#33](https://github.com/KimNorgaard/margit/issues/33) |
| Archive and unarchive repositories | Storage | Repository access and browsing | Preserve history and existing read permissions while stopping writes | [#1524](https://github.com/KimNorgaard/margit/issues/1524) |
| Repository administration in the browser | Forge | Repository access and browsing | Create private repositories and edit the default branch and visibility | [#1528](https://github.com/KimNorgaard/margit/issues/1528) |
| Point-in-time restore | Storage | Repository access and browsing | Restore a repository to any WAL sequence inside the retention window | [#34](https://github.com/KimNorgaard/margit/issues/34) |
| Purge objects | Storage | Repository access and browsing | Admin removes named objects that no ref reaches, such as a leaked secret, from packs and the bucket, overriding retention for them | [#147](https://github.com/KimNorgaard/margit/issues/147) |
| Canonical accounts and external identity bindings | Identity | Reviewed changes | Stable account IDs across clients, external identities and existing audit history | [#715](https://github.com/KimNorgaard/margit/issues/715) |
| Automatic and restricted account provisioning | Identity | Reviewed changes | First sign-in or administrator pre-provisioning, with safe concurrent creation | [#716](https://github.com/KimNorgaard/margit/issues/716) |
| Suspend accounts and revoke access across sign-in methods | Identity | Reviewed changes | Account-wide suspension and revocation across tokens, sessions and pods | [#717](https://github.com/KimNorgaard/margit/issues/717) |
| Expose authenticated caller identity through the Storage API | Storage | Reviewed changes | Resolve the authenticated caller for the CLI and forge through the public API | [#718](https://github.com/KimNorgaard/margit/issues/718) |
| Define and implement PostgreSQL persistence for forge collaboration | Forge | Reviewed changes | Migrate, back up and restore collaboration data independently of derived indexes | [#719](https://github.com/KimNorgaard/margit/issues/719) |
| Forge profiles and automatic username assignment | Forge | Reviewed changes | One profile per account, operator-configured handles and collision handling | [#720](https://github.com/KimNorgaard/margit/issues/720) |
| Find users and select reviewers | Forge | Reviewed changes | Search within the caller's visibility and assign reviewers by account ID, through the API and in the browser ([ADR 0095](adr/0095-browser-reviewer-assignment.md)) | [#721](https://github.com/KimNorgaard/margit/issues/721) |
| Host baseline policy | Policy | Reviewed changes | Applies to every repo, repo policy can only tighten it | [#35](https://github.com/KimNorgaard/margit/issues/35) |
| In-repo ref policy | Policy | Reviewed changes | Protected refs, fast-forward only, approvals and checks. [ADR 0093](adr/0093-ref-policy.md) covers exact branches, fast-forward only and required approvals. Signature requirements depend on the corresponding verifier (#37 or #47) | [#36](https://github.com/KimNorgaard/margit/issues/36) |
| Approval attestations | Policy | Reviewed changes | WAL entries bound to a head commit, posted through the Storage API, or confirmed on a page that storage serves ([ADR 0091](adr/0091-browser-approval.md)) | [#39](https://github.com/KimNorgaard/margit/issues/39) |
| Required status checks | Policy | Reviewed changes | WAL entries, posted through the Storage API | [#40](https://github.com/KimNorgaard/margit/issues/40) |
| Commit status compat API | Storage | Reviewed changes | Gitea commit statuses for display. Forgejo SDK v3.0.0 version probe, `CreateStatus` and `ListStatuses` | [#41](https://github.com/KimNorgaard/margit/issues/41) |
| WAL projector to Postgres | Forge | Reviewed changes | Rebuild derived indexes from the Storage API without changing collaboration records | [#49](https://github.com/KimNorgaard/margit/issues/49) |
| Forge API | Forge | Reviewed changes | Pull requests, versions, reviews, comments | [#50](https://github.com/KimNorgaard/margit/issues/50) |
| Pull requests | Forge | Reviewed changes | Diff, comment, approve, fast-forward merge. A merge in the browser is confirmed on a page that storage serves ([ADR 0092](adr/0092-browser-merge.md)) | [#51](https://github.com/KimNorgaard/margit/issues/51) |
| Pull requests waiting for you | Forge | Reviewed changes | Section on the front page with the open pull requests that a signed-in person is assigned to review and whose current version they haven't commented on | [#1239](https://github.com/KimNorgaard/margit/issues/1239) |
| Push and fetch metrics | Storage | Production pilot | First. Prometheus metrics for Git latency, queues, cache lock wait and hold times, reconcile, git processes, WAL publication, manifest CAS and store traffic | [#1328](https://github.com/KimNorgaard/margit/issues/1328) |
| Approval, merge and PostgreSQL metrics | All | Production pilot | In parallel with #1328. Storage and forge results, connection pool and transaction time. The forge serves its metrics on a listener of their own, which is off by default ([ADR 0129](adr/0129-forge-metrics-listener.md)) | [#1329](https://github.com/KimNorgaard/margit/issues/1329) |
| Tracing | All | Production pilot | After #1328. Optional OpenTelemetry traces, sent to a collector in the operator's cluster ([ADR 0130](adr/0130-optional-request-tracing.md)) | [#1330](https://github.com/KimNorgaard/margit/issues/1330) |
| Full local development stack | All | Production pilot | Opt-in Compose profile that runs storage with its object store, the forge over HTTPS, PostgreSQL and a local OIDC provider. For development only | [#1343](https://github.com/KimNorgaard/margit/issues/1343) |
| Server defaults and rollout inventory | All | Deployment and operations | Document prerequisites, defaults and retirement criteria | [#1540](https://github.com/KimNorgaard/margit/issues/1540) |
| Command compatibility review | CLI | Deployment and operations | Compare syntax, help and exit codes across the three binaries | [#1541](https://github.com/KimNorgaard/margit/issues/1541) |
| Forge container image | Forge | Deployment and operations | Publish and verify the image for connected and offline installations | [#1542](https://github.com/KimNorgaard/margit/issues/1542) |
| Server configuration files | All | Deployment and operations | Decide format and precedence, then support files alongside existing flags | [#1543](https://github.com/KimNorgaard/margit/issues/1543) |
| Offline configuration validation | All | Deployment and operations | Check inputs and show effective settings without exposing secrets | [#1544](https://github.com/KimNorgaard/margit/issues/1544) |
| First-party Helm chart | All | Deployment and operations | Install and upgrade with existing credentials, external services and private registries | [#1545](https://github.com/KimNorgaard/margit/issues/1545) |
| Tested deployment profiles | All | Deployment and operations | Exercise Storage, Standard and Full installations | [#1546](https://github.com/KimNorgaard/margit/issues/1546) |
| Operator onboarding | All | Deployment and operations | Verify the path from prerequisites to a first private push | [#1547](https://github.com/KimNorgaard/margit/issues/1547) |
| Deployment diagnostics | All | Deployment and operations | Explain failed, disabled and untested capabilities and the effects of active checks | [#1548](https://github.com/KimNorgaard/margit/issues/1548) |
| Startup and command simplification | All | Deployment and operations | Align command conventions and retire eligible flags without breaking supported inputs | [#1549](https://github.com/KimNorgaard/margit/issues/1549) |
| Management API compatibility baseline | Storage | Configuration management | Record client guarantees and gaps before declaring the Storage API stable | [#1534](https://github.com/KimNorgaard/margit/issues/1534) |
| Configuration contract | All | Configuration management | Decide how clients identify, compare and update individual resources | [#1533](https://github.com/KimNorgaard/margit/issues/1533) |
| Ref policy client and CLI | CLI | Configuration management | Inspect and replace the full policy using typed operations and revision checks | [#1535](https://github.com/KimNorgaard/margit/issues/1535) |
| Branch protection in settings | Forge | Configuration management | Preview the full change and preserve an edit after a conflict | [#1536](https://github.com/KimNorgaard/margit/issues/1536) |
| Crossplane provider for ref policy | All | Configuration management | Exercise adoption and reconciliation from a separate repository without the forge | [#1537](https://github.com/KimNorgaard/margit/issues/1537) |
| Organization, team and grant reconciliation | Policy | Configuration management | Test independent updates and document how relationship changes differ from replacing a policy | [#1538](https://github.com/KimNorgaard/margit/issues/1538) |
| ReBAC via OpenFGA | Policy | Relationship-based access and policy | Behind the `authz` interfaces, contextual tuples for margit-owned facts | [#31](https://github.com/KimNorgaard/margit/issues/31) |
| Organization members and teams | Policy | Relationship-based access and policy | Manage OpenFGA memberships and grant or revoke predefined repository roles through the Storage API | [#32](https://github.com/KimNorgaard/margit/issues/32) |
| Memberships and effective access | Forge | Relationship-based access and policy | Show organizations, teams and the sources of repository permissions | [#1525](https://github.com/KimNorgaard/margit/issues/1525) |
| Delegated repository access | Policy | Relationship-based access and policy | Delegate grant management to repository administrators and expose it in the CLI and settings | [#1527](https://github.com/KimNorgaard/margit/issues/1527) |
| Workload identity | Storage | Relationship-based access and policy | CI workloads exchange their platform's JWT for a short-lived access token. Organization admins manage identities through the Storage API | [#593](https://github.com/KimNorgaard/margit/issues/593) |
| CODEOWNERS | Policy | Relationship-based access and policy | Read from the target ref's tip, team entries through OpenFGA | [#42](https://github.com/KimNorgaard/margit/issues/42) |
| External admission webhooks | Policy | Relationship-based access and policy | Secret scanning and org-specific checks | [#43](https://github.com/KimNorgaard/margit/issues/43) |
| SSH transport | Storage | Git compatibility | Same git commands and hooks as HTTP, shared host key, keys stored in the bucket | [#45](https://github.com/KimNorgaard/margit/issues/45) |
| Trusted-proxy authn | Storage | Git compatibility | mTLS or shared secret, for Envoy/Istio edges | [#46](https://github.com/KimNorgaard/margit/issues/46) |
| Commit signature verification (GPG, x509, gitsign) | Policy | Git compatibility | | [#47](https://github.com/KimNorgaard/margit/issues/47) |
| Git LFS | Storage | Git compatibility | Presigned transfers with checksums bound, referenced LFS objects recorded in WAL entries, no cross-repo dedup | [#48](https://github.com/KimNorgaard/margit/issues/48) |
| Commit signature verification (SSH) | Policy | Git compatibility | Fixed list of algorithms, keys registered to accounts, and results in the Storage API and web UI. An operator's own allowlist comes with rules for protected branches ([ADR 0104](adr/0104-ssh-commit-signatures.md)) | [#37](https://github.com/KimNorgaard/margit/issues/37) |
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

## Accounts and collaboration

Resolve a human author through [storage accounts](adr/0077-storage-accounts.md) before recording a pull request or approval.
A second login for the same account must not count as an independent reviewer.
Start with one OIDC issuer and a common subject namespace across clients.
Never infer a binding from an email address or username.

[Forge persistence](adr/0078-forge-persistence.md) puts profiles, pull requests, versions and comments in PostgreSQL.
The [projector](https://github.com/KimNorgaard/margit/issues/49) rebuilds only derived indexes and cursors from the storage WAL.
Storage owns accounts, Git state, enforceable approvals and check results.
Git access and the [lightweight browser](adr/0074-web-ui-architecture.md) must keep working without PostgreSQL.

## Later

Not scheduled.
Items with tracking issues stay outside the delivery milestones until scheduled.

| Feature | Notes |
|---|---|
| Server-created merge, squash and rebase commits | Needs a margit merge key in the trust root and a rule for matching the merged result to the approved commits. Merge and squash first, rebase last |
| Reviewer-signed approvals | Approvals signed with the reviewer's own key |
| [Withdraw a pull request approval in the browser](https://github.com/KimNorgaard/margit/issues/1327) | The Storage API already supports withdrawal |
| Forks | Copy-based forks are cheap. Forks that share packs need GC that counts references |
| [Repository deletion and restore](https://github.com/KimNorgaard/margit/issues/1531) | Decide retention and name reuse separately from archive |
| [Repository description](https://github.com/KimNorgaard/margit/issues/1530) | Consider a short description for repository lists |
| [Account closure, export and erasure](https://github.com/KimNorgaard/margit/issues/1526) | Support personal data requests, document retention and verify the outcome after restore |
| [Optional display name](https://github.com/KimNorgaard/margit/issues/1529) | Help people identify reviewers while keeping stable handles visible |
| Quotas and limits | Push size, repository size, per-principal rate limits, enforced at admission |
| Mirroring | Pull mirrors for migrating off other hosts, push mirrors for DR copies |
| Additional configuration providers and resources | Consider organizations, repositories and teams for Crossplane, or a Terraform provider, based on demand |
| [Restrict access by authentication provider](https://github.com/KimNorgaard/margit/issues/722) | Limit grants by sign-in method and keep linked credentials from combining privileges |
| [Support multiple OIDC issuers](https://github.com/KimNorgaard/margit/issues/723) | Separate trust settings for each issuer and support existing single-issuer deployments |
| [Administer external identity links](https://github.com/KimNorgaard/margit/issues/724) | Audit binding changes and prevent conflicting ownership |
| [Migrate accounts between identity providers](https://github.com/KimNorgaard/margit/issues/725) | Move users between providers without losing attribution or access history |
| [Map external groups to organization and team membership](https://github.com/KimNorgaard/margit/issues/726) | Map issuer-qualified groups to teams and roles in #31 and #32 |
| [Rename usernames and reserve previous handles](https://github.com/KimNorgaard/margit/issues/727) | Keep mentions and historical references stable and prevent handle reuse |
| [Self-service account linking](https://github.com/KimNorgaard/margit/issues/728) | Require fresh proof of control of both identities and explicit operator opt-in |
| [SCIM provisioning and deprovisioning](https://github.com/KimNorgaard/margit/issues/729) | Provision and deactivate directory users and synchronize group membership |
| [Personal preferences and notification settings](https://github.com/KimNorgaard/margit/issues/730) | Follow the system theme by default. Allow light and dark overrides. Keep preferences and subscriptions with the account across providers |
| [Evaluate native SAML authentication](https://github.com/KimNorgaard/margit/issues/731) | Assess direct support against federation through an OIDC broker |
| [Associate verified email addresses with commit authors](https://github.com/KimNorgaard/margit/issues/733) | Respect privacy and distinguish profile matches from proof of authorship |
| Merge queue | For busy repositories, built on the CAS ref update |
| Notifications | Email and Slack, built from the event stream |
| Code search | Index fed from WAL events |

## Out of scope

| Feature | Use instead |
|---|---|
| Issues and wikis | Jira, Linear, GitHub Issues |
| Built-in CI | Tekton or any CI, through webhooks and the status API |
| Local passwords, second factors and account recovery | The external identity provider |
| General-purpose pipeline secrets | The platform or CI system's secret store |
| Public social profiles and avatars | An organization directory |
| Package and release registry | An OCI registry such as Harbor or Zot |
| Server-side hook scripts | External admission webhooks and event webhooks |
