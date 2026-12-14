# Threat model

Status: draft, step 1 of the [storage audit](storage-audit.md#threat-model).
Checked against the code at commit `5c72f2e`.

This document names what margit's storage layer protects, from whom, and where the trust boundaries are.
Each threat maps to the control that stops it and a test that fails when the control breaks, or is accepted with a reason, or is open with an issue.
The rest of the audit uses it to decide what to check.

## Scope

In scope, as in the [audit plan](storage-audit.md#scope):

- Everything behind Smart HTTP and the Storage API: object store backends, WAL and manifest, local cache, signing, names and organizations, the `git` subprocess, compaction, retention and GC.
- Authentication, authorization and the audit log.
- Webhooks.
- The CLI's handling of credentials on the user's machine.

Out of scope:

- The forge, the web UI and ref policy, which later phases add.
- The operator's object store, network and Kubernetes cluster, beyond what margit requires of them.
  Those requirements are listed under [Deployer requirements](#deployer-requirements).
- SSH, which phase 4 adds.
- Dependencies and the release pipeline, which the audit's [supply chain](storage-audit.md#dependencies-and-supply-chain) work covers.

## Method

The model uses STRIDE per trust boundary on a data-flow diagram, as described in Shostack, *Threat Modeling: Designing for Security* (Wiley, 2014), chapters 2 and 3, and in the [OWASP Threat Modeling Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Threat_Modeling_Cheat_Sheet.html).
STRIDE names six threat classes:

| Letter | Class | Property it violates |
|---|---|---|
| S | Spoofing | Authentication |
| T | Tampering | Integrity |
| R | Repudiation | Non-repudiation |
| I | Information disclosure | Confidentiality |
| D | Denial of service | Availability |
| E | Elevation of privilege | Authorization |

For each boundary in the diagram, every class was considered for every flow that crosses it.
Threats that don't apply are left out.

Each threat has one status:

- **Controlled**: a control in the code stops it, and a named test fails when the control is removed.
- **Untested**: a control exists, but no test fails when it is removed.
- **Open**: no control exists, and an issue tracks it.
- **Accepted**: no control is planned, for the reason given.

Controls name a file and function.
Tests name a test function, in the control's package unless the path says otherwise.
Every mapping was checked by reading the code and the test at the commit above.
A mapping marked *(unverified)* was not.

## Data flow

```mermaid
flowchart LR
    subgraph user[Client host]
        git[git client]
        cli[margit CLI]
        helpers[credential helpers]
    end
    idp[(Identity provider)]
    subgraph pod[Storage pod]
        http[Smart HTTP, Storage API, login]
        sub[git subprocess]
        cache[(local cache)]
        keys[(signing and token keys)]
        bridge[event bridge]
        admin[admin listener]
    end
    store[(Object store)]
    recv[Webhook receivers]
    op[Operator]

    git -- B1 --> http
    cli -- B1 --> http
    cli --- helpers
    http -- B2 --> sub
    sub --- cache
    http -- B3 --> store
    bridge -- B3 --> store
    http --- keys
    http -- B5 --> idp
    cli -- B5 --> idp
    bridge -- B6 --> recv
    op -- B7 --> admin
    op -- B7 --> keys
    op -- B7 --> store
```

TLS ends at the ingress, and pods serve plain HTTP ([deployment](deployment.md#networking)).
B1 therefore runs from the client to the ingress over TLS and from the ingress to the pod in plain HTTP.

## Assets

| Asset | Where it lives | Property that matters |
|---|---|---|
| Repository data (packs, refs) | Bucket, every pod's cache | Confidentiality of private repositories, integrity |
| WAL history | Bucket (`repos/<id>/wal/`, checkpoints) | Integrity, completeness |
| Manifest | Bucket (`repos/<id>/manifest`) | Integrity, freshness |
| Signing private keys | Secret at `-signing-key-dir`, pod memory | Confidentiality |
| Token HMAC keys | Secret at `-token-key-dir`, pod memory | Confidentiality |
| Access tokens | Client host, CLI `hosts.json` or a Docker credential helper, Flux and Tekton Secrets | Confidentiality |
| Token revocations | Bucket (`auth/revocations`) | Integrity, freshness |
| Host audit events | Bucket (`audit/`) | Integrity, completeness |
| Object store credentials | Workload identity or Secret, pod environment | Confidentiality |
| Webhook secrets | Files named by `-webhooks` | Confidentiality |
| OIDC client secret and scope map | Secret and ConfigMap | Confidentiality, integrity |

## Actors

| Actor | Can do | Trusted for |
|---|---|---|
| Anonymous client | Read public repositories | Nothing |
| Authenticated user or service account | What its token's scopes grant | Its scopes |
| Host admin (`host:admin`) | Create organizations, issue and revoke tokens, read the audit log, verify | Everything, because it can issue any repository scope ([ADR 0036](adr/0036-storage-api-admin.md)) |
| Operator | Configure pods, run `margit-store` in a pod, hold keys | Everything |
| Bucket reader | Read every object | Nothing |
| Bucket writer | Write and delete every object | Nothing, see [question 1](#is-a-bucket-writer-an-attacker) |
| Identity provider | Assert identities and groups | Identities and group membership, as far as the scope map reaches |
| Webhook receiver | Receive push events | Nothing |
| A compromised `git` process | Whatever its UID can do in the pod | Nothing |

## Trust boundaries

| ID | Boundary | Crossing |
|---|---|---|
| B1 | Client to pod | Smart HTTP, Storage API and OIDC login requests |
| B2 | Pod to `git` subprocess | `git upload-pack`, `receive-pack` and Storage API reads, the `pre-receive` hook socket |
| B3 | Pod to object store | Every GET, PUT, LIST and DELETE |
| B4 | Pod to its keys | Signing and token keys loaded from Secrets |
| B5 | Pod and CLI to identity provider | Discovery, JWKS, the device and authorization-code flows |
| B6 | Pod to webhook receivers | Push event delivery |
| B7 | Operator to pod | Flags, Secrets, `margit-store` commands, the admin listener |
| B8 | CLI on the client host | Token storage and git credential helpers |

## The audit plan's questions

### Is a bucket writer an attacker?

Yes, and margit defends against one only in part.

What margit defends is the authenticity of what it signs.
A bucket writer can't forge a WAL entry, an audit event or an endorsement, because readers verify both signatures before decoding and trust only key IDs from configuration ([Spec 7](spec/07-signatures.md#6-trust)).
Adding a key to `auth/signing-keys` doesn't make it trusted.
An entry can't be moved to another repository or sequence number, because its repository ID and `seq` must match its key.

What margit doesn't defend is the state it doesn't sign.
The manifest, `auth/revocations`, name claims and organizations carry no signature.
A bucket writer can:

- roll a manifest back to an older one, freeze it, or show different pods different manifests,
- move refs to any commit whose objects are in the bucket, without a WAL entry,
- change a repository's visibility to public,
- remove revocations, re-enabling revoked tokens that haven't expired,
- point a name at another repository,
- delete audit events, WAL entries and packs, and through the manifest steer GC into deleting more.

Spec 9 [§11](spec/09-auth.md) and Spec 11 [§9](spec/11-audit-log.md#9-what-an-audit-log-cannot-prove) state this.
margit accepts these, and the deployer limits bucket write access to the pods and named administrators.
Detection of rollback, freeze, split view and ref rewrites is open as [#343](https://github.com/KimNorgaard/margit/issues/343), because the audit plan lists them for the specialist review and `verify` can't find them today.

### Is a bucket reader an attacker?

Yes, against confidentiality only.

Bucket read access reads every repository, private ones included, and every object no ref reaches.
It also reads WAL metadata (subjects, token IDs, request IDs) and the host audit log.

Bucket read access can't become write access or a credential.
The bucket holds no secret: signing and token keys, webhook secrets, the OIDC client secret and the store credentials all live outside it.
Public signing keys and token IDs are in the bucket, and neither lets a reader sign or authenticate.

margit adds no encryption of its own.
Client-side encryption would put the key in the same pod that already holds the store credentials, so it would protect only against a reader who has bucket access without pod access.
Store-side encryption with a key the store's IAM controls, such as S3 SSE-KMS with a key policy, protects against the same reader without a margit change.
That is the deployer's control.

### Which risks does margit accept?

See [Accepted risks](#accepted-risks).

## Threats

### B1: client to pod

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T1.1 | S | A forged access token | `internal/authn/token/token.go` `Verify`: fixed algorithm, loaded key ID, `hmac.Equal` over a domain-separated MAC | `TestVerifyRefused`, `TestMACKnownAnswer` | Controlled |
| T1.2 | S | An expired token, or one issued in the future | `token.go` `Verify`: expiry, 1 minute skew, 366-day lifetime | `TestVerifyRefused`, `TestMaxLifetime` | Controlled |
| T1.3 | S | A revoked token | `internal/authn/token/revocations.go` `RevocationCache.Revoked`: revalidates after 10 seconds, fails when it can't | `TestRevocationCache`, `TestAuthenticateRevocationsUnreadable`, `internal/transport/smarthttp` `TestAuthorize` | Controlled for Smart HTTP. The Storage API's 500 on an authentication error is untested, see [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T1.4 | S | A forged or replayed OIDC ID token: wrong issuer, audience, algorithm, nonce or time | `internal/authn/oidc/verify.go` `Provider.Verify`, `claims.check`, `CheckAlgorithms` | `TestVerifyRefused`, `TestCheckAlgorithms`, `TestBrowserRefused` | Controlled |
| T1.5 | S | Subject collision across issuers, or the old `oidc:<sub>` form | `verify.go` `Discover` (issuer-keyed subject), `internal/authn/token/authenticator.go` `Authenticate` | `TestAuthenticateRefused` ("legacy OIDC"), `TestVerifyRevoked` | Controlled |
| T1.6 | S | Login CSRF, or a forged login cookie | `internal/authn/oidc/browser.go` `callback` (constant-time state compare), `internal/authn/token/login.go` `OpenLogin` | `TestBrowserRefused`, `TestOpenLoginRefused`, `FuzzOpenLogin` | Controlled |
| T1.7 | E | Scope escalation: an unparseable scope, scopes on an anonymous principal, `host:admin` through the API | `internal/authz/builtin/builtin.go` `Check`, `grants`, `internal/transport/storageapi/tokens.go` `issueToken` | `TestCheck`, `TestCheckScope`, `storageapi` `TestIssueToken` | Controlled |
| T1.8 | I | A refused client learns which repositories exist | `internal/transport/smarthttp/smarthttp.go` `ServeHTTP`, `internal/transport/storageapi/storageapi.go` `check`: authorize before acting on a missing name | `smarthttp` `TestVisibility`, `TestAuthorize`, `storageapi` `TestGetRepo` | Controlled |
| T1.9 | I | Smart HTTP serves a repository that turned private during the request | `smarthttp.go` `recheck` on the snapshot git serves | `TestTurnedPrivate` | Controlled |
| T1.10 | I | A Storage API git read serves a repository that turned private during the request | None | None | Open, [#336](https://github.com/KimNorgaard/margit/issues/336) |
| T1.11 | I | A reader fetches objects no ref reaches, from deleted or rewritten refs | None | None | Accepted, [SECURITY.md](../SECURITY.md#data-exposure) |
| T1.12 | T | A push leaves a ref state git would refuse after `pre-receive` | `internal/usecases/push/push.go` `checkNames`, `checkTypes`, `checkConnected` | `push` `TestRefused`, `smarthttp` `TestPushRefused`, `TestPushShallowRoot` | Controlled |
| T1.13 | T | A push carries malformed objects | `internal/transport/smarthttp/git.go` `git`: `receive.fsckObjects=true` | `TestPushMalformedObject` (one case: a commit with no author email) | Controlled, with thin coverage, see [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T1.14 | E | A refused push learns which refs exist | `push.go` `Commit`: admission runs before any manifest read | `push` `TestAdmissionDenies` | Controlled |
| T1.15 | R | An action has no attributable actor, or a client sets its own request ID | `internal/requestid/requestid.go` `Middleware`, `push.go` `Commit`, `storageapi.go` `call.actor` | `TestMiddlewareIgnoresClientID`, `TestPushRecordsActor`, `storageapi` `TestCreateRepo` | Controlled |
| T1.16 | E | A name reaches outside its namespace: path traversal, the reserved `api` organization | `internal/names/names.go` `CheckOrg`, `CheckRepo` | `TestCheckOrg`, `TestCheckRepo`, `internal/org` `TestReadInvalidName` | Controlled |
| T1.17 | D | Oversized requests: token, header, cookie, form, JSON, fetch and push bodies, gzip bombs | `token.go` `MaxLen`, `authenticator.go`, `login.go`, `oidc/handler.go` `readForm`, `storageapi.go` `decode`, `smarthttp.go` `readBody` and `maxPush` | `TestVerifyRefused`, `TestAuthenticateRefused`, `TestOpenLoginRefused`, `TestExchangeRefused`, `TestBodyRefused`, `TestRequestBody`, `TestPushBody` | Controlled |
| T1.18 | D | Many or slow pushes | `smarthttp.go` `acquire` (`-max-pushes`, 30-second wait, 429), `idleReader` | `TestPushRefusedWhenFull`, `TestPushWaitsForSlot`, `TestPushBodyIdle` | Controlled |
| T1.19 | D | Many concurrent fetches, request floods from one principal, slow-header and slow-response clients | `ReadHeaderTimeout` only (`cmd/margit-store/serve.go` `serveHTTP`) | None | Open, [#344](https://github.com/KimNorgaard/margit/issues/344) |
| T1.20 | I | Tokens, `Authorization` headers or login cookies in logs | No log call writes headers or tokens | `oidc` `TestExchangeRefused` covers the ID token only | Untested, [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T1.21 | I | Traffic between the ingress and the pod is plain HTTP and carries bearer tokens | None in margit | None | Accepted: the deployer's network or a service mesh protects that hop |

### B2: pod to `git` subprocess

`git` parses attacker-controlled packs and requests in the pod that holds the keys, the store credentials and every tenant's cache.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T2.1 | E | A client influences git's environment or configuration | `internal/gitexec/gitexec.go` `Command`: environment built from scratch, `GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_NO_REPLACE_OBJECTS`. `smarthttp/git.go` `git`: `GIT_PROTOCOL` only through a pattern | `TestEnvironment`, `smarthttp` `TestAdvertisement`, `push` `TestReplaceRefsIgnored` | Controlled |
| T2.2 | E | A refname, revision or path read as a command-line option | `internal/transport/storageapi/git.go` `validRevision`, `--end-of-options` and `--` on every call. Smart HTTP sends refs only in the protocol stream | `storageapi` `TestRevisions`, `TestBlob` | Controlled for tree and blob. Log and compare paths are untested, see [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T2.3 | S | A process other than this push's `receive-pack` calls the hook socket | `internal/transport/hook/hook.go` `Server.Register` (random push ID), `Server.answer`, `push.quarantine`. `.run/` is mode 0700 (`serve.go` `prepareCacheDir`) | `hook` `TestRefused`, `TestOneCallPerPush`, `cmd/margit-store` `TestPrepareCacheDir` | Controlled against other UIDs. A process with the server's UID can read the socket's directory, see T2.6 |
| T2.4 | I | A push reads another repository's objects through alternates or the cache path | `push.go` `objectEnv` (the repository's own `objects` only), `internal/cache/cache.go` `acquire` (ULID-only paths), `prune` (removes `objects/info`) | `push` `TestQuarantine`, `cache` `TestRepoIDRefused`, `TestPackKeyRefused`, `TestReconcileReplacesFiles` | Controlled. No test plants `objects/info/alternates`, see [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T2.5 | T | A cache file left by a killed process or a crash is trusted | `cache.go` `prune`, `writeFile` (size and SHA-384 before rename), `Clean` at startup | `TestReconcileReplacesFiles`, `TestDownloadFailures`, `TestClean`, `TestServeCleansCache` | Controlled |
| T2.6 | E, I | A bug in `git` gives an attacker code execution in the pod. `git` runs as the server's UID, so it can read the signing and token key files, other repositories' caches, the push spool and `/proc/<server pid>/environ`, which holds static store credentials when they are set | None. No separate UID, seccomp, Landlock or namespace. [deployment.md](deployment.md) gives no `securityContext` | None | Open, [#342](https://github.com/KimNorgaard/margit/issues/342) |
| T2.7 | D | A `git` process uses unbounded CPU, memory, processes or file descriptors, or runs forever | `gitexec.go` `Command` (process group killed on cancel), Storage API `gitTimeout` (30 seconds), stderr cap | `TestCancelKillsGroup`, `TestExitKillsGroup`, `storageapi` `TestGitTimeout` | Open for resource limits, [#342](https://github.com/KimNorgaard/margit/issues/342) |
| T2.8 | I | `git` inherits file descriptors | Go's `os/exec` passes only 0 to 2, and no code sets `ExtraFiles` | None | Untested, holds by the standard library |

### B3: pod to object store

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T3.1 | S, T | A bucket writer forges a WAL entry | `internal/wal/read.go` `Read`: verify before decode. `internal/signing/verifier.go` `Verifier.check`: both algorithms, trusted key IDs only | `wal` `TestReadSignatures`, `signing` `TestVerifyRejects`, `TestVerifyOnlyOneKeyTrusted` | Controlled |
| T3.2 | T | A bucket writer moves a signed entry to another repository or sequence number | `read.go` `Read`: repository ID and `seq` must match the key, signature scoped to the repository | `TestReadWrongPlace`, `TestReadScope` | Controlled |
| T3.3 | T | A pack, index, entry or checkpoint is corrupted or replaced, with the manifest unchanged | `read.go` `Read`, `internal/checkpoint/checkpoint.go` `Read`, `cache.go` `download`: size and SHA-384 from the manifest | `TestReadCorrupt`, `checkpoint` `TestReadErrors`, `cache` `TestDownloadFailures` | Controlled |
| T3.4 | S, T | A bucket writer forges or changes an audit event | `internal/audit/audit.go` `Read`: 64 KiB cap, verify before decode, ID equals key | `TestReadTampered`, `TestReadWrongKey`, `TestReadTooLarge` | Controlled |
| T3.5 | S | A forgery signed with a revoked key | `internal/signing/endorsement.go` `Verifier.endorsed`, `verifier.go` `check` | `TestVerifyEndorsementRejects`, `TestVerifyEndorsed`, `TestVerifySecondRevocation` | Controlled. Forgeries dated before `-before` are accepted, see [Accepted risks](#accepted-risks) |
| T3.6 | T | A bucket writer stores a format a pod misreads | Schema version checks: `manifest.Validate`, `names.validate`, `signing.Decode`, `token.DecodeRevocations`, `checkpoint.validate`, `signing.DecodeEndorsement` | `manifest` `TestSchemaVersion`, `names` `TestRead`, `signing` `TestDecodeSchemaVersion`, `token` `TestDecodeRevocationsSchemaVersion` | Controlled |
| T3.7 | T, S | A bucket writer rolls a manifest back, freezes it, shows pods different manifests, or rewrites refs without an entry | None. The cache serves refs and packs from the manifest. `storageapi/verify.go` checks entries, the chain and packs, but not refs against the WAL | None | Open, [#343](https://github.com/KimNorgaard/margit/issues/343) |
| T3.8 | I, E | A bucket writer flips visibility, removes revocations, repoints a name or deletes audit events | None | None | Accepted, see [question 1](#is-a-bucket-writer-an-attacker) |
| T3.9 | D | A bucket writer stores a huge manifest, claim, key set or revocations object | None. These readers use an unbounded `io.ReadAll` | None | Accepted: a bucket writer can already delete the objects, which denies service just as well |
| T3.10 | T | GC deletes live data because a bucket writer edited a manifest or deleted a claim | `internal/gc/gc.go`: 7-day retention, skips unreadable repositories, never lists `audit/`, `names/`, `auth/`, `orgs/`, `events/` | `gc` `TestRun`, `TestUnreadableClaim`, `TestRetentionEdge` | Accepted beyond these checks: a bucket writer can delete the data directly |
| T3.11 | T | A store without conditional writes lets two writers win | `internal/objectstore/probe.go` `Probe` at startup | `TestProbeBrokenStores`, `TestProbeFaults`, `cmd/margit-store` `TestServeProbeFailure` | Controlled |
| T3.12 | T | A lost CAS reply leads to a double commit or a lost acknowledged write | `internal/wal/push.go` `Writer.commit`, `readBack`. SDK retries off on `Put` (S3 `NopRetryer`, GCS single request) | `TestPushCASLanded`, `TestPushResends`, `TestPushRetryUnknownOutcome`, `s3` `TestLostReply`, `gcs` `TestPutErrors` | Controlled |
| T3.13 | R | CAS contention, from load or an attacker, doesn't show in metrics, because pushes retry on a newer manifest up to 5 times ([ADR 0043](adr/0043-disjoint-cas-retry.md)) | `margit_pushes_total{result="conflict"}` counts only final outcomes | None | Open, [#346](https://github.com/KimNorgaard/margit/issues/346) |
| T3.14 | T | A pod serves a stale name claim after a hand edit to `names/` | `internal/names/names.go` `Cache` never expires, which is safe while claims never change ([ADR 0045](adr/0045-fetch-store-reads.md)) | `names` `TestCache` | Accepted: a hand edit needs a pod restart. Rename and transfer must make a stale claim detectable first, [#33](https://github.com/KimNorgaard/margit/issues/33) |
| T3.15 | I | Store credentials reach `git` | `gitexec.go` `Command` | `TestEnvironment` | Controlled |

### B4: pod to its keys

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T4.1 | S | A stolen signing key forges entries | Revocation with endorsements ([ADR 0031](adr/0031-signing-key-revocation.md)): `endorsement.go`, `cmd/margit-store/key.go` | `TestVerifyEndorsementRejects`, `TestKeyRevokeOwnKey` | Controlled after revocation. See [Accepted risks](#accepted-risks) for messages before `-before` |
| T4.2 | S | A misconfigured pod signs with a key its peers don't trust, or a key is both trusted and revoked | `serve.go` `loadLocal`, `parseFlags`, `key.go` `keyIDs` | `TestServeUntrustedOwnKey`, `TestRunUsage`, `TestParseFlagsRevoked` | Controlled |
| T4.3 | S | A weaker algorithm or a single signature is accepted | `verifier.go` `check`, `verify`: ML-DSA-87 and P-384 both required, fixed in code | `TestVerifyWeakerKeys`, `TestVerifySkips` | Controlled |
| T4.4 | S | A token key holder mints tokens for any subject and scope with no audit event | None | None | Accepted, [Spec 9 §11](spec/09-auth.md) |
| T4.5 | I | Private keys sit in pod memory and on the Secret volume, with no KMS or HSM | None | None | Accepted for phase 1, for the specialist review in the [audit plan](storage-audit.md#integrity-against-a-bucket-attacker). See T2.6 for who else in the pod can read them |

### B5: pod and CLI to identity provider

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T5.1 | S | Discovery or JWKS over plain HTTP, or through a redirect | `oidc/verify.go` `Discover` (https only), `oidc/client.go` `NewHTTPClient` (no redirects, 10 seconds) | `TestDiscoverRefused`, `TestNoRedirects` | Controlled |
| T5.2 | D | The IdP or its JWKS is unreachable | `verify.go` `keySet.VerifySignature` maps fetch failures to `ErrUnavailable`. Issued tokens keep working until they expire | `TestVerifyUnavailable`, `cmd/margit-store` `TestOIDCDiscoveryFails` | Controlled |
| T5.3 | S | The IdP rotates its keys | go-oidc's `RemoteKeySet` refetches on an unknown key ID | None | Untested *(unverified: go-oidc behavior, not margit code)*, [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T5.4 | E | An IdP group admin gives a user `host:admin` through the scope map | The scope map is operator configuration, and human tokens live 8 hours | None | Accepted: IdP group admins are trusted as far as the scope map reaches |

### B6: pod to webhook receivers

Webhooks are operator configuration ([ADR 0024](adr/0024-webhooks.md)), so a receiver URL is not attacker-chosen.
Server-side request forgery becomes a threat when users can manage webhooks, and that feature needs its own ADR.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T6.1 | S, T | A receiver redirects margit to another address | `internal/eventbridge/send.go` `NewSender`: redirects refused | `TestSendRefused` | Controlled |
| T6.2 | S | A third party sends forged events to a receiver | `eventbridge/event.go` `signature` (HMAC-SHA256 in `X-Hub-Signature-256` and `X-Signature`) | `TestSend`, `TestSignature` | Controlled |
| T6.3 | S | A captured event is replayed | `event.go` `EventID`, stable per event | `TestEventID` | Accepted: receivers drop duplicates by ID ([Spec 10](spec/10-webhooks.md)) |
| T6.4 | I | The webhook secret or a token in the URL leaks through logs | `eventbridge/config.go` `checkURL` never quotes the URL. But `bridge.go` `deliver` logs the full URL on every failed delivery, and a URL path may hold a token | `TestSendRefused`, `TestLoadConfigHidesURL` | Open for the URL, [#345](https://github.com/KimNorgaard/margit/issues/345) |
| T6.5 | D | A slow or failing receiver delays other webhooks | `bridge.go` `deliver`: per-webhook backoff and cursor. `send.go`: 10-second timeout, 64 KiB read cap | `TestFailingWebhookDelaysOnlyItself`, `TestPanicDelaysOnlyItsWebhook` | Controlled for a failing receiver. The timeout and cap are untested, [#347](https://github.com/KimNorgaard/margit/issues/347) |
| T6.6 | I | Delivery over TLS without certificate checks | The client uses the default transport and system roots. No `InsecureSkipVerify` in the repository | None | Untested. Plain `http://` URLs are allowed on purpose, for in-cluster receivers |

### B7: operator to pod

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T7.1 | I, D | Anyone on the pod network reads metrics or probes | `cmd/margit-store/admin.go` `adminHandler` serves only `/livez`, `/readyz` and `/metrics`, with no authentication | `TestAdminHandler`, e2e `TestServeWebhooks` (metrics carry no repository, receiver, secret or token names) | Accepted: the deployer restricts the admin listener with a NetworkPolicy ([deployment](deployment.md#networking)) |
| T7.2 | R | A pod's new signing key is published, and the pod crashes before writing its audit event | `serve.go` `publishKeys` writes the event after the key | `TestPublishKeys` | Accepted ([ADR 0026](adr/0026-audit-log.md)) |
| T7.3 | E | `host:admin` reaches every repository | `host:admin` tokens come only from `margit-store token issue` in a pod, or from the scope map | `storageapi` `TestIssueToken` | Accepted ([ADR 0036](adr/0036-storage-api-admin.md)) |

### B8: CLI on the client host

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T8.1 | I | Another local user reads the stored token | `cmd/margit/store.go` `store.write` (mode 0600, directory 0700), `store.load` refuses wider modes, or a Docker credential helper | `TestStoreModes`, `TestStoreRefuses`, `TestDockerHelper` | Controlled |
| T8.2 | I | The token is sent to another host or over plain HTTP | `cmd/margit/host.go` `normalizeHost` (https, or http only on loopback), `target`, `pkg/client` `New` (no redirects) | `TestNormalizeHost`, `FuzzNormalizeHost`, `TestNoTokenForOtherHost`, `client` `TestNoRedirect` | Controlled |
| T8.3 | I | Another git credential helper keeps the token | `cmd/margit/credential.go` `answer`: an ephemeral Bearer credential for git 2.46 and later ([ADR 0046](adr/0046-ephemeral-git-credential.md)) | `TestCredentialGet`, e2e `TestCLIGitCredential` | Accepted for helpers that ignore `ephemeral` and for git before 2.46, as ADR 0046 states. The deployment guide tells users to remove other helpers for margit's hosts |

## Accepted risks

| Risk | Reason |
|---|---|
| Objects no ref reaches stay readable by ID (T1.11) | Git protocol v2 serves any object by ID, and the repository is the read boundary. Purge is [#147](https://github.com/KimNorgaard/margit/issues/147) |
| A bucket writer changes unsigned state (T3.8, T3.9, T3.10) | Signing the manifest, revocations and claims would not stop rollback without a trusted copy outside the bucket. The deployer limits bucket write access |
| A bucket reader reads every repository | The bucket holds no secret, and store-side encryption covers the reader without pod access |
| A revoked token works for up to 10 seconds plus one GET | Pods verify tokens locally and revalidate the revocations every 10 seconds |
| A token key holder mints tokens without an audit event (T4.4) | Tokens are verified locally with HMAC. Token keys are as sensitive as the signing keys |
| A forgery signed with a revoked key before `-before` is endorsed | The operator picks `-before` from the `key revoke` report ([ADR 0031](adr/0031-signing-key-revocation.md)) |
| Private keys without a KMS or HSM (T4.5) | Phase 1. The audit's specialist review decides |
| Plain HTTP from the ingress to the pod (T1.21) | TLS ends at the ingress. A mesh or the cluster network protects the hop |
| A new signing key's audit event can be lost (T7.2) | The key must be published before anything is signed with it |
| `host:admin` is full access (T7.3) | It can issue any repository scope. The API never issues it |
| Unauthenticated admin listener (T7.1) | It serves only probes and metrics, and a NetworkPolicy restricts it |
| Webhook replay (T6.3) | Receivers drop duplicates by event ID |
| Another credential helper keeps the token (T8.3) | margit can't control other helpers. The credential is ephemeral where git supports it |
| A hand edit to `names/` needs a pod restart (T3.14) | Claims are written once. #33 adds detection before claims can change |

## Open items

| Issue | Threats | Title | Severity |
|---|---|---|---|
| [#342](https://github.com/KimNorgaard/margit/issues/342) | T2.6, T2.7 | Contain the `git` subprocess and document the pod `securityContext` | High |
| [#343](https://github.com/KimNorgaard/margit/issues/343) | T3.7 | Detect manifest rollback, freeze, split view and ref rewrites | Medium |
| [#344](https://github.com/KimNorgaard/margit/issues/344) | T1.19 | Limit concurrent fetches, per-principal requests and server timeouts | Medium |
| [#345](https://github.com/KimNorgaard/margit/issues/345) | T6.4 | Don't log webhook URLs | Low |
| [#346](https://github.com/KimNorgaard/margit/issues/346) | T3.13 | Count CAS retries and conflicts | Low |
| [#347](https://github.com/KimNorgaard/margit/issues/347) | T1.3, T1.13, T1.20, T2.2, T2.4, T5.3, T6.5 | Add tests for untested security controls | Low |
| [#336](https://github.com/KimNorgaard/margit/issues/336) | T1.10 | Recheck visibility on the snapshot a Storage API git read serves | Not set |

## Deployer requirements

margit relies on the deployer for:

- Bucket write and delete access limited to the pods and named administrators.
- Store-side encryption and IAM for bucket read access.
- `audit/` under versioning or S3 Object Lock, and the store's access logs, where deletions must be detectable.
- TLS at the ingress, and protection of the ingress-to-pod hop.
- A NetworkPolicy on the admin listener.
- The signing and token key Secrets readable only by the pods.

## Updating this document

Update this document in the same change when a change:

- adds or removes a trust boundary, an asset or an actor,
- changes a control or a test named here,
- closes an open item or accepts a new risk.
