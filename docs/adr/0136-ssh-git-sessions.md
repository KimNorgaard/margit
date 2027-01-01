# 0136. Git sessions over SSH

- Status: accepted, the 10 MiB inspection cutoff in "Commands", only for detecting misplaced push certificates, superseded by [0139](0139-ssh-push-certificates.md)
- Date: 2026-12-31
- Feature: [SSH transport #45](https://github.com/KimNorgaard/margit/issues/45)

## Context

[0135](0135-ssh-login-grants.md) decides who may use a login key and for how long.
[Git over SSH](https://git-scm.com/docs/gitprotocol-pack) keeps one process from advertisement through negotiation and transfer.
Waiting for the whole push before starting git as [HTTP](../spec/08-git-http.md#61-spooling-and-receive-pack-configuration) does would leave both ends waiting.

## Decision

### Listener and keys

- New `internal/transport/gitssh` uses [golang.org/x/crypto/ssh](https://pkg.go.dev/golang.org/x/crypto/ssh) in `margit-store serve`.
  SSH is off by default.
  Require the [login page](0135-ssh-login-grants.md#storage-page), `-ssh-listen`, `-ssh-host-key` and `-ssh-user-signatures` together.
  Refuse incomplete or invalid settings.
- Mount the same dedicated Ed25519 OpenSSH host key from a Secret on every pod.
  Operators distribute its fingerprint independently and update client pins before rotation.
  Keep the library's secure transport defaults.
- Require public key authentication as `git`.
  The mandatory comma-separated signature list allows only `ssh-ed25519`, `rsa-sha2-256`, `rsa-sha2-512` and `ssh-mldsa44-ed25519`.
  Reject unavailable entries, certificates, SHA-1 and RSA sizes other than 3072 and 4096 bits.
  Enforce the list on `PublicKeyAuthAlgorithms` and the verified session signature format.
  Registration requires an enabled key type and accepts either RSA SHA-2 proof when RSA is enabled.
  Both halves of a composite must verify, with no classical fallback under a composite-only list.
- `PublicKeyCallback` checks user and key type and size without looking up the key.
  Only `VerifiedPublicKeyCallback` authenticates against the registry through the new [`authn.SSHAuthenticator`](0020-authn-authz-admission.md#authn).
  Repeat [0135's checks](0135-ssh-login-grants.md#repository-access) on every command.
- Allow 64 connections per pod including at most eight handshakes, six authentication attempts and 30 seconds per handshake.
  Keep the library's 256 KiB packet limit before key parsing.
  Close excess connections and those waiting 120 seconds for a command.

### Commands

- Accept one active `session` channel per connection and one `exec` per channel.
  Accept only `git-upload-pack 'org/repo'` and `git-receive-pack 'org/repo'`, with optional leading slash inside the quotes and optional `.git`.
  Validate both names as HTTP does.
  Never start a shell or accept forwarding.
  Pass only one optional `GIT_PROTOCOL` of `version=0`, `version=1` or [`version=2`](https://git-scm.com/docs/gitprotocol-v2) before exec.
- The parsed command selects both git and [authorization](../spec/08-git-http.md#3-authorization), `Read` for upload and `Write` for receive.
  Authorize before revealing lookup failures, then recheck the snapshot git will advertise.
  Keep [repository-wide reads](0027-protocol-v2-wants.md).
- Give each command a private `cache.Cache` under `<cache-dir>/.run` with the pod's store and WAL guard.
  Use its `Read` or `Write` lock without linking files to the shared cache.
  Limit SSH fetch directories separately to `-max-reads` per pod, taking a [shared read slot](0050-read-and-request-limits.md#read-slots) inside `cache.Read` only while git runs.
  Pushes take the [shared repository turn and push slot](0030-push-concurrency-limit.md#the-limit) before reconciliation through cleanup.
  Allow 30 seconds for each fetch wait and 30 seconds total for the turn and push slot.
- Run stock stateful `upload-pack` or `receive-pack` through [gitexec](0071-git-read-paths-and-process-groups.md), with HTTP's access modes, limits and hook settings and without `--stateless-rpc`.
  Stream client input and fetch output with bounded buffers and reserve stdout for Git bytes.
  Feed git at most 10 MiB per fetch and 2 GiB per push, failing on excess input.
  Inspect the receive command pkt-lines as they pass, before git consumes them, using [HTTP's atomic check](../spec/08-git-http.md#62-the-pre-receive-callback-and-pre-commit-checks) and its 10 MiB cutoff.
- In the one-shot `pre-receive` callback reread the guarded manifest before `push.Commit`.
  Refuse without publishing if unavailable or its object version differs from the advertised snapshot, even for disjoint changes.
  Otherwise keep the principal, checked account ID, admission, ref checks and private cache's `AddPacks`.
  Later races follow the existing [CAS retries](0043-disjoint-cas-retry.md) and [WAL outcomes](../spec/05-wal.md#6-outcomes-reported-to-the-caller).
- Stream the receive advertisement through its first flush packet.
  Drain the rest of stdout concurrently without waiting for client EOF, buffering at most 10 MiB and discarding excess.
  Send the report, including policy refusals, only after git exits 0 and any callback finishes.
  If git received commands but skipped the hook, first verify that the local refs still match the snapshot.
  On overflow, git failure or a failed ref comparison discard the whole report and return nonzero exit status.
  Never acknowledge a change before CAS.
- After advertising begins, allow five minutes of silence while blocked reading channel input, including the client's `pre-push` hook.
  Reset on Git bytes in either direction and disarm on input EOF or entry to `pre-receive`, before any commit work.
  Give each channel write of at most 64 KiB [60 seconds to complete](0069-slow-readers-under-the-stall-deadline.md).
  On timeout or disconnect close the connection, cancel git and wait for its process group and hook before deleting the directory.
  On shutdown refuse new connections and commands, keep the hook available and drain active commands alongside HTTP within the pod's termination grace period.

## Alternatives

- A shared cache lock lets a slow upload delay every reader of that repository.
- Translating SSH to HTTP would require margit to split [Git negotiation](../principles.md#follow-git-and-common-practice) into requests.

## Consequences

- The listener is additive and changes no bucket format.
  At implementation replace the shared cache and unchanged push assumptions in [Spec 8](../spec/08-git-http.md#9-not-specified-yet), [Spec 1](../spec/01-overview.md#7-not-specified-yet) and [planned design](../planned-design.md#ssh-transport).
  Each command downloads a cold copy outside [the eviction budget](0037-cache-eviction.md#budget).
  Budget for an extra copy of the largest repository per read and push slot.
  Actual disk use and download costs are unverified.
- An SSH push holds its repository turn and a push slot during client preparation.
  Stateful fetch negotiation holds a read slot while waiting for the client.
  SSH alone can occupy every push or read slot on the pod, so HTTP pushes, fetches and Storage API reads can time out even for unrelated repositories.
  Silent work beyond the input limit and slow readers can lose the connection.
  A lost reply can hide a durable commit.
- [The IETF draft](https://datatracker.ietf.org/doc/draft-ietf-sshm-composite-sigs/) also names `ssh-mldsa87-p384`.
  Go 1.27 with `x/crypto` v0.62.0 lacks it, so reject it in configuration.
  Keep #45 open until maintained library and client support allow testing both composites.
  Interoperability with live clients is unverified.
  Recheck the draft and record interoperable versions at implementation.
- Exercise [the SSH lessons](../prior-art.md#lessons-for-ssh-transport) with real clients across pods, including clone, fetch, pull, push, both RSA sizes, invalid composite halves and revoked keys on open connections.
  Test host pins, v2, concurrent HTTP, stalls, atomic pushes, disconnects around CAS and shutdown.
  Check long hooks, visible policy refusals, a missing hook and report overflow.
  Commit to another branch of the same repository on another pod and [fold](../spec/05-wal.md#82-fold-age) during an upload and check refusal before publication.
