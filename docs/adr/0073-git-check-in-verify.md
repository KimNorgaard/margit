# 0073. Git check in admin verify

- Status: accepted
- Date: 2026-12-22
- Feature: Git check in admin verify, [#652](https://github.com/KimNorgaard/margit/issues/652)
- Supersedes: the rejection of `git fsck` under "Alternatives" in [0036](0036-storage-api-admin.md)

## Context

`margit admin verify` checks that every object the manifest names exists and matches its SHA-384 ([ADR 0036](0036-storage-api-admin.md)).
ADR 0036 left out `git fsck`, because the pack hashes catch damage to stored bytes.
[ADR 0068](0068-compromised-git-during-a-push.md) later accepted that a compromised `git` during a push can store a pack that lacks objects, or an index that files content under an object ID it doesn't hash to.
The SHA-384 of such a pack is correct, so verify reports no problem.
[Restore a manifest](../recovery.md#restore-a-manifest) relies on verify to confirm a repair.

## Decision

Verify gets an optional git check.

| Part | Change |
|---|---|
| `POST /-/api/v1/repos/{org}/{repo}/verify` | Query parameter `git`, a boolean, default `false`. Any other value is 422 |
| `VerifyReport.git_checked` | New optional boolean, `true` when the git check ran to its end, with or without problems |
| `VerifyReport.git_error` | New optional string, why the git check didn't run to its end |
| `margit admin verify` | Flag `--git`. It exits 1 when the report has a problem or `git_checked` isn't `true` |
| `pkg/client` | New method `VerifyGit`. `Verify` keeps its signature |

A server from before this change ignores the parameter, and the missing `git_checked` tells the client so.

### Steps

1. Run the checks of ADR 0036 as today.
   With `git=true`, the pack step also writes each pack it reads, without its index, to `<cache-dir>/.run/verify-<ulid>/`, so each is downloaded once.
1. If a pack or index is missing or damaged, stop here with a `git_error` that says so.
   This includes a pack that GC deleted during the run.
1. For each pack, run `git index-pack -o` to build a new index from the pack alone.
   If its SHA-384 differs from the one the manifest records for the stored index, the stored index is a `Problem`.
1. Write `config`, `packed-refs` and `HEAD` from the same manifest, as the cache does.
1. Run `git rev-list --objects --all --missing=print` on the packs with their new indexes.
   Its output counts only when it exits 0 and writes nothing to stderr.
   Each object it prints as missing, and that none of the new indexes holds, is a `Problem` with the manifest's key.
   The report names the first 100 and the total.
   If an index holds one, git couldn't read the pack, and the check failed.
1. If no object is missing, run `git fsck --full --no-dangling --no-progress` on the same directory.
   It finds what is left, such as a tree that lists a commit as a file.
1. Delete the directory.

- The packs come from the bucket and not from the pod's cache, because the cache is what a compromised `git` can write to.
- `git index-pack` hashes every object, so in step 5 every object has the ID it hashes to.
- No git command reads the stored index, because a forged one can make `git fsck` loop until it runs out of memory.
- The commands run in the sandbox of [ADR 0049](0049-git-sandbox.md) with access to that directory only, `gitexec.Write` for `index-pack` and `gitexec.Read` for the other two.

### Damage and failed checks

Only an index that differs and a missing object of step 5 count as damage.
The check failed if a git command exits with an error, is killed or can't start, if `rev-list` writes to stderr, or if the server can't write a file, such as on a full volume.
The report then has `git_error` with the first 4 KiB of git's output, and no `git_checked`.
Lines of `git fsck` that start with `warning` or `notice` are left out, because a pusher can cause many of them.
Problems from an earlier step stay in the report.

git exits with the same code for damaged input and for running out of memory, so margit doesn't guess.
The same holds for `git fsck`, so what only `fsck` finds is a `git_error` with its message.
The operator sees that the repository isn't confirmed, and why.
The server replaces every control character in git's output with a space, because the pusher may have chosen that text.

Checked by hand with git 2.56.1:

| Repository | Result |
|---|---|
| Packs from `receive-pack` and `pack-objects --stdin-packs` | The new index is byte-identical to the stored one |
| An index with a changed object ID | The new index differs |
| A pack that lacks a blob, tree, commit, tag or the commit a ref names | `rev-list` prints it as missing and exits 0 |
| Intact, or empty | `rev-list` prints nothing as missing, and stderr is empty |
| A tree that lists a tree as a file, or a branch that names a blob | `rev-list` finds nothing, and `git fsck` exits with an error and names the object |
| A forged index, after step 3 rebuilt it | `git fsck` exits 0 |
| Intact, with an unreadable index | `rev-list` prints a present object as missing and exits 0 |
| Intact, with an allocation limit that is too low | `rev-list` exits 128 and prints nothing as missing |

### Limits

- One git check runs at a time on each pod.
  A second one gets 429 with `Retry-After: 10` before it reads anything.
- `-git-max-cpu` and `-git-max-memory` bound each git command.
  The check has no time limit, as verify has none, and it ends when the client disconnects.
- The check needs free space on the cache volume for the repository's packs and new indexes, outside `-cache-max-bytes`.
  On an `emptyDir` with a `sizeLimit`, the kubelet evicts a pod that goes over it, so the sizing rule in `docs/deployment.md` adds the largest repository.

## Alternatives

- **`git index-pack --verify` and `git fsck --connectivity-only`**, as #652 proposes, or `git fsck --full` alone.
  Their exit codes don't separate damage from a failed check.
  An intact repository made `git fsck` exit 1 to 16 when it ran out of memory or a child process was killed, and a forged index made it loop until it ran out of memory.
- **Always run the git check.**
  It needs disk space for the whole repository, and scheduled runs over many repositories would take much longer.
- **Check in the CLI, on the operator's machine.**
  A clone gets only what the refs reach, and `upload-pack` serves one copy of an object, so a forged second copy stays hidden.
- **Verify objects in Go.**
  ADR 0068 rejected a pack parser with delta resolution as far larger than the risk.

## Consequences

- An operator can confirm a repair, and can find the damage ADR 0068 accepts while the replaced packs are still in the bucket.
- A pack that exploits `git` when it is parsed can also make the check report no damage.
  The check finds damage by an exploit elsewhere in `git`, and damage by a pack that no longer works against the pod's `git`.
- Such a pack runs in the sandbox with access to its own repository's copy, so it reaches less than during a push.
- The check relies on git writing the same index for the same pack in every version.
  `git index-pack --verify` relies on the same.
  A test compares the indexes with the git that the image pins, so an upgrade that changes the format fails it.
- `gitexec.Run` drops stderr when git exits 0, so it gains a way to return it.
- The parameter, the fields and the method are additions, so nothing breaks.
  No bucket format changes.
- The implementation updates Spec 13, sections 12 and 14, Spec 8, section 4.3, `openapi.json`, `docs/architecture.md`, `docs/deployment.md`, T2.6 and T2.7 in `docs/threat-model.md`, and `docs/recovery.md`, which uses `--git` after a restore.
- Tests:
    - Each row of the table above, and a forged index beside an intact copy of the object.
    - An index that makes `git fsck` loop is a `Problem`, and the check ends.
    - A pack with the wrong SHA-384 is reported and no git command runs.
    - A git command that exits with an error, is killed or can't start, a `rev-list` that writes to stderr, and a full volume give `git_error` and no new problem.
    - More than 100 missing objects give 100 names and the total.
    - Control characters in git's output don't reach the report.
    - A second check at the same time gets 429, and verify without `git` still runs.
    - The run directory is gone after a success, a failure and a canceled request.
    - The CLI exits 1 when the server leaves out `git_checked`.
    - An index that git can't open gives `git_error`, never a missing object.
    - Under `e2e`, `margit admin verify --git` passes on a pushed and compacted repository.
