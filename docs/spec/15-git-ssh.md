# 15. Git over SSH

- Status: draft
- Updated: 2027-01-01

## Abstract

This document specifies the SSH session that carries a Git service request.
A connection proves possession of a login key once.
Every command on that connection needs a fresh grant check.

## 1. Connections

A slow handshake consumes a slot before the server knows who connected.
The SSH packet limit is 256 KiB, including before the server parses a client key.

- A server MUST close excess connections above 64 connections or eight concurrent handshakes per pod.
- A server MUST limit a handshake to 30 seconds and six authentication attempts.
- A server MUST close a connection waiting 120 seconds for its first or next command.

An unsigned public key query asks whether the client should sign.
It does not authenticate the client.

## 2. Authentication

The host key identifies storage.
The user signature proves control of a login key, independently of signatures on Git commits or pushes.

- A server MUST require an Ed25519 host key and a nonempty list of distinct supported user signature formats from the table below.
- A server MUST require public key authentication as `git`, refuse certificates and check the actual signature format against the list.
- A server MUST verify the entire session signature before looking up the key by its public key type and SHA-256 fingerprint of the canonical SSH wire encoding.

| Public key type | Session signature | Restriction |
| --- | --- | --- |
| `ssh-ed25519` | `ssh-ed25519` | Ed25519 |
| `ssh-rsa` | `rsa-sha2-256` or `rsa-sha2-512` | 3,072 or 4,096 bits |
| `ssh-mldsa44-ed25519` | `ssh-mldsa44-ed25519` | Both signatures verify |

The server checks the key at authentication and again before each command.
A renewal can change the scopes of the next command and a revocation can prevent it altogether.

- The server MUST refuse a command unless the fresh check succeeds for the same human account, and MUST pass the current principal, token ID, scopes and checked account ID to the Git service.

## 3. Commands

A client opens a `session` channel and sends an `exec` request.
The server parses the following literal forms without a shell.
A single leading slash inside the quotes and a single trailing `.git` are optional.
The names follow [Spec 6, Names and repository creation](06-names.md), section 2.

| Command | Repository action |
| --- | --- |
| `git-upload-pack 'org/repo'` | `Read` |
| `git-receive-pack 'org/repo'` | `Write` |

- A server MUST accept at most one active session channel per connection and one command per channel, and refuse forwarding, shell requests and commands outside the table.
- A server MUST accept only one optional environment setting before execution, `GIT_PROTOCOL` equal to `version=0`, `version=1` or `version=2`.

An input EOF lets the service finish its reply.
A channel close interrupts it.
A client that stops granting SSH window credit can stall output even while the socket is writable.

- A server MUST reserve standard output for Git bytes and return a nonzero exit status on service failure if the channel remains available.
- A server MUST split output into writes of at most 64 KiB and cancel the connection if a write takes 60 seconds.
- A server MUST cancel the command on disconnect and wait for it to finish before releasing the connection slot.
- On shutdown the server MUST refuse new connections and commands and let running commands finish until forced to close.

Closing the socket with unread window updates can discard the end of a reply.
During shutdown the server waits up to 120 seconds for the client to acknowledge the channel close unless forced to stop sooner.

## 4. Git streams

One Git process advertises refs and handles the transfer over the same channel.
The server streams fetch output as Git writes it.
A client can keep the input open while it waits for the result.

- The server MUST feed Git at most 10 MiB per fetch and 2 GiB per push and fail the command on excess input.
- Once advertising begins, the server MUST close the connection after five minutes of silence while blocked reading channel input.
  Git bytes in either direction restart the interval.
  Input EOF or entry to the pre-receive hook ends this deadline, so it cannot interrupt a commit.

For a push, the server needs the client's atomic capability before the hook can run.
It also needs to withhold Git's report until it can check the result.

- The stream MUST limit atomic capability inspection to the first 10 MiB of push input and make the result available to the hook before passing the first byte to Git.
  The stream replays the inspected commands and checks for misplaced certificates one packet at a time through flush even after the cutoff.
