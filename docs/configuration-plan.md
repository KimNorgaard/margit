# Plan for configuration and policy

This is a proposal for discussion alongside the [plan for repository ownership and access](organization-access-plan.md).
The [release roadmap](features.md#release-roadmap) tracks approved work, and the [architecture](concepts/identity-and-policy.md#branch-protection-and-change-control) describes current behavior.
This plan adds no features to the roadmap and changes no accepted decisions.

For startup settings, see the [server reference](reference/server-configuration.md) and [Deployment and operations](https://github.com/KimNorgaard/margit/milestone/11).
The planned Helm chart configures the services that run in the cluster.
The planned Crossplane provider uses the Storage API to manage branch protection in an existing repository.

Start with the management API for each resource.
Let the CLI, web UI and external controllers use the same operations.
Keep Git, repository administration and enforcement independent of the forge database.

## What works today

The [ref policy](adr/0093-ref-policy.md) is a useful first example.
On `main`, a caller with `Read` can get the policy and a repository administrator can replace it through the [Storage API](spec/13-storage-api.md), section 6.3.
Each rule protects one exact branch against deletion and non-fast-forward pushes.
Requiring one or more approvals also blocks direct pushes, including the push that would create the branch.
CI can [report and read check results](spec/13-storage-api.md#49-check-results) through the Storage API.
Reporting a result alone never makes it a merge requirement.
The branch must have a [ref policy](spec/13-storage-api.md#63-ref-policy) that requires the check from that reporter.

| Operation | Effect |
|---|---|
| `GET /-/api/v1/repos/netic/gitops/ref-policy` | Read all rules and the current revision |
| `PUT /-/api/v1/repos/netic/gitops/ref-policy` | Replace all rules together, naming the revision the caller read |

Storage commits the policy in the repository manifest and records the change in the write-ahead log (WAL).
Pushes and merges enforce the policy of the manifest they replace.
No role bypasses it.
The [host baseline](https://github.com/KimNorgaard/margit/issues/35) is planned work.
The first Crossplane resource targets v0.2.0.
[Personal preferences](https://github.com/KimNorgaard/margit/issues/730) are unscheduled.

## Management API compatibility baseline

At [b39c89dd](https://github.com/KimNorgaard/margit/tree/b39c89dd), the [routes](../internal/transport/storageapi/storageapi.go), [repository handlers](../internal/transport/storageapi/repos.go) and [policy handlers](../internal/transport/storageapi/refpolicy.go) agree with [Spec 13, sections 5 and 6](spec/13-storage-api.md#5-organizations) on the operations below.
Paths omit `/-/api/v1`.
Here `R` stands for `repos/{org}/{repo}`.

| Operation | Access and result | What a controller can rely on |
|---|---|---|
| POST `orgs`, GET `orgs/{org}` | Host admin. Create returns 201, read returns 200 with name and ID | Create once. Names stay taken. Read back before retrying |
| POST `orgs/{org}/repos` | Organization admin (`<org>/*:admin`). Returns 201 | Creates a private repository. The default is `refs/heads/main`. Host admin alone cannot create it |
| GET `R` | Repository read. Returns 200 with ID, path, visibility and default branch | Observe by path and compare the ID with the one recorded at adoption. Stop on mismatch |
| GET `orgs/{org}/repos`, GET `repos` | Read on each result. Both return 200 | Follow the organization list's next link. The host list examines at most 500 names and can report `incomplete`. Never infer deletion from absence in a list |
| PATCH `R` | Repository admin. Returns 200 | Use one writer per field. No revision protects against stale edits. Omitted or unchanged fields write nothing |
| GET and PUT `R/ref-policy` | Repository read and admin respectively. Both return 200 | Reconcile the entire policy with its revision. An anonymous read of a policy with signer pins returns 401 |

### Recovery after an ambiguous reply

- **Creation.** After a timeout or 503, read the exact name before retrying.
  A duplicate POST returns 409.
  A competing creator may own the result, so require explicit adoption if the expected identity is unknown.
  Neither a path nor matching settings prove who created it.
- **Repository edits.** Invalid branch or visibility values return 422 before either change commits.
  A valid two-field request commits the default branch first, then visibility in a separate log entry.
  Even a 500 can leave the first change in place.
  Reread both fields after an error or lost response and compare with the last observation before writing again.
  Sending one field at a time avoids partial success within a request but cannot detect another writer changing the same field.
- **Policy replacement.** Follow [the reconciliation steps](#reconcile-a-ref-policy) for an identical retry after a lost reply, 409 conflicts and the manifest size limit.
  Preserve signer pins and include `ssh_signers_version: 1` when the current or requested policy has pins.
  This build can retain, renew or remove [SSH signer pins](how-to/webhooks-and-checks.md#required-ssh-signatures).
  Adding a pair to a branch returns 422 even with version 1 and the current revision.
  Stop reconciliation if the desired change is unsupported or the client cannot represent the complete policy.
  A matching stale retry returns 200 without a write.
  Equal rules with the current revision create a new revision, which is essential for [renewal after restore](how-to/recovery.md#renew-the-ref-policy).

A denied request returns 401 for an anonymous caller or 403 for an authenticated one.
A caller allowed to know the resource is missing can receive 404.
See [authorization](spec/13-storage-api.md#4-authorization) and [status codes](spec/13-storage-api.md#15-status-codes) before classifying a response as absence.

### Evidence and release decision

- [Organization](../internal/usecases/createorg/createorg_test.go) and [repository](../internal/usecases/createrepo/createrepo_test.go) creation each have a `TestCreateLostReply` for the object store write.
  The [HTTP tests](../internal/transport/storageapi/storageapi_test.go) cover scopes, duplicates, unknown create outcomes, no-op edits and `TestUpdateRepoPartialFailure`.
  [Host listing tests](../internal/transport/storageapi/allrepos_test.go) exercise incomplete results.
- The [WAL tests](../internal/wal/admin_test.go) cover lost replies and conflicts for both repository settings.
  The [crash tests](../cmd/margit-store/crash_e2e_test.go) exercise a lost manifest reply, and [`TestUseCaseErrorConflict`](../internal/transport/storageapi/routes_test.go) checks the 409 and 503 mapping.
  These test the storage side.
  A client losing the HTTP PATCH response and reconciling a later edit still needs a test under [#1528](https://github.com/KimNorgaard/margit/issues/1528).
- [Policy revision, lost reply and restore tests](../internal/transport/storageapi/refpolicy_test.go), the [two-writer test](../internal/transport/storageapi/refpolicyrace_test.go) and the [recorded curl trial](https://github.com/KimNorgaard/margit/issues/36) cover competing updates, identical retries and renewal.
  The trial used a temporary harness.
- The reviewed operations need no incompatible change before v0.1.0.
  This finding assumes clients accept separate field commits and no conditional PATCH.
  Apply [ADR 0141](adr/0141-configuration-reconciliation.md) to ambiguous creation and concurrent edits.
  Require server-side ID preconditions before [rename and transfer](https://github.com/KimNorgaard/margit/issues/33), since a GET followed by a path-based write cannot bind the write to the ID just read.
- [#1513](https://github.com/KimNorgaard/margit/issues/1513) resolved the stable tag check under [ADR 0140](adr/0140-stable-release-tag.md).
  Recheck the baseline against the final candidate and record any blockers in the [stability decision](adr/0070-release-candidates-for-v0.1.0.md#from-rc-to-v010).
  A change to the API after that candidate requires another candidate.

## Who owns each fact

Give each setting [one source of truth](principles.md#one-source-of-truth).
Keep settings needed for [core operations](principles.md#keep-core-operations-independent-of-postgresql) outside the forge database.

| Scope | Examples | Where to keep them |
|---|---|---|
| Instance | Trusted issuers, signing keys, host baseline | Deployment configuration and mounted secrets under operator control |
| Organization | Repository creation defaults, restrictions on trusted issuers | The object store, once organization identity and update rules are settled |
| Organization and team | Memberships, roles and grants | OpenFGA in the [planned authorization model](planned-design.md#policy), managed through the Storage API |
| Repository | Owner, visibility, default branch, ref policy | Storage owns the repository identity and path. The manifest holds visibility, default branch and ref policy |
| Account | Identity bindings, suspension and access credentials | Storage, keyed by stable identity rather than a profile handle |
| Collaboration | Profiles, pull requests, versions and comments | Forge PostgreSQL under [ADR 0078](adr/0078-forge-persistence.md) |
| Personal preferences | Appearance and notification subscriptions | Forge PostgreSQL, keyed by storage account ID |

The table includes proposed settings.
It doesn't make every deployment setting writable through an API.
For example, an organization owner could select from issuers the instance administrator trusts, but couldn't introduce a new trust root.
Keep enforceable approvals and check results in storage, even when the forge displays them alongside comments.

### Test the boundary

Test a deployment with no forge database configured and a running deployment that loses its connection to PostgreSQL.
Keep the object store and the configured identity and authorization services available during both tests.

- Clone, fetch and push with real Git clients.
  Verify that a protected branch still refuses a forbidden push.
- Browse a private repository with an authorized account and confirm that another account still cannot read it.
- Create a repository, change its policy and read the committed revision through the Storage API.
  Use a service account with `Check` and `Read` to submit a CI result and read it back without starting the forge.
- When configured collaboration loses its database, expect 503 for affected operations.
  Never replace missing collaboration state with empty data, accept anonymous access in place of a failed sign-in or relax a merge requirement.

Check the storage binary's dependency graph for forge persistence packages and PostgreSQL drivers.
Also test the outage, because an HTTP call to the forge can introduce the same dependency without a Go import.
Run a separate test with OpenFGA unavailable.
Requests that need its decision must fail closed.

## A common contract for settings

A scope says whose configuration this is.
A resource says what a client can read, replace and reconcile independently.
For example, changing a repository's default branch should never require sending its visibility or protection rules back.
One repository manifest can hold several such resources.

Use typed requests and responses with explicit validation for each resource.
Share conventions across the Storage API and Forge API.
Avoid a generic key-value settings table, interchangeable database and bucket implementations, or a framework for arbitrary inheritance.

- Address the resource by its scope and stable identity.
  Where an API uses a path, define how a client verifies the identity before writing after a rename, transfer or recreation.
- Return the configured value and an opaque revision for a replaceable resource.
  Define what omission, an explicit zero, an empty list and a reset mean.
  Reject unknown keys and invalid combinations before changing anything.
- Document concurrency, retry and error behavior in the API specification.
  Include examples for a lost reply, a concurrent edit and a change that exceeds a limit.
- Authorize every write at the service that owns the fact.
  Record the authenticated actor and the change in that service's audit trail.
  Never rely on a client-supplied manager name for attribution.
- If another scope affects the result, show the configured and effective values separately, with the source of each restriction.
  A client must be able to edit a local value without copying inherited restrictions into the local configuration.

For example, the branch protection page could list protected branches, the approval count and whether direct pushes are allowed.
Let readers inspect the rules and administrators edit them.
Warn before removing protection or blocking creation of a branch.
Show the full change before saving, because editing one row submits the entire policy.
The CLI and browser should use the same validation and authorization as an external provider.

### Identify the repository

Under [ADR 0141](adr/0141-configuration-reconciliation.md), bind each resource to its storage instance, repository ID and resource kind.
Suppose the reply to a request to create `netic/gitops` never arrives.
Read that exact name.
If the controller never received an ID, even a private repository with the expected default branch could belong to someone else.
Require explicit adoption before managing it.
Check the ID before each edit and stop on a mismatch, denied access or unavailable data.

Before enabling name reuse, require servers to check the expected ID as part of the write.
Upgrade servers first because older versions reject unknown fields.

### Reconcile a ref policy

Suppose Crossplane manages the policy of `netic/gitops`.
The same sequence should work for a Terraform provider, a Kubernetes operator or a script.

1. Read the policy with repository read access and compare all rules and signer pins in canonical order.
   Authenticate even on a public repository when pins are present.
   Stop if the client cannot preserve a field.
   On first takeover, require explicit adoption or replacement even if the rules match.
   If they agree, record the observed rules and revision in the controller and skip the write.
   A successful PUT with the current revision writes a new revision even when the rules are equal.
1. If they differ, compare the live revision and rules with those from the last successful reconciliation.
   If either changed unexpectedly, require an explicit choice to adopt or replace them.
1. As repository administrator, send the complete desired policy with the revision just read.
   Include `ssh_signers_version: 1` when either policy has pins, even when removing the last pin.
   To clear protection explicitly, send empty rules.
   After a lost reply, resend the identical request.
   An old revision with matching rules succeeds without another write.
1. On a 409 with `manifest_too_large`, [make room in the manifest](adr/0119-check-and-policy-manifest-cap.md) before retrying.
   An earlier copy of the request could still succeed.
1. On any other 409, read the policy again.
   A push or compaction can win the conditional write without changing the policy.
   If the rules now match the desired rules, record the observation without claiming authorship.
   Otherwise retry only if both the revision and the rules match the original observation.
   Even a new revision with the old rules requires explicit adoption or replacement.

Bound all retries with backoff and a deadline.
Report an unresolved outcome on exhaustion.
A browser form should preserve the administrator's edit for comparison.

During a [restore](adr/0093-ref-policy.md#restore), suspend reconciliation.
The administrator must renew the policy revision even when the rules match, then verify the result before reopening access.
After a size refusal, reread and verify both the new revision and the desired rules.
Discard pre-restore retries before resuming reconciliation.

### Change the default branch

Suppose the controller observes `refs/heads/main` and wants an existing branch named `refs/heads/release`.
Send only `{"default_branch":"refs/heads/release"}` in the repository PATCH.
Omitting the field leaves it unchanged.
The default of `refs/heads/main` on creation does not reset an existing repository.

After a conflict or lost response, reread the repository.
Stop if the branch is already `release`.
If it is now `stable`, show the competing edit.
If it remains `main`, retry with bounded backoff and a deadline.
Report any uncertainty if the original request could still commit.

A second writer can change the branch between that read and the retry, losing its edit.
Keep one writer per field until the server can check a revision on PATCH.
If a request also changed visibility, reread both fields.
The branch may have committed while visibility stayed private.
Reconcile the remaining field separately.

### Reconcile a team and its grants (planned)

The existing ref policy PUT replaces every rule.
The planned [Storage API operations](adr/0148-inspecting-organization-access.md#management-and-inspection) for [#1538](https://github.com/KimNorgaard/margit/issues/1538) manage one team or one explicit assignment at a time.
An assignment is an organization role, a team membership or a repository grant.

Suppose an operator manages the `release` team in `netic` and its writer grant on `netic/gitops`.
Management reads and writes require `HostAdmin`, including for controllers.
Use a separate identity per controller and keep credentials out of configuration, observations and logs.

1. Bind the controller to the storage instance and verify the owning organization and repository IDs.
   Supply the organization ID on every mutation and the repository ID on grant changes.
   Stop on any ID mismatch.
1. Look up `release` by exact name within `netic`.
   Every management read returns the organization revision, even for explicit absence.
   Use the revision just read for each change, including creation and deletion.
   If absent, request creation and repeat the lookup if the reply is lost.
   Require explicit adoption of any matching team ID before managing it.
   Adoption alone writes nothing.
1. Read the team membership by stable account and team IDs for an existing organization member.
   Add the member if absent.
   Separately read the writer grant for the active team and add it if absent.
   Identify each grant by subject kind (account or team), permanent subject ID and role within the repository.
   Skip each write when the assignment already matches.
1. Suppose the member also has a direct reader grant.
   A repository administrator with `Admin` can [inspect both sources](https://github.com/KimNorgaard/margit/issues/1525) but needs `HostAdmin` to change them.
   Revoking only the team grant leaves the direct reader grant and team membership intact.
   Starting with both grants, revoking only the direct grant leaves inherited writer access.
   Never copy inherited access into a direct grant.

Even an unrelated edit in the organization can cause a 409.
Reread the team or assignment and check for competing changes before retrying.
After a lost reply, reconcile from a fresh read and report any unresolved outcome.
A match confirms current state only.
The [signed audit record](adr/0146-openfga-relationship-writes.md#one-transaction-per-change) identifies the actor and attempted change.
Storage can confirm commit if the revision matches the audit event ID.
While the original revision remains, storage may retry only the identical transaction within the request deadline.
A later revision can obscure the outcome.

Administration works without the forge or its PostgreSQL database.
Stop on denial, incomplete data or unavailable OpenFGA.
With OpenFGA disabled, the management routes are absent.
None of these cases establishes that an assignment is absent.

## Several managers

Keep three questions separate.

| Question | Authority |
|---|---|
| Who may change the policy? | Storage authorization, including relationship grants when enabled |
| Who changed it? | The authenticated actor in the WAL |
| Who should keep it at the desired value? | The deployment's choice of reconciler |

An organization can have several owners and a repository can have several administrators.
Prefer one active reconciler per replaceable resource.
For example, Crossplane could manage repository creation, an operator could manage the ref policy and Terraform could manage team grants.
Give each its own service account and only the permissions it needs.
Check the actual permission boundaries before delegating, because repository `Admin` covers more than one setting.
Decide separately what happens when someone deletes a controller's configuration.
For example, removing a Crossplane resource should leave branch protection intact unless the administrator explicitly requests its removal.

If Crossplane manages `main` and an operator manages `release`, both replace the same list of rules.
Revisions detect stale writes, but both controllers could read again and take turns removing each other's rules.
Combine their desired rules before writing, or choose one controller to manage the whole policy.
For a handover, stop the old reconciler, compare the live configuration with the new desired state and verify that the first reconciliation makes no unexpected changes.

If operators need it, consider optional `managed_by` and `management_url` metadata on a resource.
The UI could warn that an external manager may revert an edit and link to the source of configuration.
Decide who can set and see that metadata before exposing it, since even a public repository can have a private management URL.
Enforce read-only access through authorization.
Defer ownership leases, controller registration, automatic arbitration and field-level ownership until a deployment needs them.

## Defaults and constraints

Start with defaults applied once, when a repository is created.
Changing an organization's default visibility to private would affect new repositories only.
Show the existing public repositories separately so the administrator can decide whether to change them.
A host rule forbidding public repositories is a constraint and needs its own enforcement and rollout rules.

For approval counts, consider this proposed example for an existing branch.

| Source | Value | Effect |
|---|---|---|
| Host minimum | 1 approval | Applies to this branch across the instance |
| Organization minimum | 2 approvals | Raises the minimum for this organization's repositories |
| Repository rule | 3 approvals | Requires 3 approvals on this branch |

Resetting the local rule would leave both minimums in force, so this branch would still require two approvals.
If a minimum rises above an existing rule, enforce the higher minimum once it takes effect and show the discrepancy.
Leave validation of a whole-policy PUT to the [host baseline decision](https://github.com/KimNorgaard/margit/issues/35).
For example, if the minimum rises from one approval to two, editing `release` still sends the old value of one for `main`.
Decide how to distinguish an unchanged value from a new request to weaken a rule.
Test both an unrelated edit and the mandatory [revision renewal after a restore](adr/0093-ref-policy.md#restore).
Decide how to initialize a protected branch before applying approval requirements to repositories that don't have it yet.
For required checks, preserve every mandatory pair of check name and reporter.
An approval count and a set of checks need different ways to combine values.

### When does an organization rule take effect?

Suppose an administrator raises the minimum for 10,000 repositories while a push is in flight.
The repository's conditional write checks only its own manifest.
An organization rule can change between the pod's last read of that rule and the write.

| Approach | What remains to solve |
|---|---|
| Read the organization policy on each write | Adds a remote read and still leaves the race above |
| Cache the policy on each pod | Different pods can enforce different revisions |
| Copy effective rules into each repository manifest | Each repository changes atomically, but propagation can stop halfway |
| Look up the policy in forge PostgreSQL | Git now depends on the forge database and the two writes still aren't atomic |

Defer mandatory organization-wide inheritance until an ADR defines when a change takes effect, what happens to in-flight writes, how operators see incomplete rollout and how restore or transfer affects enforcement.
Test a delayed push, a concurrent merge, a stale pod and a failed rollout against that decision.
The host baseline must apply from the first push.
If pods read it from deployment configuration, old and new pods can enforce different revisions during a rolling update.
The decision for [#35](https://github.com/KimNorgaard/margit/issues/35) must specify when a new baseline takes effect and how to keep pods with an obsolete baseline from accepting writes.

## Compatibility with the access plan

- Use the [owner type and stable ID](organization-access-plan.md#owners-and-names) for owner-scoped configuration.
  A matching handle alone establishes no relationship.
  A future personal repository would have no organization defaults or team grants.
  Host restrictions would still apply.
- Follow the [roles and grants](organization-access-plan.md#roles-and-grants) proposal.
  Under [ADR 0144](adr/0144-organization-access.md#authority), organization ownership alone grants no repository access.
  A team maintainer managing membership gets no implicit permission to change branch protection.
  Keep the permission to report checks separate from Git write access.
- Follow the [sign-in plan](organization-access-plan.md#sign-in-and-organization-sso) for provider restrictions, including their effect on existing credentials.
  A preference or linked profile cannot satisfy an issuer requirement.
- Use the [administration flow](organization-access-plan.md#administration) for browser forms.
  Keep ordinary browser sessions free of `host:admin` and decide elevation separately.
  A UI warning about a controller cannot grant or revoke access.

## Delivery order

The [Configuration management milestone](https://github.com/KimNorgaard/margit/milestone/10) tracks the first six items.
The `curl` trial in [#36](https://github.com/KimNorgaard/margit/issues/36) exercised competing policy edits.
Use that evidence alongside the [restore procedure](how-to/recovery.md#renew-the-ref-policy).

| Target | Work | Evidence |
|---|---|---|
| v0.1.0 | Check the current management APIs ([#1534](https://github.com/KimNorgaard/margit/issues/1534)) | Document retries, partial updates and compatibility gaps before the final candidate |
| v0.2.0 | Decide the common contract ([#1533](https://github.com/KimNorgaard/margit/issues/1533)) | Explain stable identity, revisions, conflicts and recovery with worked examples |
| v0.2.0 | Implement typed ref policy operations and the CLI ([#1535](https://github.com/KimNorgaard/margit/issues/1535)) | An ordinary unchanged reconciliation skips the write. Explicit renewal after restore still works |
| v0.2.0 | Add branch protection to settings ([#1536](https://github.com/KimNorgaard/margit/issues/1536)) | An authorized administrator can compare competing changes without losing the proposed edit |
| v0.2.0 | Deliver one ref policy resource in an external Crossplane provider ([#1537](https://github.com/KimNorgaard/margit/issues/1537)) | Adopt without rewriting, detect drift and preserve protection when management stops |
| v0.2.0 | Exercise memberships and grants ([#1538](https://github.com/KimNorgaard/margit/issues/1538)) with [#31](https://github.com/KimNorgaard/margit/issues/31) and [#32](https://github.com/KimNorgaard/margit/issues/32) | Revoking one grant preserves unrelated access. Storage administration still works without the forge database |
| v0.3.0 | Apply host policy ([#35](https://github.com/KimNorgaard/margit/issues/35)) and delegate access management ([#1527](https://github.com/KimNorgaard/margit/issues/1527)) | Show which restrictions apply and who can change each setting |
| Later | Consider creation defaults, personal preferences and mandatory organization constraints separately | Define rollout, outage and restore behavior before enforcing inherited constraints |

Keep providers outside the server repository so the server needs no Kubernetes or Terraform dependency.
Evaluate a Terraform provider, a native operator or a YAML client for Tekton against actual demand.
They should all be able to configure storage without running the forge.

Before starting unlisted work, follow the [feature and ADR process](../CONTRIBUTING.md#from-issue-to-implementation).
Record decisions on persistence, trust, policy enforcement and consistency before implementing changes to those guarantees.

## References

- GitHub [combines rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/about-rulesets) and applies the most restrictive version of overlapping rules.
  Its [rules API](https://docs.github.com/en/rest/repos/rules) is a reference for showing what applies to a branch.
- GitLab's [cascading settings](https://docs.gitlab.com/development/cascading_settings/) distinguish inherited values from locked settings and describe the cost of propagating changes to descendants.
- Forgejo separates [instance configuration](https://forgejo.org/docs/latest/admin/installation/binary/) from [branch protection in repository settings](https://forgejo.org/docs/latest/user/repository/protection/).
- [Crossplane managed resources](https://docs.crossplane.io/latest/managed-resources/managed-resources/) illustrate reconciliation through an external API.
  [Kubernetes Server-Side Apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/) illustrates the additional machinery needed when several managers own fields of the same resource.
