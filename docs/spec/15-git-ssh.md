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
The user signature proves control of a login key, independently of any signatures on Git commits.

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

## 4. Not specified yet

Starting the SSH listener in storage and running Git services are not specified yet.

## References

- [Spec 6, Names and repository creation](06-names.md).
- [ADR 0135](../adr/0135-ssh-login-grants.md).
- [ADR 0136](../adr/0136-ssh-git-sessions.md).
