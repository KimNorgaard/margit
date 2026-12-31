# 0134. Required SSH signatures on protected branches

- Status: accepted
- Date: 2026-12-31
- Feature: [In-repo ref policy #36](https://github.com/KimNorgaard/margit/issues/36) and [Commit signature verification (SSH) #37](https://github.com/KimNorgaard/margit/issues/37)
- Supersedes only
    - The `wal.Recheck` signature in [0043](0043-disjoint-cas-retry.md#api).
    - For signer rules, [0093](0093-ref-policy.md#rules)'s permission to create or push at zero approvals and to merge on approvals alone.
    - For current or proposed pins, [0093](0093-ref-policy.md#setting-a-policy)'s GET access and PUT validation.
    - For preserving existing pins, [0003](0003-versioning.md#from-v010)'s ban on writing a new field in release N.

## Context

[0104](0104-ssh-commit-signatures.md) identifies registered keys even for suspended owners.
A stolen human write token can [register a new key](../prior-art.md#signature-trust).
A branch needs to name exactly which keys it trusts.

## Decision

- Add optional `required_ssh_signers` to `RefPolicyRule` and its JSON for [exact branches](../architecture.md#ref-policy).
  Each pin pairs a [human `account_id`](0077-storage-accounts.md) (ULID) with a `fingerprint` (32 bytes, `SHA256:` plus canonical unpadded standard base64 in JSON).
  Omission adds no requirement.
  Allow 1 to 100 pairs per list and 100 distinct pairs per policy.
  Reject duplicate pairs within a rule and conflicting owners of a fingerprint across the policy.
  Sort by account ID then raw fingerprint bytes.
  Keep [0098](0098-required-status-checks.md#rule)'s 60 KiB limit and cap stored pairs at 2,000 per policy before decoding manifests or WAL entries.
- GET and PUT `/-/api/v1/repos/{org}/{repo}/ref-policy` return `ssh_signers_version: 1` with pinned policies.
  GET then requires a token and `Read`, returning 401 to anonymous readers.
  PUT requires that top-level version if the current or requested policy has pins.
  Missing required or unsupported versions return 422, and version 1 stays valid after removal.
  `Admin` can set or [renew](0093-ref-policy.md#restore) rules without live signer evidence.
- The new `margit-store serve -required-ssh-algorithms` lists comma-separated [signature formats](0104-ssh-commit-signatures.md#algorithms), distinguishing `rsa-sha2-256` from `rsa-sha2-512`.
  Omission allows none under these rules.
  Reject empty, repeated or unknown values.
  Record changes and use `Recreate` with identical settings on every storage pod.
- Extend `admission.RefChecker` in `internal/admission/policy` for pushes and merges, including HTTPS.
  All existing checks still apply.
  Create the branch first because a signer rule refuses creation.
  Check every commit reachable from the new tip except those reachable from the old tip, including merges, side histories and objects on other refs.
- Before upload use the manifest being replaced, the date-independent walk behind `push.Proposed` and any push quarantine.
  Apply `internal/sshsig.VerifyCommit` to complete raw commits from `git cat-file --batch` and retain the actual signature format.
  Limit signature work per attempt to 1,000 branch/commit pairs, 8 MiB of batch output and 10 seconds including waits, within existing deadlines.
- Each commit needs an allowed signature by a pinned key still registered to the listed active account, whoever pushes or merges.
  On every attempt read verified `auth/signer-keys` and confirmed `auth/accounts` for the pinned directory afresh.
  Require the key object's version to match across the directory read.
  Hold one of four slots per pod only for these reads, waiting within the same deadline.
  Ignore commit dates and display results.
- Removal or suspension after the corresponding read can let that attempt finish ([0083](0083-account-suspension.md#enforcement)).
  Repeat live checks even on unchanged-policy retries, passing the remaining deadline through `wal.Recheck`'s new context.
  Keep [Spec 5](../spec/05-wal.md) conflict, CAS resend and receipt replay rules.
  Any failure, missing evidence or exceeded limit blocks the entire update with a generic signature refusal.

## Alternatives

- Checking only the tip admits unsigned ancestors.
- Cached keys and accounts can combine states that never coexisted.
- Per-rule version fields miss a whole rule omitted by a partial curl client, even before release.
- Rolling flag changes can give different pushes different answers until the last old pod exits.

## Consequences

- Pinning opts into two breaking API changes, 401 for anonymous GET and 422 for PUT without the version.
- A writer can infer suspension from refusals of otherwise eligible `verified` commits.
  Record this limitation in the [threat model](../threat-model.md) and [Spec 13](../spec/13-storage-api.md#16-security-considerations).
- Keep manifest versions 4 and 5.
  Only signer rules extend the [hash input](../spec/04-formats.md#36-ref-policy) after checks, directly after the approval count if there are none.
  Append `0xffffffff` and the pair count (both big-endian uint32), then each sorted 26-byte ASCII ID immediately followed by its 32-byte raw fingerprint.
  Replay signed `SetRefPolicy` history without today's keys.
- Deploy N everywhere before N+1, using [`Recreate` before v0.1.0](0003-versioning.md#before-v010).
  N enforces pins and supports full GET and PUT, including renewal and removal.
  N returns 422 for a current-revision PUT adding any pair to a branch.
  Only N+1 or later can add pins.
  Older pods refuse unknown fields, so add a [rollback restriction](../deployment.md#roll-back-storage-after-review-or-merging) against going below N after first use.
- Verify each fingerprint independently.
  For rotation, overlap the pins and remove the old one before retiring the key.
- On compromise, [remove the registration globally](0104-ssh-commit-signatures.md#routes) immediately.
  Fence affected writes until every pin for that key is gone because its owner can register it again.
  Replace a last pin in the same PUT or stay fenced.
- A fresh pod can accept a replayed [key registry](0104-ssh-commit-signatures.md#consequences).
  [Reconcile removals](../recovery.md#restore-the-signer-keys) before reopening and correct the claim that nothing depends on signer keys.
- Service accounts cannot sign as trusted owners.
  For bot commits or lost trust, reapply changes on a new branch from the target, sign with a pinned key and repeat review and checks for the new OIDs.
- Move implemented parts of [planned design](../planned-design.md#ref-policy) to architecture and update Specs 4, 5, 8, 9 and 13 and traceability.
  [CEL](0133-git-policy-conditions.md), host policy (#35), SSH transport (#45) and display labels stay separate.
- On both paths refuse another registered key of the same account, unlisted or suspended owners, removed keys and retired pins.
  Test rotation, missing evidence, mixed refs, side histories, bounds, races, restore and mixed releases.
  Test every algorithm, each composite half and refusal of classical fallback.
  `ssh-mldsa87-p384` awaits verifier interoperability under #37.
