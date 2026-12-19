# 0071. Git read paths and process groups

- Status: accepted
- Date: 2026-12-19
- Feature: none, storage audit findings [#642](https://github.com/KimNorgaard/margit/issues/642) and [#646](https://github.com/KimNorgaard/margit/issues/646)

## Context

[ADR 0049](0049-git-sandbox.md) gives `upload-pack` and both ref advertisements write access to the repository's cache directory, and [ADR 0054](0054-git-sandbox-revisions.md) gives every git command the hooks directory and, with Landlock ABI 9, `hook.sock`.
git 2.54 and 2.56 run a `hook.<name>` with `event = pre-receive` from the repository's own `config` during a push, with the push ID in its environment.
So a reader who gets code execution in `upload-pack` can write such a hook, and the next push on that pod commits the reader's ref updates with the pusher's rights (#642).
`reconcile` skips a repository whose snapshot hasn't changed, and the hourly cache check ([ADR 0061](0061-cache-checks.md)) ignores files the manifest doesn't name.
A `receive-pack` that calls `setsid` or `setpgid` escapes the process-group kill and can do the same to a later push (#646).

## Decision

This ADR replaces these parts of ADRs 0049 and 0054.
The rest of both stands.

| Replaced | By |
|---|---|
| ADR 0049, `upload-pack` and the advertisements get `Write` | They get `Read` |
| ADR 0049, the seccomp filter | The filter also returns `EPERM` for `setsid` and `setpgid` |
| ADR 0054, the `Runner.Hooks` row | `Runner.Hooks` stays, but `Command` passes `-hooks` only for the new access `gitexec.Push`, which also grants write access |

| Caller | Directory | Access |
|---|---|---|
| `smarthttp` `receive-pack` | The repository's cache directory | `Push` |
| `smarthttp` `upload-pack`, advertisements of both services | The repository's cache directory | `Read`, was `Write` |
| `smarthttp` `refsMoved` (`for-each-ref`), `storageapi`, `push` (`cat-file`, `rev-list`) | The repository's cache directory | `Read`, now without hooks |
| `compact` (`pack-objects`) | The compaction's work directory | `Write`, now without hooks |
| `serve` startup probe (`git --version`) | None | `NoAccess`, still with `-hooks`, so a node that can't apply the hooks rules refuses to start |

`upload-pack` and both advertisements wrote nothing to a read-only repository with git 2.54 and 2.56.1, over protocols v0 and v2.
The fetches covered full, `--depth`, `--deepen`, `--shallow-since`, `--shallow-exclude`, `--unshallow` and `--filter=blob:none`.
ADR 0049's note that `upload-pack` writes a `shallow_XXXXXX` file doesn't hold for these versions.

With `setsid` and `setpgid` failing, every process git starts stays in the process group that `Run` and `Cancel` kill.
git calls `setsid` to detach `gc --auto`, `maintenance` and `daemon`.
The cache's `config` sets `gc.auto=0` and `maintenance.auto=false`, so `receive-pack`'s `gc --auto` exits before it detaches (unverified against git's source).
The tests below run every command margit uses under the filter.

## Alternatives

- **Rewrite or compare `config` before every push.**
  It leaves the reader's write access to packs, loose objects and loose refs, and an escaped process can still write after the check.
- **Hash every cached file and reject unknown files at every lock.**
  It reads the whole repository on every request.
- **Run git in its own PID namespace or cgroup and kill that.**
  A PID namespace needs `CAP_SYS_ADMIN` or a user namespace, which ADR 0049 rules out.
  A pod's cgroup filesystem is read-only unless the runtime delegates it.

## Consequences

- Only `receive-pack` can change the cache.
  With Landlock ABI 9 only `receive-pack` can connect to `hook.sock`.
  Below ABI 9 any git can still connect, and the hook server refuses a call without the push ID (T2.3).
- After a push, `Cache.Write` clears `objects/` except `objects/pack`, and the next reconcile rewrites `config`, `HEAD` and `packed-refs` by rename and prunes unknown files.
  A change that `receive-pack` makes to a pack the manifest names survives until the cache check finds it, up to an hour plus one pass.
  That stays inside what [ADR 0068](0068-compromised-git-during-a-push.md) accepts for a pusher, and [#652](https://github.com/KimNorgaard/margit/issues/652) stays open.
- Below Landlock ABI 6, a compromised `receive-pack` can pass a file descriptor over an abstract Unix socket to another compromised git, such as an `upload-pack` that a slow client keeps open, which can write the pack after the push's group is killed (unverified).
  It can't change `config`, because reconcile replaces that file.
- `streamBlob` in `storageapi` doesn't kill the group after git exits ([#673](https://github.com/KimNorgaard/margit/issues/673)).
  The implementation fixes it, so every caller kills the group as Spec 8 requires.
- A git version that needs to write during a fetch fails the fetch instead of writing.
  The image pins git, so a git upgrade runs the fetch tests below in the sandbox first.
- No format, protocol or flag changes, and nothing breaks for operators.
- Spec 8, section 4.3, states which commands may write and get the hooks, and that git can't leave its process group.
  T2.3, T2.6 and T2.7 in `docs/threat-model.md` and `docs/deployment.md` change to match.
- Tests:
    - `gitexec` checks that only `Push` and the probe add `-hooks`.
    - `smarthttp` checks, with a stand-in for the sandbox that records its arguments, that `upload-pack` and the advertisements get `-read` and no `-hooks`.
    - On Linux, a sandboxed process under `-read` fails to write the repository's `config`, and `setsid` and `setpgid` fail with `EPERM`.
    - `smarthttp` clone, shallow clone and push tests, `storageapi` tests and compaction tests run in the sandbox in a Linux container and in CI.
