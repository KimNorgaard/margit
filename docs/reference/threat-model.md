# Threat model

This reference summarizes what margit protects, the trust boundaries across `margit-store`, `margit-forge`, the `margit` CLI, and external infrastructure, which attacks are stopped in code, and which residual risks require operator controls.

The analysis follows Shostack's STRIDE-per-trust-boundary method (*Threat Modeling: Designing for Security*, Wiley, 2014): **S**poofing, **T**ampering, **R**epudiation, **I**nformation disclosure, **D**enial of service, and **E**levation of privilege.

## Data flow and trust boundaries

```mermaid
flowchart LR
    subgraph user["Client host"]
        git["git client"]
        cli["margit CLI"]
        helpers["credential helpers"]
        browser["Browser"]
        api["Forge API client"]
    end

    forge["Web UI and Forge API (margit-forge)"]
    forgeadmin["Forge metrics listener"]
    forgedb[("Forge PostgreSQL")]
    idp["OIDC identity provider"]

    subgraph pod["Storage pod (margit-store)"]
        http["Smart HTTP, SSH, Storage API, OIDC, sessions"]
        sub["Sandboxed git subprocess"]
        cache[("Local cache")]
        keys[("Signing, token and SSH host keys")]
        bridge["Event bridge"]
        admin["Admin listener"]
    end

    store[("Live object store")]
    archive[("Account recovery bucket")]
    recv["Webhook receivers"]
    collector["In-cluster trace collector"]
    op["Operator"]

    git -- B1 --> http
    cli -- B1 --> http
    cli -- B8 --- helpers
    cli -- B12 --> forge
    browser -- B9 --> forge
    api -- B12 --> forge
    forge --> forgedb
    forge -- B13 --> collector
    http -- B13 --> collector
    forge -- B10 --> http
    forge -- B5 --> idp
    http -- B2 --> sub
    sub --- cache
    http -- B3 --> store
    http -- B11 --> archive
    bridge -- B3 --> store
    http -- B4 --- keys
    http -- B5 --> idp
    cli -- B5 --> idp
    bridge -- B6 --> recv
    op -- B7 --> admin
    op -- B7 --> forgeadmin
    op -- B7 --> keys
    op --> store
```

| Boundary | Crossing | Trust model |
|---|---|---|
| **B1** | Client to `margit-store` | HTTPS via ingress with access tokens or OIDC, or SSH directly to storage with a login key and grant |
| **B2** | `margit-store` to `git` subprocess | `git` parses attacker-crafted packs and revisions inside the pod; treated as untrusted and confined by Landlock, seccomp, rlimits, and `os.Root` |
| **B3** | `margit-store` to live object store | Trusted for availability and conditional-write correctness; defended in part against bucket tampering via signed WAL state hashes |
| **B4** | Pod to mounted Secret keys | Private signing and token keys held in pod memory; operator protects Secret RBAC and node access |
| **B5** | Pods and CLI to OIDC IdP | Trusted to assert user identities and group claims over HTTPS |
| **B6** | `margit-store` to webhook receivers | Untrusted HTTP receivers; isolated per-webhook queues, no redirects followed |
| **B7** | Operator to pods and admin ports | Trusted for host configuration; admin ports kept off public ingress via `NetworkPolicy` |
| **B8** | `margit` CLI on client workstation | Local filesystem permissions (`0700` / `0600`), symlink refusal, host-pinned credentials, terminal escape sanitization |
| **B9** | Browser to `margit-forge` | Untrusted browser requests and untrusted repository content rendered as HTML; strict CSP, tag allowlisting, `__Host-` cookies, CSRF/Origin checks |
| **B10** | `margit-forge` to `margit-store` | `margit-forge` holds only read-only session tokens and scoped reviewer/forge-client credentials; cannot forge approvals or bypass branch rules |
| **B11** | `margit-store` to account recovery bucket | Separately credentialed S3 bucket with `COMPLIANCE` Object Lock preventing silent account-directory rollback |
| **B12** | API/CLI client to `margit-forge` | Bearer-token JSON requests protected by `Idempotency-Key` and CSRF-keyed `Margit-Write-Intent` / `Margit-Reviewer-Consent` headers |
| **B13** | Pods to OTLP trace collector | Dedicated mutual-TLS connection carrying only timing and result codes (no paths, refs, subjects, or SQL) |

## Bucket attacker model

### Direct bucket reader

Anyone with IAM read access to the live bucket can read all public and private repository packs, WAL history (actor subjects, account ULIDs, token IDs), browser session digests, and host audit events.

A bucket reader **cannot** mint tokens or forge signatures, because signing private keys, token HMAC keys, OIDC secrets, and webhook secrets never enter the bucket.
margit relies on object-store encryption at rest (such as S3 SSE-KMS with IAM key policies) rather than encrypting packs inside the pod with keys the same pod already holds.

