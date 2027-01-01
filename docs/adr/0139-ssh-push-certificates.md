# 0139. SSH push certificates

- Status: proposed
- Date: 2027-01-01
- Feature: [Push certificates #38](https://github.com/KimNorgaard/margit/issues/38)
- Supersedes only the [0136 inspection cutoff](0136-ssh-git-sessions.md#commands) for detecting misplaced certificates after the first 10 MiB.

## Context

The [WAL](../concepts/storage.md#how-a-push-commits) records who authenticated a push, and `git push --signed` adds a signature on the ref changes.
In [trials](https://github.com/KimNorgaard/margit/issues/38), the receiver image lacked `ssh-keygen` and Git reported bad signatures that `internal/sshsig` could verify.
Git also writes a loose certificate blob in quarantine, outside the [accepted pack layout](../spec/08-git-http.md#62-the-pre-receive-callback-and-pre-commit-checks).

## Decision

### Advertisement

- `margit-store serve` enables certificates over Smart HTTP and SSH only with both new flags `-push-cert-seed-file` and `-push-cert-signatures`.
  Require a dedicated 48-byte random secret and a comma-separated subset of [0104 signature formats](0104-ssh-commit-signatures.md#algorithms).
  Reject incomplete settings, empty lists or elements, duplicates and unknown formats.
- Advertise only to authenticated humans with a checked account ID while storage can read and verify `auth/signer-keys` for the directory.
  Closed accounts or a missing or unavailable registry suppress the capability without stopping startup or unrelated operations ([0077](0077-storage-accounts.md)).
  On both transports add `push-cert=<nonce>` (unpadded base64url) to the first receive ref packet, including the empty repository's `capabilities^{}` sentinel, preserving any `version 1` prefix.
  SSH requires the exact 32 random bytes issued for that command, with no additional expiry.
- HTTP uses an unsigned 64-bit big-endian Unix time in seconds followed by HMAC-SHA-384 over `margit.v1.PushNonce`, NUL, repository ID, account ID (both 26 ASCII bytes) and those timestamp bytes.
  Keep the seed outside Git on every pod and use `Recreate` with identical settings, including for rotation.
- While spooling HTTP, verify the MAC with `hmac.Equal` and check freshness when the certificate envelope arrives through flush.
  Accept timestamps at most five minutes old or up to [`token.MaxSkew`](0028-login-state-skew.md) (one minute) ahead.
  A verifying pod one minute ahead leaves only four minutes.
  The five minutes include the client's pre-push hook, signing, pack preparation buffered by `git-remote-http` and waiting for a push slot.
  Expiry returns HTTP 400 and SSH still has its five-minute idle limit under 0136.
  At the allowed skew, a replay by the same account with matching old ref values can arrive up to six minutes after issue.
  The freshness decision stands through pack upload and retries, so the commit can land later.

### Transport and admission

- New `internal/transport/pushcert` shares pkt-line handling between `smarthttp` and `gitssh`.
  Use the [HTTP spool](../spec/08-git-http.md#61-spooling-and-receive-pack-configuration) and [SSH command prefix](../spec/15-git-ssh.md#4-git-streams).
  Keep unsigned pushes, empty probes, Git's pack stream, atomic checks, locks, deadlines and failure handling unchanged.
- After optional shallow lines, accept one `push-cert` packet with ordinary capabilities, `certificate version 0.1`, `pusher`, optional `pushee`, one `nonce`, blank line, updates, one SSH signature, `push-cert-end` and flush.
  Require one LF-terminated line per certificate packet and at least one update with SHA-1 object IDs (40 lowercase hex digits).
  Reject extra headers, push options, embedded NULs in the certificate and mixed commands.
  Limit signed requests through flush to 10 MiB and update lines to the hook's 8 MiB.
- Translate only that envelope to ordinary command packets with the same capabilities on the first update.
  Refuse disabled or unsolicited certificates.
  Never treat a presented certificate as unsigned, even during an outage.
  Before the hook, reject certificate errors with HTTP 400 or a nonzero SSH exit, preserving existing transport errors including HTTP 413.
  Guard ordinary commands through flush for stray `push-cert` even beyond the atomic inspection limit, one packet at a time.
- Keep the exact certificate in storage memory without passing it to Git or running a user verifier.
  In `internal/usecases/push`, after admission and before upload or dropping no-op deletes, match all signed update lines byte for byte against the one-shot `pre-receive` input.
  Extend `internal/sshsig` to return the verified format for the exact bytes preceding the armor in namespace `git`.
  Require that format on the push list and verify both halves of a composite without fallback.
  Ignore `pusher`, `pushee` and hook environment claims for identity and destination.
- On every [commit attempt](0043-disjoint-cas-retry.md), check afresh that the authenticated human account is active and still owns the registered signing key.
  Use [0134](0134-required-ssh-signatures.md)'s confirmed directory read between matching signer registry versions, four shared slots and 10-second bound within existing deadlines.
  A later removal or suspension can let that attempt finish.
  On the first attempt, refuse missing evidence and other certificate failures in the hook with `margit: push certificate refused`.
  A failed recheck remains a conflict under [0043](0043-disjoint-cas-retry.md).
  Keep certificates, URLs, nonces and secrets out of logs.

## Alternatives

- Git's [shared nonce seed and slop](../prior-art.md#smaller-gotchas-from-zabaca) depend on repository paths, while SSH uses private command directories.
- At implementation, independent verification replaces the [planned hook status checks](../planned-design.md#attestation), which depend on Git's verifier and still need account binding.

## Consequences

- Add optional `Push.certificate` (field 4) only to non-merge WAL entries with `actor_account_id`.
  Validate and store only the 32-byte SHA-256 key fingerprint and actual signature format alongside the actor.
  The WAL attests only to storage's verdict and exposes no certificate fields through the API.
  Discarding the certificate keeps private URLs out of history and prevents independent verification of intent after the push.
- Deploy release N readers everywhere before N+1 can advertise or write certificates ([0003](0003-versioning.md)).
  The change is additive and off by default.
  No new branch rule or change to SSH login, approvals, CAS resends or history replay.
- [Initialize the registry and register signing keys](../how-to/authentication.md#ssh-commit-signing-keys) before enabling the advertisement.
  Clients with `push.gpgSign=if-asked` then sign automatically, so an expired nonce or an unsupported or unregistered key can break a previously unsigned push.
  Without the advertisement, `if-asked` permits an unsigned push, so use `git push --signed` to require signing.
  Use `git push --no-signed` to push unsigned explicitly.
- Test stock Git across HTTP pods and over SSH, including empty repositories, atomic multi-ref pushes, deletes, nonce mismatch, retries, revocation, every supported format and composite failure without fallback.
  Cover v0 and v1, `if-asked`, `--no-signed` and outages on both transports.
  Test HTTP timing boundaries with slow pre-push hooks, signing, pack preparation, slot waits and long uploads.
  Fuzz framing and test mixed releases, signature tampering, mismatched hook input and the sandbox.
  Cross-pod verification and translation remain unverified, and #38 defers `ssh-mldsa87-p384`.