- Signed pushes MUST use the advertisement, framing, translation and hook checks in [Spec 8, Git over HTTP](08-git-http.md#611-push-certificates), with a nonce of 32 fresh random bytes in unpadded base64url unique to this command.
  SSH requires an exact match and has no separate nonce expiry.
  A certificate framing or nonce error fails the command before the hook and returns a nonzero exit status (Section 3).
- The server MUST stream the receive advertisement through its first flush packet and drain the remaining output concurrently without waiting for input EOF.
  A sequence of four zeroes inside a pkt-line does not end the advertisement.
- The server MUST withhold the report until Git exits successfully and discard it if Git fails, the advertisement lacks a flush or the report exceeds 10 MiB.
  On overflow the server continues draining the output and fails the command.

## 5. Repository access

An SSH client can wait between the advertisement and the transfer.
A private cache lets the server hold the advertised snapshot throughout that wait without blocking readers of the shared cache.

- The server MUST authorize the action in Section 3 before revealing a lookup failure and again on the snapshot Git will advertise.
  A failed lookup counts as private, and reads cover the entire repository ([Spec 8, Git over HTTP](08-git-http.md), Sections 3 and 5).
- Each command MUST use a separate directory under `<cache-dir>/.run`, reconcile through the pod's manifest guard and remove the directory after Git and the hook finish.
  The directory shares no files with the pod's cache.
- Fetches MUST limit private directories to the pod's read slot count and take a shared read slot only to run Git, with up to 30 seconds for each wait.
  Reconciliation precedes the read slot wait.
- A push MUST take the same repository turn and push slot as HTTP before reconciliation, wait at most 30 seconds in total and hold both through cleanup.

The server runs the service in the Git sandbox with the access mode of the corresponding HTTP transfer.
It passes the negotiated `GIT_PROTOCOL` when present.
One process serves the whole command, so the server omits `--stateless-rpc`.

## 6. Pushes

The server uses the receive-pack settings, atomic capability check and one-shot pre-receive callback of [Spec 8, Section 6](08-git-http.md#6-push).
Another pod can publish while the client prepares its pack.

- At hook entry the server MUST reread the guarded manifest and refuse without publishing if the read fails or the object version differs from the advertised version.
  Even a change to an unrelated ref invalidates that advertisement.
- Otherwise the server MUST run the same admission, ref checks and commit protocol as HTTP with the command's principal and checked account ID.
  A later race can still qualify for a [disjoint retry](05-wal.md#61-retrying-on-the-newer-manifest), which adds any needed packs to the private cache.
- The server MUST wait for the hook before sending the report, including on a refusal.
- If Git received commands but skipped the hook, the server MUST discard the report and fail the command unless the local refs still match the advertised snapshot.

The underlying error logging described in [Spec 8, Section 7](08-git-http.md#7-outcomes-a-client-sees) applies to HTTP.
Git diagnostics can include client input and backend errors can contain credentials.
When the SSH handler logs a command failure, it records the failed step, the repository ID when known and a safe cause such as Git's exit status.
Unrecognized causes appear as `internal error`.

The signed entry identifies the account, subject and login grant.
Its `request_id` is empty because that field identifies an HTTP request ([Spec 11, Audit log](11-audit-log.md#2-actors)).
Losing the reply after publication leaves the push committed.
The client can fetch to check the refs.

## 7. Startup and shutdown

SSH and the [login key page](09-auth.md#814-ssh-login-key-page) are off by default.
The four settings are `-ssh-listen`, `-ssh-host-key`, `-ssh-user-signatures` and `-ssh-login-forge-url`.

- Setting any of these flags MUST require all four, OIDC and an account directory pin at startup.
- Storage MUST require an HTTPS origin for `-public-url` and either `none` or an HTTPS origin with a different hostname for `-ssh-login-forge-url`.
  The comparison ignores ports and a final dot because cookies can cross those boundaries.
- The host key file MUST contain a single unencrypted Ed25519 OpenSSH private key and fit in 16 KiB.

The operator shares one dedicated host key across pods and distributes the public key independently.
The value `none` asserts that there is no forge.
Storage rejects it with a forge OIDC client, review origin, forge clients file or reviewer secret.
It binds the SSH address before reporting readiness.
If account settings disagree with the pin, storage closes SSH along with other human access.

- Until the first verified registry epoch, the pod MUST close incoming SSH connections before the handshake without delaying HTTP readiness.
- After a transient failure the pod MUST retry the initial registry read in the background no more than once a minute.

[Spec 3, Bucket layout](03-bucket-layout.md#411-ssh-login-keys) defines the failures that disable the registry until restart after repair.
A disabled reader stops SSH and its pages independently of HTTP Git.
On SIGTERM storage drains SSH commands alongside HTTP under Section 3 and keeps the pre-receive hook available until both finish.
If the HTTP listener fails outside shutdown, storage allows one minute for SSH commands to finish, then cancels remaining sessions.
It still waits for Git and the hooks to finish before cleanup.

## References

- [Spec 6, Names and repository creation](06-names.md).
- [Spec 9, Authentication and authorization](09-auth.md).
- [ADR 0135](../adr/0135-ssh-login-grants.md).
- [ADR 0136](../adr/0136-ssh-git-sessions.md).