### Direct bucket writer

Anyone with IAM write/delete access to the live bucket **cannot** forge a WAL entry, host audit event, account directory generation, SSH signer-key list, SSH login registry, or key endorsement, because readers verify both ML-DSA-87 and ECDSA P-384 signatures against `-trusted-key-ids` before decoding protobuf payloads, and check that each WAL entry's repository ULID and sequence number match its object key.

Furthermore, because each WAL entry signs SHA-384 hashes of the repository's refs, visibility, default branch, review state, and ref policy, `wal.Guard` rejects any tampered manifest whose state disagrees with its signed head entry or whose `seq` drops below the highest sequence that pod has already seen.

However, because the manifest pointer, `auth/revocations`, `names/` claims, `orgs/`, and Gitea display statuses are unsigned pointers, a direct bucket writer can still:

- Roll a repository manifest back to an older validly signed sequence on a cold pod that has not yet observed the newer `seq`, freeze a manifest, or serve split views to different pods (`margit admin verify` catches most rollbacks, while freezes require external head records).
- Delete `auth/revocations` entries or `sessions/<id>/ended` logout markers to revive unexpired revoked tokens or logged-out 8-hour sessions, repoint `names/` claims, or delete objects in the bucket.

A fresh pod can also accept a replayed signed SSH registry, including unexpired grants and keys revoked since that copy.
A new registry write can preserve the rollback.
After a rollback, [recover from independent evidence](../how-to/recovery.md#restore-the-ssh-login-registry) before enabling SSH.

Operators must therefore restrict live bucket write/delete permissions strictly to `margit-store` pods and designated recovery administrators.

## Summary of controls by boundary

### B1: Client to `margit-store`

- **CI reporter credentials:** a leaked token with `check` scope can report a false success for a required check that trusts that service account.
  Matching the previous result's sequence number prevents stale updates but cannot establish that CI ran.
  Use a dedicated service account and limit its [scope to the repository](../how-to/webhooks-and-checks.md#native-ci-check-results).
  Keep its token out of jobs that run code from the proposed change.
  After a leak, revoke the token and replace the reporter with a new service account in every affected rule.
  Revocation leaves existing results valid.
- **Authentication and tokens:** domain-separated HMAC-SHA-384 tokens with 1-minute clock-skew allowance, 8-hour human TTL (366-day max service-account TTL), issuer-hashed OIDC subjects (`oidc-<hash>:<sub>`), PKCE + `nonce` + `__Host-` state cookies on browser OIDC callbacks, and 10-second revocation cache revalidation that fails closed on store errors.
- **[Git over SSH](../spec/15-git-ssh.md)** checks a user signature at authentication and the grant again before each command.
  Clients should pin the operator's host key.
  A slow client can occupy a shared slot and delay HTTP requests on the pod.
- **Authorization and repository privacy:** every route authorizes before inspecting repository state, returning identical responses for unauthorized and non-existent private repositories and re-checking authorization on the exact manifest snapshot `git` serves if a public repository turns private mid-request.
- **Push validation and branch policy:** pushes run `receive.fsckObjects=true`, validate ref names and connectivity inside `pre-receive`, enforce ref policies (blocking force-pushes, deletions, and unapproved/unchecked merges), and cap manifests at 2 MiB (`MaxManifestSize`).
- On a branch with [SSH signer pins](../spec/13-storage-api.md#16-security-considerations), a writer could infer a signer's suspension when an otherwise eligible commit still shows `verified` but the branch refuses it.
- **Resource bounds:** bounded request headers and JSON/form bodies, `-max-pushes` and `-max-reads` concurrency semaphores (30-second queue timeout returning `429` on HTTP), 256 MiB cap on buffered large Storage API responses, and write deadlines that disconnect stalled or excessively slow readers.
- **Isolated browser approvals (`/-/review/`):** disabled unless `-review-forge-url` names a distinct hostname from `-public-url`; renders diffs with `default-src 'none'` / no scripts, escapes control characters and whitespace anomalies, and binds confirmation cookies to the exact reviewer account and version digest.

### B2: `margit-store` to `git` subprocess

- **Clean execution:** `git` starts with an empty environment (explicitly disabling system/global Git config and replace refs) and passes `--end-of-options` / `--` before user-supplied revisions and paths.
- **Kernel sandboxing:** `margit-store git-sandbox` applies `RLIMIT_CPU`, `RLIMIT_DATA`, `PR_SET_NO_NEW_PRIVS`, process-group locking, seccomp syscall filtering, and Landlock filesystem isolation so `git` can access only its single repository directory (read-only for fetches and API browse calls) and cannot open network sockets.
- **Untrusted cache reads:** `margit-store` opens files written by `git` through `os.Root`, rejecting symlinks, non-regular files, and `objects/info/alternates`, and verifies pack SHA-384 digests before upload and during hourly cache checks.

### B3, B4, B5, B6, B8, B11, and B13

- **Object store and account archive (B3, B11):** SDK retries are disabled on conditional writes; timeouts trigger manifest read-back; corrupt metadata causes GC to skip deletions rather than treat live packs as orphans; account directory generations are cross-checked against `COMPLIANCE`-locked archive objects under separate credentials.
- **Webhooks and IdP (B5, B6):** OIDC discovery and token exchanges require HTTPS, verify TLS certificates, cap response sizes, and follow zero HTTP redirects; webhook workers isolate queues per endpoint.
- **CLI workstation safety (B8):** `margit` writes `hosts.json`, `approvals/`, and `pr-writes/` atomically with `0700`/`0600` permissions while refusing symlinks, strips terminal control sequences from server error messages, sends credentials only to the exact configured origin without following redirects, and requires interactive 6-character confirmation codes on `approve` and `pr` writes.
- **Request tracing (B13):** mutual TLS with dedicated CA and client certs, 2-second exchange deadline, bounded 64 KiB payloads, and zero user/repository/SQL attributes in spans.

### B9, B10, and B12: Browser and API clients to `margit-forge`

- **XSS and injection defense:** server-side `html/template` escaping, isolated `margit-forge render` child processes with CPU/memory caps, round-trip HTML parsing with a strict tag/attribute allowlist, `sandbox` + `Content-Disposition: attachment` on raw/image routes, and replacement of Unicode bidirectional control characters (`U+FFFD` with reader warning).
- **Session and CSRF protection:** `__Host-` `Secure` `HttpOnly` `SameSite=Lax` cookies, `Origin` and `Sec-Fetch-Site` checks plus cryptographic form tokens on sign-out and PR forms, and CSRF-keyed `Margit-Write-Intent` / `Margit-Reviewer-Consent` tokens plus `Idempotency-Key` on API mutations so replayed pre-restore requests fail after CSRF key rotation.
- **Least privilege toward storage (B10):** `margit-forge` receives only 5-minute read-only tokens from `/-/sessions` and uses column-restricted PostgreSQL roles (`forge_serve`) that cannot alter historical versions, comments, or idempotency keys.
- **Browser approval (B10):** the maintainer accepted the [test report at `e359bf09`](https://github.com/KimNorgaard/margit/issues/1427#issuecomment-8250722137) and the [deadline fix and regression test](https://github.com/KimNorgaard/margit/pull/1436).
  The external assessment test cannot be rerun from this repository.
  This evidence covers browser approval only.
  The [Forge API uses a different trust model](../adr/0086-approval-attestations.md#consequences).
- **Browser merge (B10):** [ADR 0092](../adr/0092-browser-merge.md) requires explicit confirmation on the storage origin before the target branch moves.
  The [browser merge evidence review](https://github.com/KimNorgaard/margit/issues/51#issuecomment-8279538118) records the tests and trials covering reservations, confirmation, cancellation and recovery.
  Those results do not establish that the confirmation requirement holds with a compromised forge.
  Keep browser merge off in production pending [verification](https://github.com/KimNorgaard/margit/issues/1510) and the [rollout gates](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout).

## Accepted risks and operator responsibilities

margit relies on the operator's environment for the following controls:

1. **TLS termination and in-cluster network encryption:** terminate HTTPS at the ingress and protect pod-to-pod traffic (for example with a service mesh or CNI encryption), as pods listen on plain HTTP.
1. **Per-IP rate and connection limits:** configure rate and connection limits at the ingress, and restrict `-admin-listen` on both servers with `NetworkPolicy`.
1. **Node kernel and container limits:** run Linux 5.19+ with Landlock enabled (Linux 6.12+ recommended for abstract-socket and signal scoping in newer Landlock ABIs), set container memory limits and `podPidsLimit`, and mount Secret volumes outside `/usr`, `/bin`, `/lib`, and `/lib64`.
1. **Bucket IAM, encryption, and clock sync:** restrict live and archive bucket IAM roles, encrypt buckets, volumes, and Secrets at rest, keep pod clocks synchronized within 1 minute via NTP, and schedule `margit admin verify --git` runs.
1. **Unreachable Git objects:** as documented in Git protocol v2, any user authorized to read a repository can fetch unreachable objects by SHA-1 until object purge ([#147](https://github.com/KimNorgaard/margit/issues/147)) is implemented; always rotate secrets immediately if committed by mistake.
