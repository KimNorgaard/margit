# 0114. Review hash of manifest version 5

- Status: accepted
- Date: 2026-12-28
- Feature: [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53), for [#1122](https://github.com/KimNorgaard/margit/issues/1122)
- Supersedes, only for a version 5 manifest:
    - The bytes that `wal.ReviewHash` covers in [0089](0089-review-index.md#signed-root).
    - For commits and compaction of a repository that already has one, the rule that only release N+1 writes a new format, in [0003](0003-versioning.md#from-v010) and in the rollout of [0112](0112-automatic-pull-request-versions.md#consequences).

## Context

[ADR 0112](0112-automatic-pull-request-versions.md#formats) raises a manifest to `schema_version` 5 for good, so that a release that doesn't know automatic versions refuses it.
The manifest is unsigned, and none of the hashes in its head entry covers `schema_version`.
A bucket writer can therefore store a version 5 manifest as version 3, or as version 4 if it has a ref policy, with a new checksum.
The refs, review root and policy stay the same, so every signed hash still matches and `wal.Guard` accepts the manifest.
A pod could then miss an automatic version and register its ID again, which version 5 exists to prevent.

## Decision

`review_sha384` of a version 5 manifest uses its own prefix.

| `schema_version` | Prefix, followed by one zero byte |
|---|---|
| 3, and 4 with `review` | `margit.v1.Review`, unchanged |
| 5 | `margit.v1.ReviewV5` |

The marker, `through_seq` and root follow in the encoding of ADR 0089, and the hash stays SHA-384.
Hashes, entries and signatures of versions 3 and 4 keep their bytes.
The entry gains no field and is signed as before.

### Writing and checking

- `wal.ReviewHash` picks the prefix from the manifest's `schema_version`, and refuses a version that can't have `review`.
- `wal.CheckReviewHash` compares with that one hash.
  It never tries the other prefix, and no flag allows it.

| Part | Rule |
|---|---|
| Commits | Every entry signs the hash for the version of the manifest that its CAS writes, computed again on each attempt. This covers the entry that raises a manifest to version 5 and every later one, whatever its body, also if it leaves the index unchanged |
| `wal.Guard` | Refuses a manifest whose head entry has the hash of the other prefix |
| GC | Reads through the guard before it judges review nodes, so it deletes none after a mismatch |
| `verify` | Reports a mismatch at the head entry as a problem, and doesn't read the index |
| Compaction | Keeps `schema_version` and `review`, because it writes no entry that could sign another hash |

### Rolling upgrade

ADR 0112 calls N the first release that reads version 5 and N+1 the first that writes it.
While both run, a push can reach a pod on N after N+1 has raised the repository to version 5.
N therefore writes to such a repository, but never introduces version 5.

| Action | Release N | Release N+1 |
|---|---|---|
| Raise a manifest to version 5 | Never | With the first automatic version |
| Sign a `RegisterAutomaticVersion` entry | Never | Yes |
| Commit any other entry to a version 5 manifest | Keeps version 5 and signs its hash | Same |
| Compact a version 5 manifest | Keeps version 5 and `review` | Same |

Every storage pod must run N before the first pod runs N+1.
All other new formats keep the rule of ADR 0003.

### Releases that don't know version 5

| Manifest in the bucket | Release that knows only versions up to 4 |
|---|---|
| Version 5 | Refuses the unknown version |
| Version 5 stored as 3 or 4, with the same review root | Refuses it, because the head entry signs the version 5 hash |

If such a release also refuses every `RegisterAutomaticVersion` entry, it refuses the copy before it compares hashes while that entry is the head.
Once another entry is the head, only the hash comparison refuses the copy.

A release from before ADR 0089 checks no review hash.
It refuses versions 3 to 5, but accepts a manifest stored as version 2, as it does today.

## Alternatives

- **Keep one prefix.** The guard then can't tell version 5 from a copy stored as version 3 or 4.
- **A new entry field for the version.** Older releases ignore unknown fields, so they would accept the copy.
- **Add `schema_version` to the hash of every version.** This changes the hashes of versions 3 and 4, and existing entries would no longer match.
- **Release N refuses commits to a version 5 manifest.** Pushes to the repository would then fail on every pod that still runs N.
- **Accept either prefix for version 5.** A mismatch would then no longer show that the version was changed.

## Consequences

- The signed format changes for version 5 only, which no release writes yet, so no data needs a migration.
- Release N must contain the new hash and every commit path for version 5, not only the reader.
- Pods can go back from N+1 to N, but not to a release before N once a repository has version 5.
  The operator first removes every `automatic_versions` list from `-forge-clients-file`, because N refuses the list at startup.
- The [limits of ADR 0052](0052-signed-state-hash.md#what-stays-undetected) remain.
  A pod without a high-water `seq` still accepts an older version 3 or 4 manifest together with its own signed head entry.
- Update the architecture, the threat model, and Specs 4 and 5 with the implementation.
  This includes the rule in [Spec 4](../spec/04-formats.md#62-release-compatibility-policy) that N+1 is the first release that may write a new format.
- Test:
    - Fixed vectors for both prefixes over the same review state, with the existing vectors unchanged.
    - A version 5 manifest stored as 3 without a ref policy and as 4 with one, and the reverse, with the same root and a valid checksum.
      The guard refuses each, GC deletes no review node and `verify` reports a problem.
    - The copies stored as 3 and 4 against a build that knows only versions up to 4.
      The head is an ordinary push committed after the first automatic version, so that build can decode it.
      The test asserts that the refusal is the review hash mismatch.
      A control whose head entry signs the old prefix is accepted.
    - Releases N and N+1 on one bucket, with `automatic_versions` only in the client file of N+1.
      N refuses to start with the file of N+1.
      N+1 registers the first automatic version, N commits a push and compacts, and N+1 then reads and commits.
      The manifest stays at version 5 and each head entry signs its hash.
    - Release N never raises a manifest to version 5.
    - The first version 5 commit, later commits of every entry type, a CAS retry across the upgrade, and a commit that leaves a gap in the index.
    - Compaction of a version 5 manifest, which the guard then accepts.
