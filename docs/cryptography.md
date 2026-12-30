# Cryptography

Status: draft, part of the [storage audit](storage-audit.md#deployer-artifacts).
Checked against the code at commit `1c53688`, built with Go 1.27.5.

This document lists the algorithms margit uses, the keys behind them and the module that implements each one.
It is for deployers who authorize margit and for the audit's [cryptography review](storage-audit.md#integrity-against-a-bucket-attacker).
The [threat model](threat-model.md) says what each mechanism protects against.

## Scope

In scope are `margit-store`, the `git` in its container image and the `margit` CLI.
Out of scope are TLS at the ingress, encryption in the object store, the identity provider's own keys and the signing of margit's releases ([ADR 0015](adr/0015-release-pipeline.md)).

margit encrypts nothing itself.
It relies on TLS in transit and on the object store and the cache volume at rest.

## Algorithms

### Signatures and MACs

| Use | Algorithm | Code |
|---|---|---|
| WAL entries, audit events, endorsements, the account directory and the signer keys | ML-DSA-87 and ECDSA P-384 with SHA-384, and both must verify ([Spec 7](spec/07-signatures.md)) | `internal/signing` |
| Signatures of commits and tags, and proofs that a person holds an SSH signer key, verified only ([ADR 0104](adr/0104-ssh-commit-signatures.md)) | Ed25519, ECDSA with P-256, P-384 and P-521, RSA PKCS #1 v1.5 with 2048 to 8192 bits and SHA-256 or SHA-512, Ed25519 and ECDSA P-256 on a hardware key, and ML-DSA-44 with Ed25519, where both must verify. The signed text is hashed with SHA-256 or SHA-512. | `internal/sshsig`, with `golang.org/x/crypto/ssh` |
| Access tokens | HMAC-SHA-384 ([Spec 9](spec/09-auth.md)) | `internal/authn/token/token.go` |
| Browser login cookie, also for a sign-in for an approval, and for a merge, which no release can turn on yet ([Spec 9](spec/09-auth.md#74-browser-login-and-loginstate-cookie)) | HMAC-SHA-384 with the token key | `internal/authn/token/login.go` |
| Browser session records ([Spec 4](spec/04-formats.md#58-browsersession)) | HMAC-SHA-384 with the token key | `internal/authn/token/session.go` |
| Review observations, only for repositories with review enabled, which no release can do yet ([Spec 4](spec/04-formats.md#357-observations)) | HMAC-SHA-384 with the token key | `internal/authn/token/observation.go` |
| Approval confirmation cookie, only with `-review-forge-url` ([Spec 9](spec/09-auth.md#appendix-a-reviewconfirmation)) | HMAC-SHA-384 with the token key | `internal/authn/token/confirmation.go` |
| Merge tickets, which no release can turn on yet ([Spec 9](spec/09-auth.md#appendix-b-mergeticket)) | HMAC-SHA-384 with the token key | `internal/authn/token/mergeticket.go` |
| Merge confirmation cookie, which no release can turn on yet ([Spec 9](spec/09-auth.md#appendix-c-mergeconfirmation)) | HMAC-SHA-384 with the token key | `internal/authn/token/mergeconfirmation.go` |
| Webhook deliveries | HMAC-SHA-256 ([Spec 10](spec/10-webhooks.md)) | `internal/eventbridge/event.go` |
| ID tokens, verified only | RS256, RS384, RS512, PS256, PS384, PS512, ES384 and ES512. `-oidc-algorithms` can add ES256 and EdDSA. | `internal/authn/oidc`, with go-oidc and go-jose |
| S3 requests | AWS Signature Version 4, which is HMAC-SHA-256 | AWS SDK |
| Google Cloud Storage requests | None, a bearer token over TLS. With a service account key file, RS256 signs the request for that token. | `golang.org/x/oauth2` |

- ML-DSA-87 signs with an empty context string and is randomized.
  ECDSA mixes the random source with the private key and the message, so a failed random source doesn't repeat a nonce.
- Each signed or MACed message of margit's own formats starts with a domain prefix: `margit.v1.Entry`, `margit.v1.AuditEvent`, `margit.v1.Endorsement`, `margit.v1.AccountDirectory`, `margit.v1.SignerKeys`, `margit.v1.AccessToken`, `margit.v1.LoginState`, `margit.v1.BrowserSession`, `margit.v1.ReviewObservation`, `margit.v1.ReviewConfirmation`, `margit.v1.MergeTicket` or `margit.v1.MergeConfirmation`, followed by a zero byte.
  A message of one kind therefore never verifies as another.
  Webhook MACs cover the body alone, because receivers expect GitHub's scheme.
- Token and cookie MACs are compared with `hmac.Equal`, and the login `state` with `subtle.ConstantTimeCompare`.
- An S3 `PUT` over HTTPS is sent with `UNSIGNED-PAYLOAD`, so TLS alone protects the body in transit.
  Over plain HTTP the signature covers the body's SHA-256.

### Hashes

| Use | Algorithm |
|---|---|
| Packs, indexes, WAL entries and checkpoints, checked when read | SHA-384 |
| Repository state that each WAL entry signs ([ADR 0052](adr/0052-signed-state-hash.md)) | SHA-384 |
| Review requests, which no server records yet ([Spec 13](spec/13-storage-api.md#17-review-request-digest)) | SHA-384 |
| Signing key IDs, token key IDs and endorsed message digests | SHA-384 |
| Fingerprints of SSH signer keys | SHA-256 |
| Webhook event IDs | SHA-256, truncated to a version 8 UUID |
| Issuer part of a human subject | SHA-256, truncated to 128 bits |
| PKCE challenge of the browser login | SHA-256 |
| Git object IDs | SHA-1 with collision detection, computed by `git` |
| Checksum at the end of each pack and index, checked before an upload and before a repack reads an index ([Spec 5](spec/05-wal.md)) | SHA-1, computed by margit |

The pack checksum finds damage by a disk and protects against no attacker.
margit stores SHA-1 repositories only.

### Random values

Random values come from Go's `crypto/rand`.

| Value | Random bits |
|---|---|
| ULIDs, in object keys and token IDs | 80, after 48 bits of time |
| Writer tokens, lease holders, startup probe keys and push IDs for the `pre-receive` hook | 128 |
| OIDC `state`, nonce and PKCE verifier | 256 each |
| Trace IDs and span IDs in `internal/tracing` | 128 and 64 respectively, excluding zero |

### TLS

Pods serve plain HTTP, so margit uses TLS only as a client.
The connections are listed in [Deployment](deployment.md#networking).

- Go's `crypto/tls` implements it, with its default cipher suites and key exchanges.
- The minimum version is TLS 1.2.
  The trace collector transport sets this minimum explicitly.
- The defaults offer hybrid ML-KEM key exchange, in FIPS mode too.
- No code turns certificate verification off.

The collector transport in `internal/tracing` verifies the hostname against only the supplied CA certificates and requires the collector to request a client certificate ([ADR 0130](adr/0130-optional-request-tracing.md)).
It loads the PEM files locally and leaves expiry checks to the handshake.
Storage and the forge use it only for [request traces](deployment.md#request-tracing).

## Keys

| Key | Generated by | Stored in | Loaded | Rotation |
|---|---|---|---|---|
| Signing private keys, one ML-DSA-87 and one ECDSA P-384 | Operator, with OpenSSL 3.5 or later | Secret at `-signing-key-dir` | At startup | [Two rollouts](deployment.md#signing-keys), or revocation after a compromise |
| Signing public keys | Derived from the private keys | `auth/signing-keys` in the bucket, trusted when `-trusted-key-ids` names them, and for endorsed messages only when `-revoked-key-ids` does | When an unknown key ID is needed | Never removed |
| Token keys, 32 to 128 bytes | Operator, from a random source | Secret at `-token-key-dir` | At startup | [Add, switch, remove](deployment.md#token-keys), at most 366 days |
| Dedicated collector client key, certificate chain and CA bundle | Operator | Separate PEM files | Once when creating the transport | Replace the files and restart |
| Webhook secrets, at least 32 bytes | Operator | File named by `secret_file` | At startup | Change the file and the receiver, then restart. Only one secret is active, so deliveries fail and are retried until both sides match. |
| OIDC client secret | Identity provider | `-oidc-client-secret-file` | At startup | Change the file and restart |
| Identity provider's public keys | Identity provider | Memory only | From its JWKS, kept at most 15 minutes ([ADR 0051](adr/0051-idp-key-refresh.md)) | By the identity provider |
| Object store credentials | Operator or cloud provider | Environment, file or metadata service | By the AWS SDK or `golang.org/x/oauth2` | By the provider |

- Every pod holds the same signing and token keys in memory and on the mounted Secret.
  margit supports no KMS or HSM ([T4.5](threat-model.md#b4-pod-to-its-keys)).
- margit doesn't erase keys from memory after use.
- Token keys are symmetric, so whoever reads one can mint tokens for any subject ([T4.4](threat-model.md#b4-pod-to-its-keys)).
- The CLI holds margit and refresh tokens in `hosts.json` with mode `0600`, or in a Docker credential helper.
  It holds no signing or token key.

## Implementing modules

| Module | Provides |
|---|---|
| Go standard library | Every algorithm in `margit-store` and `margit`, TLS and the random source |
| AWS SDK, go-jose, go-oidc, `golang.org/x/oauth2`, `golang.org/x/crypto/ssh` | Protocols on top of the Go standard library |
| `git` from Alpine | SHA-1 (`SHA1_DC`) and SHA-256 (`SHA256_BLK`), compiled into `git` |

The image also holds OpenSSL's `libcrypto3` and `libssl3` as dependencies of `git`.
The `git` binary isn't linked to them, and its sandbox opens no network socket ([Git sandbox](deployment.md#git-sandbox)).

## FIPS 140-3

margit's releases don't run in FIPS mode, and margit makes no FIPS compliance claim.
A deployer who needs FIPS mode builds `margit-store` from source with Go's FIPS 140-3 module:

```sh
GOFIPS140=v1.26.0 CGO_ENABLED=0 go build ./cmd/margit-store
```

The binary then runs with `fips140=on` by default.
Setting `GODEBUG=fips140=on` on a release binary turns the mode on too, but with the module source of the Go release and not a frozen version.

| Module version | Status in Go 1.27.5 (`lib/fips140`) | Works with margit |
|---|---|---|
| v1.0.0 | Certified | No. It has no ML-DSA, so a pod can't load its signing key. |
| v1.26.0 | In process | Yes, in tests |

No certified version of the module can therefore run margit today.
Check the current status with the [CMVP](https://csrc.nist.gov/projects/cryptographic-module-validation-program) before you rely on it.

With the v1.26.0 module:

| Inside the module | Outside the module |
|---|---|
| ML-DSA, ECDSA with P-256, P-384 and P-521, RSA, Ed25519, SHA-256, SHA-384, SHA-512, HMAC and the random bit generator | Every hash `git` computes, and the SHA-1 margit computes over packs and indexes |
| TLS key exchange with NIST curves and ML-KEM, key derivation and AES-GCM | X25519, ChaCha20-Poly1305, and X.509 and PKCS#8 parsing |

- In FIPS mode, Go's TLS refuses ChaCha20-Poly1305, SHA-1 signatures and X25519 without ML-KEM.
- `git` isn't a validated module, and its object IDs use SHA-1.
  margit checks each pack it reads from the bucket against the SHA-384 in the manifest, which is itself unsigned ([B3](threat-model.md#b3-pod-to-object-store)).
  Whether git's SHA-1 is acceptable is for the deployer's assessor to decide.
- `GODEBUG=fips140=only` makes Go refuse other algorithms.
  margit turns that off for its pack checksum alone, with `fips140.WithoutEnforcement`.
  There, `crypto/hmac` also panics on a key under 14 bytes.
  An S3 secret access key under 10 bytes fails this way, because Signature Version 4 puts `AWS4` in front of it.

The tests of the signing, token, OIDC, webhook, WAL, audit, cache and object store packages pass with `GOFIPS140=v1.26.0`.
With `GODEBUG=fips140=only`, the token, webhook and S3 packages fail on short HMAC keys in the test data, and the panics hide the tests after them.
No pod has been run in FIPS mode.

## Unverified

- Whether a pod in FIPS mode works against AWS S3, Google Cloud Storage and each identity provider.
- Whether Go's FIPS module is validated for the deployer's operating environment, which the certificate lists.
- Whether the ML-DSA and ECDSA implementations resist side channels, beyond what Go documents.

## Updating this document

Update this document in the same change when a change adds or removes an algorithm, a key, a random value or a module that implements one, or moves to a Go release with another FIPS module.
