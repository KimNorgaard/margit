# Traceability matrix

The matrix maps every MUST and MUST NOT in [docs/spec](../spec/) and every [storage invariant](../concepts/storage.md#storage-invariants) to the code that implements it and a test that fails when it breaks.
It is step 1 of the [storage audit](../storage-audit.md#documentation-and-traceability).

## Files

| File | Source | ID prefix |
|---|---|---|
| [invariants.md](invariants.md) | [Storage invariants](../concepts/storage.md#storage-invariants) | `INV` |
| [01-overview.md](01-overview.md) | [Spec 1, Overview and terminology](../spec/01-overview.md) | `OVR` |
| [02-object-store.md](02-object-store.md) | [Spec 2, The object store contract](../spec/02-object-store.md) | `STORE` |
| [03-bucket-layout.md](03-bucket-layout.md) | [Spec 3, Bucket layout](../spec/03-bucket-layout.md) | `LAYOUT` |
| [04-formats.md](04-formats.md) | [Spec 4, Data formats](../spec/04-formats.md) | `FMT` |
| [05-wal.md](05-wal.md) | [Spec 5, The write-ahead log and commit protocol](../spec/05-wal.md) | `WAL` |
| [06-names.md](06-names.md) | [Spec 6, Names and repository creation](../spec/06-names.md) | `NAME` |
| [07-signatures.md](07-signatures.md) | [Spec 7, Signatures](../spec/07-signatures.md) | `SIG` |
| [08-git-http.md](08-git-http.md) | [Spec 8, Git over HTTP](../spec/08-git-http.md) | `HTTP` |
| [09-auth.md](09-auth.md) | [Spec 9, Authentication and authorization](../spec/09-auth.md) | `AUTH` |
| [10-webhooks.md](10-webhooks.md) | [Spec 10, Webhooks](../spec/10-webhooks.md) | `HOOK` |
| [11-audit-log.md](11-audit-log.md) | [Spec 11, Audit log](../spec/11-audit-log.md) | `AUDIT` |
| [12-operations.md](12-operations.md) | [Spec 12, Operations](../spec/12-operations.md) | `OPS` |
| [13-storage-api.md](13-storage-api.md) | [Spec 13, Storage API](../spec/13-storage-api.md) | `API` |
| [14-forge-api.md](14-forge-api.md) | [Spec 14, Forge API](../spec/14-forge-api.md) | `FORGE` |
| [15-git-ssh.md](15-git-ssh.md) | [Spec 15, Git over SSH](../spec/15-git-ssh.md) | `SSH` |

## Rows

Each row is one requirement.

- **ID.**
  The prefix of the file and a number in document order.
  IDs are never renumbered or reused.
  A new requirement takes the next unused number, and its row sits at its place in document order.
  A row whose requirement is removed is deleted, and its ID stays unused.
- **§.**
  The section number in the spec, or the invariant's bullet number.
- **Requirement.**
  The source line verbatim, without its list marker, with `|` escaped as `\|`.
  Specs and `concepts/storage.md` put one sentence on each line, so a changed sentence no longer matches its row.
  Relative links are rewritten to resolve from `docs/traceability/`.
  An invariant bullet with several claims gets one row per sentence that states a claim.
  A sentence that only gives the reason for another claim gets no row.
- **Code.**
  The file and the function or method that implements the requirement.
  No line numbers, because they drift.
- **Test.**
  The test file and the test function that fails when the requirement breaks.
  In a row with status no test, it names the test that covers the rest of the mechanism, if one does.
- **Status.**
  One of the values below.

| Status | Meaning |
|---|---|
| verified | A test is named, and breaking the code in at least one of the named places made that test fail. |
| covered | A test is named, and nobody broke the code to check it. |
| no test | The code exists and no test fails when it breaks. |
| no code | Nothing implements the requirement. |
| disagrees | The code does something else. The row links the issue. |
| dup `ID` | The requirement restates the row `ID`, which carries the mapping. |
| external | The requirement binds the object store, the operator or a client, and margit doesn't enforce it. |
| review | No test can tell a violation from a valid change, so the review checklist enforces the requirement. |

A row with status no test, no code or disagrees links an issue.
A row with another status links an issue when part of its requirement has no test or needs a decision.

## Verification

To verify a row, a reviewer breaks the code the row names, runs the named test, checks that it fails, and reverts.
Every invariant row was mutation-checked, and so was a sample of each spec's rows.
The rest stay covered until someone verifies them or mutation testing ([#72](https://github.com/KimNorgaard/margit/issues/72)) does.

## Keeping it current

A change that adds, removes or rewrites a MUST line in `docs/spec/` or a claim in the storage invariants updates its row in the same change.
The `spec` skill and the review checklist say so.
`just trace` checks it in CI.
It fails when a MUST line or an invariant sentence has no row, a row quotes a line that no longer exists, or two rows share an ID.
An invariant sentence that explains instead of stating a rule goes under "Not mapped" in `invariants.md`.
