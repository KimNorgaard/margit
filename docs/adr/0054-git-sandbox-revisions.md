# 0054. Git sandbox revisions

- Status: accepted, the `Runner.Hooks` row superseded by [0071](0071-git-read-paths-and-process-groups.md)
- Date: 2026-12-14
- Feature: none, storage audit finding [#342](https://github.com/KimNorgaard/margit/issues/342)

## Context

[ADR 0049](0049-git-sandbox.md) runs every git process through `margit-store git-sandbox`.
Its implementation differs from the ADR in eight places, listed below.
A push needs `REFER` to rename the quarantine's pack, which Landlock ABI 1 lacks.
Debian's git 2.47 reads `/dev/urandom` for temporary file names, and on amd64 the dynamic linker lives in `/lib64`.
Pushes failed in a Linux 6.8 container without these two paths.
ADR 0049 names the hooks directory but not how the subcommand learns it, and its `O_NOFOLLOW` check misses a symlink in a directory above the file.

## Decision

This ADR replaces these parts of ADR 0049.
The rest of ADR 0049 stands.

| ADR 0049 | Replaced by |
|---|---|
| Landlock ABI 1, Linux 5.13 | ABI 2, Linux 5.19. The subcommand refuses an older ABI, because ABI 1 can't grant `REFER` |
| `/usr`, `/bin`, `/lib`, the `margit-store` executable | The same paths plus `/lib64`. A rule on a file, such as the executable, keeps only the rights Landlock allows on files, which drops `READ_DIR`. A path that doesn't exist gets no rule |
| No `/dev/urandom` rule | `/dev/urandom` gets `READ_FILE` |
| `<cache-dir>/.run/hooks`, with no way to pass it | `gitexec.Runner` gains a `Hooks` field, which `serve` sets to `hook.HooksDir()`. The Runner passes it as `-hooks <dir>`. Without `-hooks` the hooks directory and `hook.sock` get no rule |
| `LANDLOCK_SCOPE_SIGNAL` with ABI 6 | `LANDLOCK_SCOPE_SIGNAL` and `LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET` with ABI 6 |
| No rule for Unix socket connects | With ABI 9, `LANDLOCK_ACCESS_FS_RESOLVE_UNIX` is handled and granted only on `hook.sock`, the sibling of the `-hooks` directory |
| `O_NOFOLLOW` on files git wrote | `gitexec.Open(dir, name)` opens `name` through `os.Root`, so no path component may leave `dir`. It refuses with `gitexec.ErrNotRegular` anything but a regular file whose `Lstat` is the same inode, because `os.Root` follows a final symlink that stays inside. `O_NONBLOCK` keeps a FIFO from blocking the open |
| `RLIMIT_DATA` on every operating system | `RLIMIT_DATA` on Linux only. macOS refuses values below about 1 TiB for a Go process, so tests on macOS run without a memory limit |

The command line becomes:

```text
margit-store git-sandbox [-read <dir> | -write <dir>] [-hooks <dir>] -max-cpu <seconds> -max-memory <bytes> -- git <args>
```

## Alternatives

- **Keep ABI 1 and skip `REFER` on old kernels.**
  Every push fails on those kernels, and the startup probe would still pass.
- **Copy the quarantine's pack instead of renaming it.**
  `receive-pack` does the rename, so margit can't change it.
- **Grant `RESOLVE_UNIX` on `.run/`.**
  git would reach any socket later placed there.
  The rule on `hook.sock` costs no more.

## Consequences

- Linux 5.19 or later with Landlock in the kernel's LSM list is required, up from 5.13.
  Clusters on 5.13 to 5.18 refuse to start.
- git can read `/lib64` as well as `/usr`, `/bin` and `/lib`.
- On kernels without ABI 9, git can connect to any pathname Unix socket its UID can reach.
  Before ABI 6 it can also connect to abstract Unix sockets in the pod's network namespace.
  Which kernel release first has ABI 9 is unverified here.
- The `hook.sock` rule assumes `hook.Listen` puts the socket next to the hooks directory.
  Moving the socket breaks pushes on kernels with ABI 9.
- The ABI 6 and ABI 9 branches have not run on a kernel that has them.
  A bug there makes the startup probe fail, so pods on those kernels refuse to start until it is fixed.
- No format, protocol or spec changes.
  `-hooks` is a flag of the internal subcommand, not of `serve`.
- The code already implements this ADR, in [#406](https://github.com/KimNorgaard/margit/pull/406), [#413](https://github.com/KimNorgaard/margit/pull/413) and [#421](https://github.com/KimNorgaard/margit/pull/421).
  [deployment.md](../deployment.md#git-sandbox) and [threat-model.md](../threat-model.md) already state the 5.19 requirement and the socket gaps ([#424](https://github.com/KimNorgaard/margit/pull/424)).
- Tests:
    - `TestSandboxLayers` covers the paths and the denials on Linux in CI.
    - `TestOpen` covers symlinks, FIFOs, sockets, directories and escapes.
    - The hardened-container run of ADR 0049 used #421's code, which didn't yet include #406.
    - No test covers the ABI 1 refusal, because CI kernels have a newer ABI.
