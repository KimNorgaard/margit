# 0049. Git sandbox

- Status: accepted, the Landlock ABI, the path table, the hooks path, the socket scopes, the `O_NOFOLLOW` open and `RLIMIT_DATA` on other operating systems superseded by [0054](0054-git-sandbox-revisions.md), the access of `upload-pack` and the advertisements and the seccomp filter superseded by [0071](0071-git-read-paths-and-process-groups.md)
- Date: 2026-12-14
- Feature: none, storage audit finding [#342](https://github.com/KimNorgaard/margit/issues/342)

## Context

margit runs `git upload-pack`, `git receive-pack`, `pack-objects`, `cat-file` and `rev-list` on attacker-controlled packs and requests ([architecture](../architecture.md#storage)).
git runs as the server's UID 65532.
A bug in `git` that gives code execution can therefore read the key files under `-signing-key-dir` and `-token-key-dir`, `/proc/<server pid>/environ` with static store credentials, the workload identity token file, every repository's cache and the push spool in `<cache-dir>/.run/` (threat T2.6 in [threat-model.md](../threat-model.md)).
It can also reach the cloud metadata server and the object store over the network.
No git process has a CPU, memory or file descriptor limit, and a client that reads slowly keeps `upload-pack` and the repository's shared lock alive with no limit (T2.7).
The pod's `securityContext` drops every capability and sets `no_new_privs` ([deployment.md](../deployment.md#security-context)), so the server can't switch git to another UID.

## Decision

Every git process starts through a new subcommand, `margit-store git-sandbox`.
The subcommand restricts itself and then replaces itself with git by `execve`, so git and every process git starts inherit the restrictions.

```text
margit-store git-sandbox [-read <dir> | -write <dir>] -max-cpu <seconds> -max-memory <bytes> -- git <args>
```

`gitexec.Command` builds this command line.
It gains a parameter that names the repository directory and whether git may write it.

| Caller | Directory | Access |
|---|---|---|
| `smarthttp` (`upload-pack`, `receive-pack`) | The repository's cache directory | Write |
| `storageapi` | The repository's cache directory | Read |
| `push` (`cat-file`, `rev-list` on the quarantine) | The repository's cache directory | Read |
| `compact` (`pack-objects`) | The compaction's work directory | Write |
| `compact` (`show-index`) | None | None |

On Linux the subcommand applies three layers in this order and exits with an error, without running git, when any step fails.
`no_new_privs`, the seccomp filter and the Landlock domain apply to the calling thread only.
The subcommand calls `runtime.LockOSThread` first and calls `execve` from the same thread.

1. **rlimits.**
    - `RLIMIT_CPU` from `-git-max-cpu`, default 1 hour.
    - `RLIMIT_DATA` from `-git-max-memory`, default 4 GiB. Since Linux 4.7 it counts private writable mappings, so git's read-only pack mmaps don't count. `RLIMIT_AS` counts them and would fail large fetches.
    - `RLIMIT_NOFILE` 4096, a constant.
    - No `RLIMIT_NPROC`, because it counts every process and thread of the UID, including the server's. The pod's pids limit bounds processes.

   Each git process gets its own limits, so `upload-pack` and its `pack-objects` each get `-git-max-memory`.
   The limits stop an honest git that a hostile pack drives into a loop or a large allocation.
   They don't bound a compromised git, which can fork or use shared mappings that `RLIMIT_DATA` doesn't count.
   The pod's memory limit bounds that case.
1. **seccomp.**
   The subcommand sets `no_new_privs` and installs a filter built with `golang.org/x/sys/unix`.
   It kills the process on an architecture other than the binary's own (amd64 or arm64), and on amd64 on a syscall number with the x32 bit set.
   It returns `EPERM` for `socket()` with a family other than `AF_UNIX`, and for `io_uring_setup`.
   git never opens a network socket in these commands, and the `pre-receive` hook needs only the Unix socket.
1. **Landlock.**
   The ruleset handles every filesystem right the kernel's ABI knows (version 1 needs Linux 5.13) and allows these paths:

   | Path | Rights |
   |---|---|
   | `/usr`, `/bin`, `/lib`, the `margit-store` executable | `EXECUTE`, `READ_FILE`, `READ_DIR` |
   | `/dev/null` | `READ_FILE`, `WRITE_FILE` |
   | `<cache-dir>/.run/hooks` | `EXECUTE`, `READ_FILE`, `READ_DIR` |
   | `-read` | `READ_FILE`, `READ_DIR` |
   | `-write` | `READ_FILE`, `READ_DIR`, `WRITE_FILE`, `MAKE_REG`, `MAKE_DIR`, `REMOVE_FILE`, `REMOVE_DIR`, `REFER`, `TRUNCATE` |

   `REFER` lets git rename the quarantine's pack into `objects/pack` after `pre-receive`.
   git gets no right to make symlinks, FIFOs, sockets or device files.
   The `pre-receive` hook runs the path `os.Executable` returns, so that path is allowed even outside `/usr`.

   Everything else is denied, including the key directories, other repositories, the push spool, `/etc` and `/proc`.
   A Landlock domain also denies ptrace-mode access, such as reading `/proc/<pid>/environ`, to processes outside it.
   With ABI 6 (Linux 6.12) the ruleset also sets `LANDLOCK_SCOPE_SIGNAL`, so git can't signal the server.

The server opens files that git wrote, such as the quarantine's pack and the output of `pack-objects`, as untrusted.
It opens them with `O_NOFOLLOW` and refuses anything but a regular file.
`compact` refuses a `pack-objects` hash that isn't lowercase hex.

`margit-store` adds `golang.org/x/sys` as a direct dependency.
It is already an indirect one.

`serve` runs the subcommand once at startup with `git --version`, as it already probes the hooks directory.
A pod that can't apply every layer refuses to start and logs the failing step.
No flag turns the sandbox off.
On other operating systems the subcommand applies only the rlimits, so tests run on macOS.
Releases build `margit-store` for Linux only.

A client that stops reading is handled by the stall deadlines of ADR 0050 ([#390](https://github.com/KimNorgaard/margit/pull/390)), which cancel git's context on a failed write.
This ADR adds no total time limit, because a large clone can take long while it makes progress.

## Alternatives

- **A separate UID for git.**
  The server needs `CAP_SETUID` and `CAP_SETGID` for it.
  Kubernetes doesn't give added capabilities to a non-root container, and `no_new_privs` ignores file capabilities, so the server would have to run as root.
- **A user namespace per git process.**
  Docker's default seccomp profile denies `CLONE_NEWUSER` without `CAP_SYS_ADMIN`.
  containerd's `RuntimeDefault` is unverified.
- **git in a second container of the pod.**
  Separate mount and PID namespaces keep the key files and the server's `/proc` out of reach without kernel features.
  It needs an RPC that streams stdin and stdout, kills process groups and shares the cache volume, which Gitaly implements as a separate service.
  This is the upgrade path if Landlock proves too weak.
- **cgroup v2 limits per git process.**
  A pod's cgroup filesystem is read-only unless the runtime delegates it.
- **Landlock network rules instead of seccomp.**
  They need ABI 4 (Linux 6.7) and cover TCP only.
- **The `go-landlock` library.**
  The rules above take about 80 lines with `x/sys/unix`, which the module already needs.

## Consequences

- Linux 5.13 or later with Landlock in the kernel's LSM list is required.
  Docker 28.4 with its default seccomp profile, `--cap-drop ALL` and `no-new-privileges` on Linux 6.8 allowed Landlock ABI 4.
  That containerd's `RuntimeDefault` profile allows the three Landlock syscalls is unverified.
- What git can still do after the change:
    - Write its own repository's cache.
      Reconcile checks only that a cached pack exists, so a reader with code execution in `upload-pack` can change a pack this pod serves to that repository's readers until eviction or restart.
      `upload-pack` keeps write access because git writes a temporary `shallow_XXXXXX` file in `GIT_DIR` for shallow fetches (unverified).
    - Hold its repository's lock while its own client stays connected, by not writing.
      No total time limit applies.
    - Connect to `hook.sock`.
      A call needs the random push ID (T2.3).
    - Signal the server on kernels before 6.12.
    - Read anything mounted under `/usr`, `/bin` or `/lib`.
      The deployment guide says to mount keys elsewhere.
- Each git command costs one more `execve` and Go runtime start.
- No format, protocol or spec changes.
  New `serve` flags `-git-max-cpu` and `-git-max-memory`.
  The change is breaking for clusters on kernels without Landlock.
- The implementation updates [architecture.md](../architecture.md#storage), T2.6 and T2.7 in [threat-model.md](../threat-model.md) and [deployment.md](../deployment.md#security-context).
- Tests:
    - Unit tests for each layer on Linux in CI.
      A sandboxed process fails to read a file outside its directory, to write under `-read`, to make a symlink under `-write`, to open an `AF_INET` socket, and to read its parent's `/proc/<pid>/environ`.
    - Tests that the server refuses a symlink in place of a quarantine pack, and a `pack-objects` hash with a `/`.
    - A test that `-git-max-memory` and `-git-max-cpu` reach the rlimits, and that the startup probe refuses to start when a layer fails.
    - Push, clone, shallow clone, compaction and Storage API reads in the hardened container from [deployment.md](../deployment.md#security-context).
