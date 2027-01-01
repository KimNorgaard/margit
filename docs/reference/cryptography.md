# Cryptography and FIPS 140-3

This reference lists every cryptographic algorithm, domain-separation prefix, hash, random value, and key used by `margit-store`, `margit-forge`, the bundled `git` binary, and the `margit` CLI.
See the [Threat model](threat-model.md) for what each mechanism protects against and [Spec 7, Signatures](../spec/07-signatures.md) for wire encoding rules.

## Scope

Storage terminates optional [Git over SSH](../spec/15-git-ssh.md) using the SSH library's secure transport defaults.
It relies on TLS termination at your ingress, HTTPS on outbound client connections, and encryption at rest provided by your object store, Kubernetes Secrets, and node storage volumes.

## Signatures and MACs

| Purpose | Algorithm | Implementation |
|---|---|---|
| WAL entries, host audit events, key endorsements, account directory generations, SSH signer-key lists, and the SSH login registry | Hybrid **ML-DSA-87** + **ECDSA P-384** with SHA-384; **both** signatures must verify ([Spec 7](../spec/07-signatures.md)) | `internal/signing` (Go standard library) |
| SSH host authentication | Dedicated Ed25519 host key | `internal/transport/gitssh` (`golang.org/x/crypto/ssh`) |
| SSH login proofs and user authentication | Ed25519, 3,072- or 4,096-bit RSA with SHA-256 or SHA-512, or ML-DSA-44 and Ed25519 together | `internal/sshlogin`, `internal/sshsig`, `internal/transport/gitssh` |
| SSH signatures on Git commits, tags, push certificates and signer-key possession proofs (verification only) | Ed25519, ECDSA (P-256, P-384, P-521), RSA PKCS#1 v1.5 (2048–8192 bits with SHA-256 or SHA-512), hardware-key `sk-` Ed25519 / ECDSA P-256 (touch required), and hybrid ML-DSA-44 + Ed25519 over SHA-256 or SHA-512 | `internal/sshsig` (`golang.org/x/crypto/ssh` + Go stdlib) |
| [HTTP push certificate nonces](../spec/08-git-http.md#611-push-certificates) | HMAC-SHA-384 over the repository ID, account ID and issue time | `internal/transport/pushcert` (Go stdlib) |
| Access tokens, browser login state cookies, session records, review observations, approval and SSH login confirmation cookies, SSH login form tokens, and merge tickets/cookies | **HMAC-SHA-384** with key ID selection ([Spec 9](../spec/09-auth.md)) | `internal/authn/token` (Go stdlib) |
| Forge login cookie encryption and CSRF / write-intent / reviewer-consent tokens | Authenticated encryption and HMAC using 32-byte keys | `cmd/margit-forge`, `internal/transport/webui` (Go stdlib) |
| Outbound webhook payloads | **HMAC-SHA-256** (`X-Hub-Signature-256` and `X-Signature`) ([Spec 10](../spec/10-webhooks.md)) | `internal/eventbridge` (Go stdlib) |
| OIDC ID token verification | `RS256`, `RS384`, `RS512`, `PS256`, `PS384`, `PS512`, `ES384`, `ES512` by default; `-oidc-algorithms` can enable `ES256` and `EdDSA` | `internal/authn/oidc` (`go-oidc`, `go-jose`) |
| S3 and GCS API requests | AWS Signature Version 4 (HMAC-SHA-256; `UNSIGNED-PAYLOAD` over HTTPS, SHA-256 payload hash over HTTP) or OAuth 2.0 bearer tokens over TLS (`RS256` JWT assertion when using a GCP service-account key) | AWS SDK for Go v2, `golang.org/x/oauth2` |

Implementation details:

- Every signed or MAC-protected margit structure prepends an explicit ASCII domain-separation prefix followed by a NUL byte (`\0`) before signing or hashing (`margit.v1.Entry`, `margit.v1.AuditEvent`, `margit.v1.Endorsement`, `margit.v1.AccountDirectory`, `margit.v1.SignerKeys`, `margit.v1.SSHLoginKeys`, `margit.v1.AccessToken`, `margit.v1.LoginState`, `margit.v1.BrowserSession`, `margit.v1.ReviewObservation`, `margit.v1.ReviewConfirmation`, `margit.v1.MergeTicket`, `margit.v1.MergeConfirmation`, `margit.v1.SSHLoginConfirmation`, `margit.v1.SSHLoginForm`, `margit.v1.PushNonce`), so bytes valid for one structure never verify as another.
- ML-DSA-87 signs with an empty context string and fresh randomness; ECDSA P-384 mixes `crypto/rand` with the private key and message so RNG degradation cannot repeat a nonce.
- MACs and OIDC state tokens are compared in constant time (`hmac.Equal` and `subtle.ConstantTimeCompare`).

## Hash functions

| Purpose | Algorithm |
|---|---|
| Pack, index, WAL entry, checkpoint, and manifest self-integrity digests | SHA-384 |
| Repository state, review index, and ref policy hashes signed inside each WAL entry | SHA-384 |
| Signing key IDs, token key IDs (`margit.v1.TokenKeyID\0` prefix), forge client secret digests, and review request digests | SHA-384 |
| SSH login and signer key fingerprints and PKCE (`S256`) challenges | SHA-256 |
| Deterministic webhook delivery IDs (`X-GitHub-Delivery`) | SHA-256 truncated to UUID v8 |
| OIDC issuer key in `oidc-<key>:<sub>` subjects | SHA-256 truncated to 128 bits (32 hex chars) |
| Git object IDs and trailing pack/index trailers | SHA-1 (`SHA1_DC` collision-detecting SHA-1 in `git`; SHA-384 from the manifest protects packs against tampering in the bucket) |

## Random number generation

All random values draw from Go's `crypto/rand`:

- **80 random bits** (after 48-bit millisecond timestamp): ULIDs for object keys, repository/account/operation IDs, and token IDs.
- **128 random bits**: writer tokens, lease holder IDs, startup probe keys, `pre-receive` hook push tokens, and OpenTelemetry trace IDs (64 bits for span IDs).
- **256 random bits**: OIDC `state`, `nonce`, PKCE code verifiers, browser session secrets, SSH push certificate nonces and forge shared secrets.

## Outbound TLS

Pods serve plain HTTP behind an ingress and act as TLS clients when talking to S3, GCS, OIDC providers, HTTPS webhook receivers, and the OTLP trace collector:

- Implemented by Go's `crypto/tls` with TLS 1.2 minimum, default cipher suites, hybrid post-quantum `X25519MLKEM768` key exchange enabled by default, and strict certificate verification (`InsecureSkipVerify` is never used).
- The OTLP trace exporter (`internal/tracing`) pins verification exclusively to `-trace-ca-file` and requires the collector to request the client certificate from `-trace-cert-file` / `-trace-key-file`.

## Key storage Summary

| Key material | Generated by | Stored in | Rotation |
|---|---|---|---|
| Signing private keys (`ml-dsa-87.pem`, `ecdsa-p384.pem`) | Operator (OpenSSL 3.5+) | Secret at `-signing-key-dir` | [Two-rollout rotation](../how-to/keys-and-secrets.md#rotate-signing-keys-without-downtime) or emergency revocation |
| Ed25519 SSH host key | Operator (`ssh-keygen`) | Shared Secret at `-ssh-host-key` | [Update client pins before switching keys](../how-to/keys-and-secrets.md#ssh-host-key) |
| Signing public keys | Derived at pod startup | `auth/signing-keys` in bucket (trusted only via `-trusted-key-ids`) | Append-only; never deleted |
| HTTP push certificate seed | Operator, 48 dedicated random bytes | Shared Secret at `-push-cert-seed-file` | `Recreate` with the same new seed on every storage pod |
| Token HMAC keys (32–128 bytes) | Operator (`/dev/urandom`) | Secret at `-token-key-dir` | [Add, switch `-token-issue-key-id`, remove](../how-to/keys-and-secrets.md#generate-and-rotate-token-hmac-keys) |
| Forge session, reviewer, login, CSRF, and client secrets (32 bytes each) | Operator (`openssl rand`) | Mounted Secret files | Dual-secret rollout for session, reviewer, and forge-client secrets; single-secret rollout for login and CSRF keys |

margit loads keys from mounted files into process memory and does not integrate with external KMS or PKCS#11 HSM signing APIs.

## Building with Go's FIPS 140-3 module

Official margit release binaries do not enable FIPS mode, and the project makes no formal FIPS 140-3 compliance claim.
Deployers who require Go's native FIPS cryptographic module can build from source with `GOFIPS140=v1.26.0` (the earlier certified `v1.0.0` module lacks ML-DSA and cannot load margit's signing keys; check current CMVP validation status of `v1.26.0` for your operating environment before relying on it):

```sh
GOFIPS140=v1.26.0 CGO_ENABLED=0 go build ./cmd/margit-store
```

Notes for assessors:

- Under `v1.26.0`, ML-DSA, ECDSA, RSA, Ed25519, SHA-256/384/512, HMAC, CSPRNG, and TLS 1.2/1.3 with NIST curves and ML-KEM run inside Go's FIPS module boundary.
- The `git` binary in the container image is not a FIPS-validated module and uses collision-detecting SHA-1 for Git object IDs; `margit-store` verifies every pack downloaded from the bucket against its SHA-384 digest in the manifest before `git` reads it.
- Under strict `GODEBUG=fips140=only`, `margit-store` explicitly scopes `fips140.WithoutEnforcement` around its non-cryptographic trailing SHA-1 pack-trailer check, and all HMAC keys (including S3 secret access keys) must meet the module's minimum key-length rules.
