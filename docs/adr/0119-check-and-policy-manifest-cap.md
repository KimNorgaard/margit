# 0119. Manifest size cap for check reports and policy changes

- Status: accepted, the rule to stop after a 409 for a check report that lost every write attempt superseded by [0137](0137-check-report-contention.md)
- Date: 2026-12-28
- Feature: [Required status checks #40](https://github.com/KimNorgaard/margit/issues/40) and [In-repo ref policy #36](https://github.com/KimNorgaard/margit/issues/36)
- Supersedes, only for this cap: [required pairs always have room](0098-required-status-checks.md#storage), [any other report becomes current, and clients stop after a 409](0098-required-status-checks.md#order-and-replay) (0098), and [a PUT with the current revision always writes](0093-ref-policy.md#setting-a-policy) (0093)

## Context

The [2 MiB manifest cap](0050-read-and-request-limits.md#manifest-size-cap) doesn't cover `ReportCheck` or `SetRefPolicy`.
Each commit adds about 142 bytes (measured), even with equal rules, so repeats grow the manifest without bound while compaction fails.

## Decision

`wal.MaxManifestSize` also applies to both entry bodies, with no exemption or reserved space.
Each attempt runs these steps on the manifest it replaces:

1. Check the caller and request, and a report's repository ID, markers and complete index.
1. Answer replays and conflicts as in [0098](0098-required-status-checks.md#order-and-replay) and [0093](0093-ref-policy.md#setting-a-policy), without the cap.
1. Apply the other rules, and refuse a new optional result at 100 or more, because policy changes may leave more than 100.
1. Apply the [size check](0102-registration-manifest-cap.md#check) to the exact new manifest, then upload and send the CAS.

- A PUT that shrinks the manifest commits even above the cap.
- After a lost CAS, a report runs all steps again, and a PUT returns 409.
- After an unknown CAS outcome, the writer stops and never reports a refusal for size.
- A refusal is `wal.ErrManifestTooLarge`, not wrapped in `ErrConflict`, and 409 with the code `manifest_too_large`.
  It records nothing, and an earlier copy of the request can still commit.
- After that code or an unknown outcome, the client can resend the identical request, with its `id` and `after` or expected revision.
  After any other 409, a reporter stops and an admin reads the policy again.
- To make room, wait for [compaction if due](0107-merge-manifest-cap.md#consequences), and fix it if it fails.
  If that isn't enough, [delete unused, unprotected refs](../recovery.md#delete-refs-to-make-room) to fit the deletion's entry and all following writes.

### Policy after a restore

The [restore steps](0093-ref-policy.md#restore) stay mandatory at the cap, and only an admin can reach storage.
After `manifest_too_large`, make room and start again with a new GET.
Reopen only when the final GET confirms the wanted rules under a changed revision.
Without room, storage stays closed.

### Earlier success

A refused `pending` leaves an earlier `success` current, so that commit can merge at any later time.
CI starts work only after its `pending` commits, or fails visibly.
To stop such merges, an admin must:

1. Shut out everyone else, including the forge, replace all storage pods and wait until old ones exit.
1. GET the current result for each refused `pending` that CI lists.
   Clear only a `success` whose `seq` is the `after` of that `pending`.
1. Make room, admit the reporter, and resend those reports unchanged.
1. GET again, and reopen only when none needs clearing.

A merge that an old pod already sent can commit until a resent `pending` does.
If CI's list may be incomplete, keep storage closed or accept the risk.

## Alternatives

- **Exempt policy PUTs, required pairs or replaced `success` results.** All can repeat without bound.
- **Exempt restores.** Storage can't detect isolation.
- **Write nothing for equal rules.** Restores need a new revision.
- **Reserve space, or stop merges by policy change.** The space can fill up, and the PUT can be refused.

## Consequences

- At the cap, checks can't report and admins can't add protection, but existing rules apply.
- Someone with `Write` can fill the manifest to keep an old `success`, then make room and merge, an accepted threat.
- Default branch, visibility and withdrawal writes stay uncapped.
- No format or contract changes and nothing breaks, because no release writes these entries.
- Implementation updates Specs 5 and 13, the architecture, the threat model and the recovery guide.
- Tests cover both limits, shrinking PUTs, replays, CAS outcomes, both recoveries, delayed PUTs and racing merges.
