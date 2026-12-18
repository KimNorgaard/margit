# 0068. Compromised git during a push

- Status: proposed
- Date: 2026-12-18
- Feature: none, storage audit finding [#640](https://github.com/KimNorgaard/margit/issues/640)

## Context

A push runs `git receive-pack` and its `index-pack` with write access to the repository's cache directory ([ADR 0049](0049-git-sandbox.md)).
The pre-commit checks of [Spec 8, section 6.2](../spec/08-git-http.md#62-the-pre-receive-callback-and-pre-commit-checks) run `git cat-file` and `git rev-list` on the quarantine, with the cache's `objects/` as the alternate.
A pushed pack that gives code execution in `git` can write objects into `objects/` outside the quarantine, so the checks pass for refs whose objects the uploaded pack lacks.
It can also rewrite the quarantine's pack and index after the checks, so the index files content under an object ID it doesn't hash to, including an ID that another user pushed.
No part of margit hashes git objects again, so the commit stores either pack.
ADR 0049 and T2.6 in `docs/threat-model.md` list only the damage to one pod's cache.

## Decision

margit accepts this risk and changes no code.

The damage stays in the repositories that the pusher may push to:

- Clients hash every object they receive, so a clone or fetch that needs a missing or forged object fails, and `receive-pack` refuses later pushes for missing objects.
- Unverified: Storage API reads use `git cat-file`, which doesn't hash, so they may serve forged content under the existing ID.
- Unverified: if compaction keeps a forged copy, GC deletes the replaced pack after the retention window, and the original objects are gone from the bucket.

Other repositories, the bucket's other keys, the signing and token keys and the store credentials stay out of reach, as ADR 0049 describes.
Below Landlock ABI 6, a compromised `git` can still signal the server, which ADR 0049 already accepts.

An operator repairs the repository by putting back the manifest from before the push ([recovery.md](../recovery.md#restore-a-manifest)).
That needs bucket versioning or a backup, and a restore before GC deletes the packs that compaction replaced.
The WAL entry names the pusher and the request.
`margit admin verify` doesn't detect this damage yet ([#652](https://github.com/KimNorgaard/margit/issues/652)).

## Alternatives

- Check a copy of the pack in processes that `receive-pack` can't write to, with only the bucket's packs as the alternate.
  It costs a copy of the pack and a second `index-pack` run on every push, up to 2 GiB.
  It stops only exploits in `receive-pack`'s own parsing of commands, capabilities and shallow lines, because the checking `git` parses the same pack and an exploit in pack parsing fires again.
- Verify every pushed pack in Go, without `git`: hash each object and check types and connectivity.
  It is the only option that holds against an exploit in pack parsing.
  It needs a pack parser with delta resolution and its own fuzzing, which is far larger than the risk.

## Consequences

- No format or invariant changes, and nothing breaks.
- This widens what ADR 0049 accepts that a compromised `git` can do, from one pod's cache to the bucket.
- Spec 8, section 6.2, says the pre-commit checks refuse every push with incomplete objects.
  A follow-up pull request adds that this holds only while `git` itself is not compromised, and updates T2.6 in `docs/threat-model.md` and `docs/recovery.md`.
- Nothing new is tested.
  The existing sandbox tests still cover what a compromised `git` can't reach.
