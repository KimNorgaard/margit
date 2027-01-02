# 0147. Checked identities and write access on each attempt

- Status: proposed
- Date: 2027-01-02
- Feature: [ReBAC via OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31)
- Supersedes: the internal `Check`, `Func` and `Admit` signatures in [0020](0020-authn-authz-admission.md), and the reuse of write authorization on [disjoint push retries](0043-disjoint-cas-retry.md#what-the-recheck-covers) that require OpenFGA.

## Context

[ADR 0144](0144-organization-access.md) requires a current grant for a human to push or merge with OpenFGA enabled.
Revoking a team grant during a pack upload changes no input to [admission](../spec/09-auth.md#9-admission).
A [cached permission](../prior-art.md#disabling-must-survive-a-new-login) can therefore allow a write after revocation.

## Decision

### Checked IDs

- Add `accountID string` after `authn.Principal` in `authz.Authorizer.Check` and `authz.Func`.
  Pass the [account ID checked at authentication](0088-checked-account.md) unchanged, including an empty ID.
  Never resolve the subject again to fill or replace it.
- Add `OrgID` and `RepoID` to `authz.Resource`.
  Storage supplies [`Organization.id` and `NameClaim.repo_id`](../spec/06-names.md) for a repository grant check.
  Keep the names for scope checks and take visibility from the attempt's manifest.
- Change `admission.Admitter.Admit` to `Admit(ctx context.Context, req *margitv1.AdmissionRequest, accountID, orgID string) error`.
  Both `push.Commit` and `decide.Merger` pass the checked IDs through `push.Admit`.
  The policy uses them with `req.repo_id` for the same `Check(Write)` as the transport.
  A merge uses the acting person's account, never an ID supplied by the forge.

Once the transport has resolved the repository, refuse admission and publication if any required ID is missing, invalid or differs from the original binding.
This check cannot decide what a caller learns during lookup.
Before admission, transports must apply [0144’s lookup rules](0144-organization-access.md#consequences), including equivalent authorization checks for missing and forbidden names during outages.
A failed lookup is an error, never a denial or permission to write.
The built-in authorizer ignores the added IDs and requires no new lookup.

### Final write check

Keep early authorization and admission, including admission of pushes containing only no-op deletes.
For writes that require OpenFGA, check scope and grant afresh on each attempt.

- For HTTP and SSH pushes, the push use case supplies the WAL writer with a callback that repeats only admission's `Check(Write)` on the attempt's snapshot.
  Call it after uploads, before the final deadline checks and first manifest compare-and-swap (CAS) of each attempt.
  A [disjoint retry](../spec/05-wal.md#61-retrying-on-the-newer-manifest) keeps all existing rechecks and gets its own final check within the remaining budget.
- For merges, use the existing checks before reading the manifest and after preparation, just before calling the WAL writer.
  Keep credential revalidation and require the same actor and forge client on every [attempt](../spec/05-wal.md#372-attempts).
  Repeat [admission and merge rules](../prior-art.md#conditions-at-merge-time) on each new snapshot unless a receipt already exists.
  Returning that receipt still requires access.

A denial, error or timeout stops the attempt before publication.
Leave orphan uploads to garbage collection.
An attempt past its final check may finish.
[Read-back and identical resends](../spec/05-wal.md#5-resolving-a-failed-cas) resolve that same attempt without another check.
Only a proven conflict permits an internal retry on a newer manifest.

## Alternatives

- Adding IDs to the admission protobuf changes a versioned contract for facts available inside the storage process.
- Checking only on conflict misses revocation during the first upload.

## Consequences

- Internal Go callers change.
  [ADR 0088](0088-checked-account.md), admission schema 1, public contracts, bucket formats and built-in behavior remain unchanged.
- Test real OpenFGA with a private repository.
  Revoke write access or interrupt OpenFGA before the final check of the first attempt and between attempts for HTTP pushes, SSH pushes and merges.
  Expect no ref movement by the refused writer.
- Test mismatched IDs, unchanged built-in access without account bindings and a lost success reply followed by revocation.
  Expect one committed update in the lost-reply case.
