# 0102. Manifest size cap for registrations

- Status: accepted, the size check after the entry upload in "Check", and the record of sends, the lookup by exact IDs and the end of the attempt after a refusal as too large in "Refusal and unknown outcome", only for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-26
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)

## Context

[ADR 0050](0050-read-and-request-limits.md#manifest-size-cap) refuses a push that would grow the manifest past 2 MiB, because every pod reads the whole manifest on each request.
It covers only pushes, and [ADR 0087](0087-review-storage.md) and [ADR 0089](0089-review-index.md) set no such limit for registrations.
A registration moves no ref, and its records go into the review index outside the manifest.
It still commits a WAL entry, whose descriptor adds about 140 bytes to the manifest until [compaction](../architecture.md#compaction-retention-and-gc) folds it.
A writer that keeps refreshing a pull request can therefore grow the manifest past the cap while compaction is behind or failing.

## Decision

The cap of ADR 0050 also applies to commits with the entry body `RegisterPullRequest` or `RegisterVersion`.
The limit stays `wal.MaxManifestSize`, and no flag, role or credential changes it.

### Check

- Each commit attempt checks the manifest it is about to write, with the new entry's descriptor, the new review state and the checksum.
  It refuses the registration if that manifest is over 2 MiB and larger than the one it replaces.
- The check runs after the entry upload and before the attempt's first CAS, as for a push.
- After a lost CAS, an attempt on the newer manifest makes the check again, with the other rules that [ADR 0087](0087-review-storage.md#operations) evaluates again.
  A resend of the same CAS writes the same bytes over the same version, so it needs no new check.
- A registration always makes the manifest larger, so one at or over the cap accepts none.
- If the manifest that an attempt replaces already has the registration with the same values, the request commits nothing and the cap doesn't apply.

### Refusal and unknown outcome

The writer returns `wal.ErrManifestTooLarge`, not wrapped in `ErrConflict`.
It proves only that this send registered nothing.
Another send of the same registration, from a retry on another forge pod, can overlap it and commit after compaction makes room.

A send is one registration request from the forge to storage.
It is unresolved until the forge has recorded a result that proves whether it registered anything.
A send that is still running, has an unknown outcome or lost its forge pod is therefore unresolved.

| Forge gets | What it proves | What the forge does |
|---|---|---|
| Too large, every other send is resolved and none registered | Nothing was registered or still can be | Ends the attempt, as for the refused limits in [ADR 0090](0090-browser-review-actions.md#registration-and-retries) |
| Too large, and another send registered or is unresolved | Only that this send registered nothing | Doesn't end the attempt. While the registration is pending, the next retry gets it by its exact IDs first |
| Unknown outcome | Nothing | The same |
| Exact lookup finds it with the same values | It is registered, whatever any send returned | Continues to publication |
| Exact lookup finds nothing | It wasn't in the manifest that the lookup read. An unresolved send can still commit it | Keeps it pending, and can send the same IDs and values again |

- The forge adds each send to the pending registration in PostgreSQL before it makes it, and only while the attempt is pending.
- One transaction locks the pending registration, records a send's definite result once, and ends the attempt if the table allows it.
  No send can then start or register after the attempt ends.
- A count of the sends not proven to have registered nothing, or an equivalent, is enough.
  No history of each send is needed.
- This applies the rule of ADR 0090 for earlier sends with an unknown outcome to overlapping sends too.
- The writer starts another commit attempt only after a definite conflict, which proves that the previous CAS can never land.
  Its refusal is therefore as definite as one on the first.
- The writer never starts another commit attempt after an unknown outcome, and never reports one as too large.
- The Storage API answers a refusal differently from a conflict and from an unknown outcome.
  [Spec 13](../spec/13-storage-api.md) sets the status and code with the routes.
- A refusal records nothing about the IDs, so they can be registered later.
  Each new request gets the same check.

### Scope

- Pushes keep the rule of ADR 0050 unchanged.
- This ADR decides nothing for any other entry body, for merges or for compaction.

## Alternatives

- **No cap for registrations.**
  Compaction normally keeps the entries few, but it waits up to 1 hour after repeated failures ([ADR 0066](0066-compaction-failures-and-gc-timing.md#back-off-per-repository)), and nothing would bound the growth until then.
- **One check before the first attempt.**
  Another write can grow the manifest before the retry, which would then pass the cap.
- **Compact when a registration reaches the cap.**
  Folding must wait until entries are 2 minutes old, and it can't help when refs fill the manifest.
- **End the attempt when a lookup after the refusal finds nothing.**
  An overlapping send can commit after the lookup.
- **The cap for every write.**
  Other writes need their own decision.
  A withdrawal, for example, must [never be refused for a limit](0087-review-storage.md#index).

## Consequences

- At the cap, nobody can open or refresh a pull request for independent review in that repository.
  Existing registrations stay readable.
- Compaction makes room only by folding entries or merging packs.
  It folds once 256 entries are old enough, which frees about 36 KB, so a retry soon after a refusal can fail again.
  If refs fill the manifest, someone must delete refs.
- Compaction can win the CAS against a registration, whose next attempt then sees the smaller manifest and can commit.
- Writes outside this decision can still grow the manifest past the cap, and registrations then stay refused until it shrinks.
- An unresolved send keeps a refused registration pending, even if nothing was registered.
  The attempt can end once every send has resolved without registering anything.
  If a send never resolves, the registration stays pending until a retry finds or commits it.
- The pending registration that ADR 0090 adds to the forge database also accounts for its sends.
- A refused registration leaves its entry and review nodes unreferenced.
  GC removes them under its existing rules ([ADR 0029](0029-compaction-and-gc.md#gc), [ADR 0094](0094-review-node-retention.md)).
- No format, bucket key or existing contract changes.
  Nothing breaks, because no release writes registrations yet.
- The implementation updates [Spec 5](../spec/05-wal.md#33-manifest-size-cap), Spec 13, [Spec 14](../spec/14-forge-api.md#5-idempotency), the architecture and T1.19b in the [threat model](../threat-model.md).
- Tests, for both entry bodies unless stated:
    - Commit a registration that writes exactly 2 MiB, and refuse one that writes a byte more, with no CAS and an unchanged manifest.
    - Refuse one over a manifest that is already above the cap.
    - Lose the first CAS to a write that fills the manifest, and expect `ErrManifestTooLarge` after one CAS.
      Lose it to a compaction that makes room, and expect a commit.
    - Lose the reply to a CAS that landed and brought the manifest to the cap, then send the request again.
      Expect the existing registration and no new entry.
    - Hold a CAS until its request returns an unknown outcome, then fill the manifest without letting that CAS land.
      Send the request again and expect a refusal as too large, then release the CAS and expect it to fail.
    - In the forge, expect a refusal to end the attempt if no other send exists, but to leave the registration pending after an earlier unknown outcome.
    - Send one pending registration from two forge pods.
      Pause the first send after it has read a full manifest, compact, let the second register, then resume the first and expect `ErrManifestTooLarge`.
      Expect the registration to stay pending or published, and a retry to return it with one entry in the WAL.
      Run it with the second result recorded before the refusal, and after it.
    - Hold the second send before its CAS while the first is refused, and expect a lookup to find nothing and the registration to stay pending.
      Release the second, and expect a retry to find the registration.
      Fill the manifest before the release instead, and expect the second refusal to end the attempt.
    - End an attempt while another pod is about to record a send, and expect no request to storage.
    - Send a refused registration again with the same IDs, and expect the same refusal.
      Fold the entries, send it once more and expect a commit.
    - Run the push tests of ADR 0050 unchanged.
