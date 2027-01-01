# 0141. Reconcile one configuration resource at a time

- Status: accepted
- Date: 2027-01-01
- Feature: [Configuration contract #1533](https://github.com/KimNorgaard/margit/issues/1533)

## Context

A browser, a CLI and a controller can edit the same repository.
[Spec 13](../spec/13-storage-api.md#63-ref-policy) gives a ref policy a revision.
A repository edit has no revision and can partially succeed.
A client that retries both operations the same way can overwrite another administrator's edit.

## Decision

Use the owning service's typed operations.
For these examples, `pkg/client` reads `Repository.id` at `/-/api/v1/repos/{org}/{repo}` and `RefPolicy` at its `/ref-policy` subresource.
[Storage](../concepts/architecture.md#why-storage-and-the-forge-are-split) owns both examples and authorizes each request.
Git and direct administration remain [independent of forge PostgreSQL](../principles.md#keep-core-operations-independent-of-postgresql).

- Bind a manager to the storage instance, repository ID and resource kind.
  Use names for lookup and verify the ID before writing.
  After an ambiguous create, read the exact name and require explicit adoption if the ID is unknown.
  Stop on mismatch, denied access or unavailable data.
- Keep desired values, the last observation and any effective values separate.
  Compare configured values in canonical order, including all signer pins.
  Never write back a derived restriction.
  Treat omission on creation as the documented default and omission on PATCH as unchanged.
  Send explicit zero or false where valid and reset only through a documented operation.
- Validate the complete edit before sending it.
  Storage enforces validation and permissions and records the actual writer in the WAL.
  Use a separate identity per controller.
  Removing a controller leaves its settings intact.
  Require explicit adoption or replacement when taking over.

### Ref policy

Read the complete policy with repository read access and replace it as repository admin.
[Signer pins](0134-required-ssh-signatures.md) require authenticated reads even on public repositories.
Include `ssh_signers_version: 1` when either policy has pins, including removal and identical retries.
Stop if the client cannot preserve a field.
Skip equal rules in normal operation.
Before replacing different rules, compare them with the last successful reconciliation.
If the revision changed, even with identical prior rules, require explicit adoption or replacement before writing.
Supply every rule and its approval count, including zero.
Omitting a rule removes it and omitting optional checks or pins clears them.
Reject nulls and unsupported additions of pins under ADR 0134.
To clear protection, explicitly send empty rules with the observed revision.

After a lost reply, retry the identical PUT with bounded backoff and a deadline.
A stale revision with matching rules succeeds without writing.
This confirms observed state, not authorship.
After [manifest_too_large](0119-check-and-policy-manifest-cap.md), make room before retrying.
An earlier attempt can still commit.
On another 409, reread and compare with the desired and last observed rules.
Accept a match with the desired state.
Retry only if the original revision and rules still match.
Otherwise stop and show the competing edit.
On exhaustion report the unresolved outcome.

During [restore](0093-ref-policy.md#restore), suspend controllers and isolate storage.
Renew even an empty or unchanged policy.
Reread after a size refusal and verify the desired rules and a changed revision before reopening.

### Default branch

Use one writer for this field and PATCH only `default_branch`.
After a conflict or uncertain response reread the repository.
Stop if the desired branch is set or an unexpected value appears.
Retry only the original observation with bounded backoff and a deadline.
Report uncertainty if a previous attempt could still commit.
A concurrent edit between read and write still wins or gets overwritten.
For a combined PATCH reread both fields because the branch can commit before visibility fails.

## Alternatives

- A common settings endpoint would hide the different write and recovery rules.
- Keeping path-only writes after name reuse could change the wrong repository.

## Consequences

- No wire or storage format changes and no breaking changes.
  Before [rename or reuse](https://github.com/KimNorgaard/margit/issues/33), specify additive server-side ID preconditions and require support before enabling path changes.
  Upgrade servers before clients send new fields because old servers reject unknown keys.
  Require a revision precondition before allowing concurrent managers of a PATCH field.
- Test Spec 13 §6 with ambiguous creation, ID mismatch, signer removal, lost replies, competing edits, partial PATCH success and restore renewal.
