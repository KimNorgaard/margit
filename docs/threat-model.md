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
- Browser sign-in, sessions and private repository pages in `margit-forge` ([ADR 0075](adr/0075-browser-sessions.md)), and the profile a sign-in assigns and the profile page shows ([ADR 0082](adr/0082-forge-profiles.md)).
- Opening, listing, reading, refreshing, describing and closing pull requests, their diffs, and comments on them, through the forge's API ([ADR 0076](adr/0076-pull-request-versions.md)).
- Listing oneself as a reviewer, and finding, assigning and removing reviewers, through the same API ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)).

Out of scope:

- The rest of the forge, and setting a ref policy or merging under one.
- The operator's object store, network and Kubernetes cluster, beyond what margit requires of them.
  Those requirements are listed under [Deployer requirements](#deployer-requirements).
- SSH, planned under Git compatibility.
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

A row whose control is tested only in part names the untested part and the issue that tracks it.

Controls name a file and function.
Tests name a test function, in the control's package unless the path says otherwise.
Every mapping was checked by reading the code and the test at the commit above.
A mapping marked *(unverified)* was not.
The mappings for browser sessions (B9, B10, T3.10a and the session parts of other rows) are newer than that commit.
They were checked by reading the change that built ADR 0075, without removing each control to see its test fail.
The account recovery mappings (B11) were checked by reading the code and tests for [#715](https://github.com/KimNorgaard/margit/issues/715).
The pull request API mappings (B12) were checked in the same way for [#50](https://github.com/KimNorgaard/margit/issues/50), and those of its reviewer routes for [#721](https://github.com/KimNorgaard/margit/issues/721).

## Data flow

```mermaid
flowchart LR
    subgraph user[Client host]
        git[git client]
        cli[margit CLI]
        helpers[credential helpers]
        browser[browser]
        api[Forge API client]
    end
    forge[Web UI and pull request API, margit-forge]
    forgedb[(Forge PostgreSQL)]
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
    archive[(Account recovery bucket)]
    recv[Webhook receivers]
    op[Operator]

    git -- B1 --> http
    cli -- B1 --> http
    cli -- B8 --- helpers
    browser -- B9 --> forge
    api -- B12 --> forge
    forge --> forgedb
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
    op -- B7 --> keys
    op --> store
```

TLS ends at the ingress, and pods serve plain HTTP ([deployment](deployment.md#networking)).
B1 therefore runs from the client to the ingress over TLS and from the ingress to the pod in plain HTTP.
The forge also serves plain HTTP behind an ingress, and calls storage only over HTTPS.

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
| Account bindings and suspensions | Live bucket (`auth/accounts`), recovery bucket (`accounts/`) | Confidentiality, integrity, completeness and freshness |
| Signer keys, which say whose SSH key signed a commit | Bucket (`auth/signer-keys`) | Integrity, freshness |
| Account pin and recovery bucket credentials | Files on storage pods with accounts enabled, pod memory | Integrity of the pin, confidentiality of the static credentials |
| Browser session cookies | Browser | Confidentiality |
| Browser session records and logout markers | Bucket (`sessions/`) | Integrity, presence of the marker |
| Forge secrets (login key, form token key, OIDC client secret, client secret for the session routes) | Secrets, forge pod memory. Storage pods hold the last one too | Confidentiality |
| Reviewer secret | Secrets, forge and storage pod memory | Confidentiality |
| Forge client credential | File named by `-forge-credential-file` of `margit-forge`, forge pod memory | Confidentiality |
| Forge clients, with secret digests and repository IDs | File named by `-forge-clients-file`, storage pod memory | Integrity |
| Pull requests and comments, with the account ID and subject of the opener or author | Forge PostgreSQL | Confidentiality, integrity |
| Host audit events | Bucket (`audit/`) | Integrity, completeness |
| Object store credentials | Workload identity or Secret, pod environment | Confidentiality |
| Webhook secrets | Files named by `-webhooks` | Confidentiality |
| OIDC client secret and scope map | Secret and ConfigMap | Confidentiality, integrity |

## Actors

| Actor | Can do | Trusted for |
|---|---|---|
| Anonymous client | Read public repositories | Nothing |
| Authenticated user or service account | What its token's scopes grant | Its scopes |
| Host admin (`host:admin`) | Create organizations, issue and revoke tokens, suspend and reactivate accounts, read the audit log, verify | Everything, because it can issue any repository scope ([ADR 0036](adr/0036-storage-api-admin.md)) |
| Operator | Configure pods, run `margit-store` in a pod, hold keys | Everything |
| Bucket reader | Read every object | Nothing |
| Bucket writer | Write and delete every object | Nothing, see [question 1](#is-a-bucket-writer-an-attacker) |
| Backup administrator | Set recovery bucket permissions and retention, keep independent evidence | Preservation of account history and evidence outside the live deployment |
| Identity provider | Assert identities and groups | Identities and group membership, as far as the scope map reaches |
| Forge (`margit-forge`) | See its visitors' cookies and ID tokens and its API callers' access tokens, and read as a visitor whose session it serves | Its visitors' read access, and everything its API callers' tokens allow |
| Webhook receiver | Receive push events | Nothing |
| A compromised `git` process | Whatever its UID can do in the pod | Nothing |

## Trust boundaries

| ID | Boundary | Crossing |
|---|---|---|
| B1 | Client to pod | Smart HTTP, Storage API and OIDC login requests |
| B2 | Pod to `git` subprocess | `git upload-pack`, `receive-pack` and Storage API reads, the `pre-receive` hook socket |
| B3 | Pod to live object store | Every GET, PUT, LIST and DELETE |
| B4 | Pod to its keys | Signing and token keys loaded from Secrets |
| B5 | Pod, forge and CLI to identity provider | Discovery, JWKS, the device and authorization-code flows |
| B6 | Pod to webhook receivers | Push event delivery |
| B7 | Operator to pod | Flags, Secrets, `margit-store` commands, the admin listener |
| B8 | CLI on the client host | Token storage and git credential helpers |
| B9 | Browser to forge | Sign-in, logout, repository pages, pull request pages with optional forms to comment, close and edit the description, and optional pages to list oneself as a reviewer and to see, search, assign and remove reviewers |
| B10 | Forge to pod | The session routes under `/-/sessions`, one of which also takes the forge's reviewer secret, Storage API reads with a session's token, the active accounts route with a caller's token and the forge's reviewer secret, and the registration routes with a caller's token, or a browser session and the session secret, and the forge client credential |
| B11 | Pod to separately administered account recovery bucket | Reads of records and retention settings, create-only writes of signed account history using separate credentials |
| B12 | API client to forge | Opening, listing, reading, refreshing, describing and closing pull requests, reading their diffs, adding and listing comments, and listing, finding, assigning and removing reviewers, with an access token |

## The audit plan's questions

### Is a bucket writer an attacker?

Yes, and margit defends against one only in part.

What margit defends is the authenticity of what it signs.
A bucket writer can't forge a WAL entry, an audit event or an endorsement, because readers verify both signatures before decoding and trust only key IDs from configuration ([Spec 7](spec/07-signatures.md#6-trust)).
Adding a key to `auth/signing-keys` doesn't make it trusted.
An entry can't be moved to another repository or sequence number, because its repository ID and `seq` must match its key.
A browser session record can't be forged, changed or moved to another ID either, because it carries a MAC by a token key and names its own ID.

What margit doesn't defend is the state it doesn't sign.
The manifest, `auth/revocations`, name claims and organizations carry no signature.
A bucket writer can:

- roll a manifest back to an older one, freeze it, or show different pods different manifests,
- move refs to any commit whose objects are in the bucket, without a WAL entry,
- change a repository's visibility to public,
- remove revocations, re-enabling revoked tokens that haven't expired,
- delete a logout marker, which makes the session usable again until it expires, or create one, which ends a session,
- point a name at another repository,
- delete audit events, WAL entries and packs, and through the manifest steer GC into deleting more.

Spec 9 [§11](spec/09-auth.md) and Spec 11 [§9](spec/11-audit-log.md#9-what-an-audit-log-cannot-prove) state this.
margit accepts these, and the deployer limits bucket write access to the pods and named administrators.
Since [ADR 0052](adr/0052-signed-state-hash.md), each WAL entry signs the refs, default branch and visibility its manifest holds, and a pod checks every manifest it serves against the entry at its `seq`.
A pod accepts a forged state only at or above the highest `seq` it has seen, and only when the entry at that `seq` signs the state or carries no hash.
That leaves an earlier state rolled back to on a pod that hasn't seen the newer one, a losing writer's signed entry, and a head entry written before the change.
Verify's replay finds most of these later, and [ADR 0052](adr/0052-signed-state-hash.md) lists the ones it can't.
A freeze, and a split view in which each pod sees only its own history, stay undetected, because detecting them needs a copy of the state outside the bucket.

### Is a bucket reader an attacker?

Yes, against confidentiality only.

Bucket read access reads every repository, private ones included, and every object no ref reaches.
It also reads WAL metadata (subjects, account IDs, token IDs, request IDs), browser session records (subjects, scopes, secret digests) and the host audit log.

Bucket read access alone can't become write access or a credential.
The bucket holds no secret: signing and token keys, webhook secrets, the OIDC client secret and the store credentials all live outside it.
Public signing keys and token IDs are in the bucket, and neither lets a reader sign or authenticate.
A session record holds the SHA-256 digest of a random 32-byte secret, which doesn't reveal the cookie.
The session routes take that digest, so a bucket reader who also has the forge's client secret can read as every user with a live session (T10.6).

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
| T1.3 | S | A revoked token | `internal/authn/token/revocations.go` `RevocationCache.Revoked`: revalidates after 10 seconds, fails when it can't | `TestRevocationCache`, `TestAuthenticateRevocationsUnreadable`, `internal/transport/smarthttp` `TestAuthorize`, `storageapi` `TestAuthenticateFails` | Controlled. A revoked token works for up to 10 seconds plus one GET, which is accepted |
| T1.4 | S | A forged OIDC ID token, or one with the wrong issuer, audience, algorithm, nonce or time | `internal/authn/oidc/verify.go` `Provider.Verify`, `claims.check`, `CheckAlgorithms` | `TestVerifyRefused`, `TestCheckAlgorithms`, `TestBrowserRefused` | Controlled |
| T1.4a | S | A stolen ID token is exchanged for a margit token while it is valid. The exchange keeps no replay table, and the device flow has no nonce | `claims.check` bounds `iat` to 10 minutes and enforces `exp` | `TestVerifyRefused` | Accepted: an ID token is a bearer credential for its lifetime, and revoking the subject ends every token issued from it |
| T1.5 | S | Subject collision across issuers, or the old `oidc:<sub>` form | `verify.go` `Discover` (issuer-keyed subject), `internal/authn/token/authenticator.go` `Authenticate` | `TestAuthenticateRefused` ("legacy OIDC"), `TestVerifyRevoked` | Controlled |
| T1.6 | S | Login CSRF, or a forged login cookie | `internal/authn/oidc/browser.go` `callback` (constant-time state compare), `internal/authn/token/login.go` `OpenLogin` | `TestBrowserRefused`, `TestOpenLoginRefused`, `FuzzOpenLogin` | Controlled. A mismatched `state` keeps the cookie, so a forged callback can't abort a login |
| T1.6a | I | The token the browser callback displays leaks through a cache, a frame, a referrer or IdP text | `browser.go`: `no-store`, `no-referrer`, `DENY`, `nosniff`, `default-src 'none'; frame-ancestors 'none'`, no IdP text. The login cookie is `__Host-`, `Secure`, `HttpOnly`, `SameSite=Lax`, 10 minutes | `TestBrowserLogin` (headers and cookie attributes) | Controlled |
| T1.6b | S | An issuing host's clock runs ahead, so a token's ULID lands after a subject revocation's cut-off, or a writer drops a revocation early | 1-minute skew bound in `token.go` `Verify`, 367-day pruning in `revocations.go` | `TestVerifyRefused` ("issued ahead") | Accepted beyond 1 minute: the deployer keeps pod and operator clocks in sync ([Spec 9 §11](spec/09-auth.md)) |
| T1.6c | E | A sign-in for an approval ends in an access token, or in a confirmation for somebody without access | `internal/authn/oidc/browser.go` `callback`, `approval.go` `approve`: the login state's version selects the ending, and the access check, one `ReviewGrant` event and the account confirmation come before the `__Host-` cookie | `TestApprovalCallback`, `TestApprovalCallbackRefused`, `TestSignInAccountsFail`, `TestOrdinaryLoginBesideApprovals` | Controlled |
| T1.6d | T, E | Repository text on the approval page runs as script on storage's origin, or hides or disguises what the person approves | `internal/transport/reviewpage`: `html/template` escapes every value, refs, the subject and binary paths are shown in ASCII, tabs, spaces at the end of a line and invisible characters in the patch are shown as marked escapes, each line of the patch has a number, the security policy allows no script and only the page's own style, and the page can't be framed. The page has no form unless the data holds the whole patch | `TestWrite`, `TestWriteHostileText`, `TestWriteNames`, `TestWritePatchLines`, `TestWritePatchSpace`, `TestWriteRefused`, `TestWriteFails`, `TestBinaryFiles` | Controlled, except that letters in the patch can look alike, and right-to-left letters there can change the order in which a line is shown |
| T1.6e | S, I, E | A request to the approval routes shows a version to somebody without access, shows another version than the sign-in was for, or approves something that the person didn't confirm on the page | `internal/transport/reviewpage/handler.go`: `approve` takes exactly five well-formed parameters and looks nothing up, `confirm` takes the person and the version only from the verified confirmation and ignores every other credential, every refusal for the repository is the same page, and Git takes a read slot. `submit.go`: `submit` takes a form only from storage's own origin, compares it with the confirmation and the checked account, and leaves the refs and commits to the comparison with the registration. Every attempt checks access and expiry again and refuses a patch that the page can't show, and the operation ID from the cookie makes a second send a replay | `TestApprove`, `TestApproveRefused`, `FuzzParseVersion`, `TestConfirm`, `TestConfirmCookie`, `TestConfirmRefused`, `TestConfirmNoAccessSame`, `TestConfirmBusy`, `TestSubmit`, `TestSubmitOrigin`, `TestSubmitForm`, `TestSubmitCookie`, `TestSubmitAccess`, `TestSubmitPatchNotShown`, `FuzzParseForm`, `TestApproveRequirePatch` | Controlled |
| T1.6f | S, E | The approval routes run without account checks, or the forge gets the confirmation cookie because it shares storage's host | `cmd/margit-store/review.go` `checkReviewForgeURL`: the routes are off by default, and the pod doesn't start with `-review-forge-url` unless OIDC and accounts are on and the hosts differ, whatever their ports. `internal/origin` compares them as a browser does, and refuses a host that a browser could read as another one. `approvalError` turns only a refusal into one, and any other error denies access as undecided | `TestReviewForgeURLFlag`, `TestParseRefused`, `FuzzParse`, `TestSameHost`, `TestApprovalError`, `TestReviewSignIn`, `TestReviewSignInRefused`, `TestReviewOff`, `TestReviewAccountsClosed` | Controlled. A pod without the flag, such as an older one, refuses the login state and issues no token |
| T1.7 | E | Scope escalation: an unparseable scope, scopes on an anonymous principal, `host:admin` through the API | `internal/authz/builtin/builtin.go` `Check`, `grants`, `internal/transport/storageapi/tokens.go` `issueToken` | `TestCheck`, `TestCheckScope`, `storageapi` `TestIssueToken` | Controlled |
| T1.8 | I | A refused client learns which repositories exist | `internal/transport/smarthttp/smarthttp.go` `ServeHTTP`, `internal/transport/storageapi/storageapi.go` `check`: authorize before acting on a missing name | `smarthttp` `TestVisibility`, `TestAuthorize`, `storageapi` `TestGetRepo` | Controlled |
| T1.9 | I | Smart HTTP serves a repository that turned private during the request | `smarthttp.go` `recheck` on the snapshot git serves | `TestTurnedPrivate` | Controlled |
| T1.10 | I | A Storage API git read serves a repository that turned private during the request | `internal/transport/storageapi/git.go` `(*handler).recheck` authorizes again, as private, when the snapshot `Cache.Read` serves isn't public | `storageapi` `TestTurnedPrivate` | Controlled |
| T1.11 | I | A reader fetches objects no ref reaches, from deleted or rewritten refs | None | None | Accepted, [SECURITY.md](../SECURITY.md#data-exposure) |
| T1.12 | T | A push leaves a ref state git would refuse after `pre-receive` | `internal/usecases/push/push.go` `checkNames`, `checkTypes`, `checkConnected` | `push` `TestRefused`, `smarthttp` `TestPushRefused`, `TestPushShallowRoot` | Controlled |
| T1.13 | T | A push carries malformed objects | `internal/transport/smarthttp/git.go` `git`: `receive.fsckObjects=true` | `TestPushMalformedObject`: no author email, bad timezone, a `.git` tree entry, a zero-padded mode | Controlled |
| T1.14 | E | A refused push learns which refs exist | `push.go` `Commit`: admission runs before any manifest read | `push` `TestAdmissionDenies` | Controlled |
| T1.15 | R | An action has no attributable actor, or a client sets its own request ID | `internal/requestid/requestid.go` `Middleware`, `push.go` `Commit`, `storageapi.go` `call.actor` | `TestMiddlewareIgnoresClientID`, `TestPushRecordsActor`, `storageapi` `TestCreateRepo` | Controlled |
| T1.16 | E | A name reaches outside its namespace: path traversal, the reserved `api` organization | `internal/names/names.go` `CheckOrg`, `CheckRepo` | `TestCheckOrg`, `TestCheckRepo`, `internal/org` `TestReadInvalidName` | Controlled |
| T1.17 | D | Oversized requests: token, header, cookie, form, JSON, fetch and push bodies, gzip bombs | `token.go` `MaxLen`, `authenticator.go`, `login.go`, `oidc/handler.go` `readForm`, `storageapi.go` `decode`, `smarthttp.go` `readBody` and `maxPush` | `TestVerifyRefused`, `TestAuthenticateRefused`, `TestOpenLoginRefused`, `TestExchangeRefused`, `TestBodyRefused`, `TestRequestBody`, `TestPushBody` | Controlled |
| T1.18 | D | Many or slow pushes | `smarthttp.go` `acquire` (`-max-pushes`, 30-second wait, 429), `idleReader` | `TestPushRefusedWhenFull`, `TestPushWaitsForSlot`, `TestPushBodyIdle` | Controlled |
| T1.19 | D | Many concurrent fetches, Storage API browse reads, registrations, approvals or merges on one pod | `smarthttp.go` and `storageapi/git.go` `read` (`-max-reads`, taken under the shared lock for the git process only, 30-second wait, 429) | `TestFetchWaitsForReadSlot`, `TestFetchRefusedWhenReadsFull`, `TestPushTakesNoReadSlot`, `TestReconcileTakesNoReadSlot`, `TestBrowseTakesReadSlot`, `TestRegisterTakesReadSlot`, `TestApproveTakesReadSlot`, `TestMergeTakesReadSlot` | Controlled. One principal can fill a pod's slots, see T1.19c |
| T1.19a | D | Slow clients: a reader that stops reading a response, a body that stalls, an idle keep-alive connection | `internal/writedeadline` (60 seconds without progress, set before each 64 KiB, and the time to send a third of the send buffer and 64 KiB at 256 KiB per second, at least 250 milliseconds, once `Tighten` runs because a push, reconcile or cache check waits for the repository's lock, [ADR 0065](adr/0065-cache-lock-waits.md), [ADR 0067](adr/0067-tight-deadline-and-send-buffer.md)), `flushWriter` stops git on a failed write, `idleReader` and `storageapi.go` `decode` (408), `oidc/handler.go` `readForm`, `closeUnread`, `IdleTimeout` 120 seconds ([ADR 0050](adr/0050-read-and-request-limits.md)) | `TestStalledClient`, `TestStalledClone`, `TestFlushWriterCancels`, `TestBodyIdle`, `TestExchangeBodyIdle`, `TestUnreadGETBody`, `TestUnreadBody`, `TestExchangeUnreadBody`, `TestServeHTTPIdleTimeout`, `TestSlowCloneWhilePushWaits`, `storageapi` `TestStreamTightensForPush`, `TestTightenBlockedWrite`, `TestTightDeadline` | Controlled. A client that keeps sending a few bytes a minute holds its connection. A reader holds it only above about 16 to 25 KiB per second, depending on the send buffer, because Linux wakes a blocked write only when about a third of the buffer is free ([ADR 0069](adr/0069-slow-readers-under-the-stall-deadline.md)). A slower reader can lose its connection once the response is larger than the socket buffers hold, and the ingress bounds connections per address. After a push, a slow reader delays other requests for the repository on its pod by at most its remaining bytes at about 128 KiB per second, plus the time git spends producing them |
| T1.19b | D | A push with a huge number of refs, or many registrations, approvals, merges or merge cancellations while compaction is behind, which every pod must then read in the manifest | `internal/wal/push.go` `checkSize` (`MaxManifestSize`, 2 MiB) for pushes, registrations and approvals, and `checkEntrySize` there for merges and their cancellations, before any upload ([ADR 0107](adr/0107-merge-manifest-cap.md)). `internal/usecases/push/push.go` `checkNames` compares the refs in time linear in their number | `TestPushManifestSize`, `TestPushManifestSizeAfterRebase`, `TestRegisterManifestSize`, `TestRegisterManifestSizeAfterConflict`, `TestApproveManifestSizeOverlap`, `TestMergeManifestSize`, `TestMergeManifestSizeAfterConflict`, `TestWithdrawUnlimited`, `storageapi` `TestRegisterManifestTooLarge`, `TestApproveManifestTooLarge`, `TestMergeManifestTooLarge`, `decide` `TestCancelMergeBelowMaintenanceLimits`, `push` `TestCheckNamesManyRefs` | Controlled. Withdrawals have no cap ([ADR 0106](adr/0106-approval-manifest-cap.md)), so a reviewer or an admin can still grow the manifest with them while compaction is behind |
| T1.19d | D | A small pack with huge commit messages or trees makes a Storage API response use gigabytes | `internal/transport/storageapi` `maxPage`: a tree, a commit list, a compared file list or a WAL list is built from at most 8 MiB, or from one WAL entry if that is larger. `compare.go` `maxPatch`: a patch has at most 10 MiB. `storageapi.go` `send` (`maxWaiting`): finished responses over 64 KiB that wait for their clients hold at most 256 MiB, and more get 429 | `TestTreeBytes`, `TestCommitBytes`, `TestWALBytes`, `TestWaitingResponsesBound` | Controlled. Slow clients can use up the 256 MiB, and other large Storage API responses then get 429. Git and small responses are unaffected |
| T1.19c | D | Request floods from one client address or one principal | Ingress limits per address (deployer). Read and push slots bound the pod's git processes | None | Accepted until "Quotas and limits" in [features.md](features.md#later) |
| T1.20 | I | Tokens, `Authorization` headers, login cookies, keys, the OIDC client secret or store credentials in logs and error messages | No log call writes headers, tokens or keys | `smarthttp` `TestCredentialsNotLogged` (Bearer, Basic and cookie on refused, failed and denied requests), `storageapi` `TestCredentialsNotLogged`, `oidc` `TestExchangeRefused`, `token` `TestAuthenticateRefused` (no credential in the error) | Controlled |
| T1.20a | I | Private repository names and user emails in logs | Request logs carry the route's pattern and not the path, and the subject and token ID of a refused token or denied request. Some, such as those for denied requests, also carry the ID of a repository the server resolved. The error text of a failed request can still name the repository, a file or a ref. Browser login logs the subject and email. Metrics carry no repository names | `smarthttp`, `storageapi`, `oidc` and `webui` `TestPathsNotLogged` (route field), e2e `TestServeWebhooks` (metrics) | Accepted: logs are operator data, and the operator can read every repository anyway |
| T1.21 | I | Traffic between the ingress and the pod is plain HTTP and carries bearer tokens | None in margit | None | Accepted: the deployer's network or a service mesh protects that hop |
| T1.22 | E | A caller without `host:admin`, or an administrator who was suspended meanwhile, suspends or reactivates an account through the API | `internal/transport/storageapi/storageapi.go` `routes` (signed-in caller and `HostAdmin`), `internal/accounts/administrator.go` `checkActor` against the generation each write replaces | `storageapi` `TestAccountAdminRefused`, `TestAccountAdminErrors`, `margit-store` `TestServeAccountsAdministrators` | Controlled |
| T1.23 | D | Many concurrent suspensions and reactivations each load the account directory, up to 8 MiB, or caller lookups keep an administrator from suspending an account | `internal/transport/storageapi/accountadmin.go` `changeAccount` (2 slots per pod, apart from those of caller lookups, 30-second wait, 429) | `storageapi` `TestAccountAdminOverload`, `TestAccountAdminDuringLookups` | Controlled. Host admins can fill the slots of a pod with their own requests |
| T1.23a | S | Someone registers another person's public SSH key, or replays a proof given to another server or by another person, and shows up as the signer of their commits | `internal/transport/storageapi/signerkeys.go` `addSignerKey` (a signature by the key over this server's URL and the caller's account), `internal/signerkeys` `Add` (a fingerprint has one owner for good) | `storageapi` `TestSignerKeysRefused`, `TestSignerKeys`, `signerkeys` `TestAddAndRemove`, `margit-store` `TestServeSignerKeys` | Controlled |
| T1.23b | S, E | A stolen token, a compromised forge or a CI job adds a signer key for the token's owner, or removes one | `internal/authz/builtin/builtin.go` `Check` (`WriteSelf` needs a human with a `write` scope, and browser sessions only read), `accounts` `ActorAccount` (a live check of the account) | `builtin` `TestCheck`, `accounts` `TestActorAccount`, `margit-store` `TestServeSignerKeys` | Accepted for a stolen token with a `write` scope, which can add the thief's key. The key stays after the token is revoked, so the [deployment guide](deployment.md#signer-keys) tells operators to check for one |
| T1.23c | I | A caller finds out whether someone else has registered a key | `signerkeys.go` `removeSignerKey` (the same 404 for another account's key and an unknown one), `addSignerKey` (409 only after the proof) | `storageapi` `TestSignerKeys` | Controlled |
| T1.23d | D | Many requests each read the account directory and the signer keys, or one account fills the object | `signerkeys.go` `withSigner` (4 slots per pod, 30-second wait, 429), `internal/signerkeys` `Add` (50 keys and 200 ever per account, 4 MiB in all, and removing always works) | `storageapi` `TestSignerKeysOverload`, `signerkeys` `TestLimits` | Controlled. About 40 colluding accounts could fill the object |
| T1.23e | S, T | Someone makes a commit or tag look signed by another person, with a changed object, an added signature header, a signature from another namespace or a signed tag under another name | `internal/sshsig/object.go` `VerifyCommit`, `VerifyTag` (stricter than git), `internal/transport/storageapi/signatures.go` `result` (the state never depends on a name or email address) | `sshsig` `TestVerifyObject`, `TestAgainstGit`, `FuzzVerifyObject`, `storageapi` `TestCommitSignatures`, `TestListTags` | Controlled. An author name can still be anyone's, so a client has to show the signer apart from it |
| T1.23f | I | An anonymous reader of a public repository links the commits of one person across keys | `signatures.go` `result` (no `account_id` without a token) | `storageapi` `TestCommitSignatures`, `TestListTags` | Controlled. The fingerprint in each signature is public with the commit |
| T1.23g | D | Requests for signatures make a pod read and check many or large objects | `signatures.go` `objects` (8 MiB for each request, in a read slot), `listTags` (the same bound on the bytes that it checks, counted for each ref), `loadSigners` (2 seconds), `internal/signerkeys` `Owners` (one read at a time) | `storageapi` `TestSignaturesBudget`, `TestSignaturesUnavailable`, `signerkeys` `TestOwnersShareOneRead` | Controlled |
| T1.24 | T, E | A caller with `write` force-pushes, deletes or directly moves a branch that a ref policy protects, merges into it without the approvals or successful checks it requires, or races a policy change or a new check result | `push.go` `checkPolicy` and `recheck`, `internal/admission/policy/refs.go` `CheckRefs` and `CheckMerge`, `internal/usecases/decide/merge.go` `check` in every attempt | `policy` `TestCheckRefs`, `TestCheckMerge`, `decide` `TestMergeRefused`, `TestMergeLostCAS`, `TestMergeRequiredChecks`, `TestMergeChecksLostCAS`, `TestMergeUnreadableCheck`, `push` `TestRefPolicy`, `TestRetryRefPolicy`, `storageapi` `TestMergePolicy`, `wal` `TestWriterKeepsRefPolicy`, `smarthttp` `TestPushRefPolicy`, `TestPushAfterCheckSuccess` | Controlled for pushes and merges. No release can set a policy yet ([ADR 0093](adr/0093-ref-policy.md)) |
| T1.25 | I | A reader of the WAL, an error, a log line or a verify report learns which forge cancelled a merge, or which merge it was | `internal/transport/storageapi/wal.go` `toWALEntry` shows the actor `forge` and no body, `internal/wal/wal.go` `checkBody` refuses the actor of a forge in every other entry, and the errors of `decodeEntry` there and of `CancelMerge` in `internal/wal/decide.go` hold no value from the entry or binding except the repository ID ([ADR 0101](adr/0101-forge-cancellation-actor.md)) | `storageapi` `TestCancelMergeLeaks`, `TestWALMerge`, `TestWALCancelMergeCorrupt`, `TestVerifyRegisterCorrupt`, `wal` `TestMergeRefused`, `TestForgeActorReserved`, `TestCancelMergeRefused` | Controlled |

### B2: pod to `git` subprocess

`git` parses attacker-controlled packs and requests in the pod that holds the keys, the store credentials and every tenant's cache.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T2.1 | E | A client influences git's environment or configuration | `internal/gitexec/gitexec.go` `Command`: environment built from scratch, `GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_NO_REPLACE_OBJECTS`. `smarthttp/git.go` `git`: `GIT_PROTOCOL` only through a pattern | `TestEnvironment`, `smarthttp` `TestAdvertisement`, `push` `TestReplaceRefsIgnored` | Controlled |
| T2.2 | E | A refname, revision or path read as a command-line option | `internal/transport/storageapi/git.go` `validRevision`, `--end-of-options` and `--` on every call. Smart HTTP sends refs only in the protocol stream | `storageapi` `TestRevisions`, `TestBlob`, `TestListCommitsRefused`, `TestCompareRefused` | Controlled. `--end-of-options` backs up `validRevision`, which refuses every revision that starts with `-` first, so no test can fail on it alone |
| T2.3 | S | A process other than this push's `receive-pack` calls the hook socket | `internal/transport/hook/hook.go` `Server.Register` (random push ID), `Server.answer`, `push.quarantine`, `Server.handle` (10-second request deadline). `.run/` is mode 0700 (`serve.go` `prepareCacheDir`) | `hook` `TestRefused`, `TestOneCallPerPush`, `TestRequestWait`, `cmd/margit-store` `TestPrepareCacheDir` | Controlled against other UIDs. A process with the server's UID can read the socket's directory, see T2.6 |
| T2.4 | I | A push reads another repository's objects through alternates or the cache path | `push.go` `objectEnv` (the repository's own `objects` only), `internal/cache/cache.go` `acquire` (ULID-only paths), `prune` (removes `objects/info`) | `push` `TestQuarantine`, `cache` `TestRepoIDRefused`, `TestPackKeyRefused`, `TestReconcileReplacesFiles`, `TestReconcileRemovesAlternates`, `smarthttp` `TestRepositoriesShareNoObjects` (fetch, ref and thin pack by another repository's object ID), `storageapi` `TestBrowseOtherRepositorysObjects` | Controlled |
| T2.5 | T | A cache file left by a killed process or a crash is trusted | `cache.go` `prune`, `writeFile` (size and SHA-384 before rename), `Clean` at startup | `TestReconcileReplacesFiles`, `TestDownloadFailures`, `TestClean`, `TestServeCleansCache` | Controlled |
| T2.6 | E, I | A bug in `git` gives an attacker code execution in the pod. `git` runs as the server's UID, so without containment it can read the signing and token key files, other repositories' caches, the push spool and `/proc/<server pid>/environ`, which holds static store credentials when they are set | `margit-store git-sandbox` ([ADR 0049](adr/0049-git-sandbox.md)): `internal/gitexec/sandbox_linux.go` (seccomp allows only `AF_UNIX` sockets, Landlock allows the repository directory, system directories and the hooks), `cmd/margit-store/serve.go` `probeSandbox` (refuse to start). `gitexec.go` `Open` reads files git wrote through `os.Root` and refuses symlinks and non-regular files. `compact.go` `pack` refuses a hash that isn't lowercase hex. Only `receive-pack` gets write access to the cached repository and the hooks (`gitexec.Push`, `smarthttp/git.go` `git`, [ADR 0071](adr/0071-git-read-paths-and-process-groups.md)) | `gitexec` `TestSandboxLayers`, `TestOpen`, `TestCommandArgs`, `smarthttp` `TestOnlyPushWritesOrRunsHooks`, `push` `TestQuarantine`, `TestQuarantineEscape`, `compact` `TestPackBadHash`, `cmd/margit-store` `TestProbeSandbox` | Controlled. A compromised `receive-pack` can still write its own repository's cache, which this pod then serves to that repository's readers, and commit refs to missing or forged objects to the bucket, which breaks that repository on every pod ([ADR 0068](adr/0068-compromised-git-during-a-push.md)). `margit admin verify --git` finds such refs and forged indexes afterwards, unless the pack also exploits the `git` that checks it ([ADR 0073](adr/0073-git-check-in-verify.md)). Any compromised `git` can read `/usr`, `/bin`, `/lib` and `/lib64`. Before Landlock ABI 6 (Linux 6.12) it can signal the server and reach abstract Unix sockets, and before ABI 9 any pathname Unix socket its UID can reach, including the hook socket, which refuses a call without the push ID (T2.3) |
| T2.7 | D | A `git` process uses unbounded CPU, memory, processes or file descriptors, or runs forever | `gitexec.go` `Command` (process group killed on cancel), `sandbox_linux.go` `installSeccomp` (`setsid` and `setpgid` fail, so no process leaves the group, [ADR 0071](adr/0071-git-read-paths-and-process-groups.md)), `sandbox.go` `limit` (`RLIMIT_CPU` from `-git-max-cpu`, `RLIMIT_DATA` from `-git-max-memory`, `RLIMIT_NOFILE` 4096), `memoryConfig` (git's delta search, 50 MiB files and 4 windows of 100 MiB), Storage API `gitTimeout` (30 seconds), one git check of verify at a time (`storageapi.go` `handler.checking`), which never reads a stored index (`gitcheck.go` `reindex`), stderr cap. The pod's pids and memory limits ([deployment.md](deployment.md#git-sandbox)) | `TestCancelKillsGroup`, `TestExitKillsGroup`, `TestSandboxKeepsGroup`, `TestSandboxLimits`, `TestDeltaMemory`, `TestRunErrorCapped`, `smarthttp` `TestPushCompressionBomb`, `TestPushDeepTree`, `cmd/margit-store` `TestGitLimitFlags`, `storageapi` `TestGitTimeout`, `TestVerifyGitOneAtATime`, `TestVerifyGitLoopingIndex`, `TestVerifyGitHostileIndex` | Controlled for an honest `git` that a hostile pack drives into a loop or a large allocation. A compromised `git` can fork or use shared memory that the rlimits don't count, which only the pod's pids and memory limits bound. `index-pack` holds a pushed commit, tree or delta result whole, so each push can use up to `-git-max-memory`. Smart HTTP `upload-pack` and `receive-pack` have no wall-time bound, because a large clone over a link above about 16 to 25 KiB per second may take hours. The git check of verify has none either, needs `host:admin`, and ends when the client disconnects. A client that stops reading stops git after 60 seconds, or sooner while a push, reconcile or cache check waits for the repository's lock (T1.19a) |
| T2.8 | I | `git` inherits file descriptors | Go's `os/exec` passes only 0 to 2, and no code sets `ExtraFiles` | `TestInheritsOnlyStdio` | Controlled |
| T2.9 | D | Fetches of large repositories fill the cache disk, or evict other tenants' repositories | `internal/cache` eviction under `-cache-max-bytes` ([ADR 0037](adr/0037-cache-eviction.md)). Push spool bounded by `-max-pushes` times 2 GiB | `TestEvictLeastRecentlyUsed`, `TestEvictLargerThanBudgetFirst`, `TestConcurrentReconcilesReserve` | Controlled for the disk. Thrashing between tenants is accepted |
| T2.9b | D | A principal with push access fills the bucket, with pushes that commit or with pushes that fail after their upload | A failed push leaves at most its pack, its index and six WAL entries, one for each try after a lost race, and GC deletes them after 7 days. A push body is at most 2 GiB, and `-max-pushes` bounds the pushes at once on a pod | `TestOrphanedUploads` (e2e) | Accepted until "Quotas and limits" in [features.md](features.md#later) |
| T2.10 | T | `git` skips the `pre-receive` hook, for example on a `noexec` cache volume, and acknowledges a push that margit never commits | `internal/transport/hook/hook.go` `Listen` runs a probe from the hooks directory and refuses to start when it can't. [deployment.md](deployment.md#volume-type) requires an exec-capable volume. A hook that stops running later fails the push, because `smarthttp.go` `receivePack` fails a request whose hook never called back when git moved the cache's refs | `TestProbeRefusesNoExec`, `TestProbeRemoved`, `smarthttp` `TestPushHookMissing` | Controlled |
| T2.11 | I | Packs that compaction replaced and GC deleted from the bucket stay in a pod's cache or in old bucket versions | `internal/cache/cache.go` `prune` removes replaced packs when the pod next reconciles the repository, and eviction and startup remove the rest. [deployment.md](deployment.md) tells operators to leave versioning off or expire noncurrent versions | `TestReconcileReplacesFiles`, `TestServeCleansCache` | Accepted: a pod that gets no request for the repository keeps the packs. Compaction keeps every object of a live repository ([ADR 0029](adr/0029-compaction-and-gc.md)), so this exposes no more than T1.11 |

### B3: pod to object store

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T3.1 | S, T | A bucket writer forges a WAL entry | `internal/wal/read.go` `Read`: verify before decode. `internal/signing/verifier.go` `Verifier.check`: both algorithms, trusted key IDs only | `wal` `TestReadSignatures`, `signing` `TestVerifyRejects`, `TestVerifyOnlyOneKeyTrusted` | Controlled |
| T3.2 | T | A bucket writer moves a signed entry to another repository or sequence number | `read.go` `Read`: repository ID and `seq` must match the key, signature scoped to the repository | `TestReadWrongPlace`, `TestReadScope` | Controlled |
| T3.3 | T | A pack, index, entry or checkpoint is corrupted or replaced, with the manifest unchanged, or the manifest is corrupted | `read.go` `Read`, `internal/checkpoint/checkpoint.go` `Read`, `cache.go` `download`: size and SHA-384 from the manifest. `internal/cache/check.go` `Check` compares cached files again once an hour ([ADR 0061](adr/0061-cache-checks.md)). `manifest.go` `Decode` checks the manifest's own checksum ([ADR 0060](adr/0060-corrupt-metadata.md)) | `TestReadCorrupt`, `checkpoint` `TestReadErrors`, `cache` `TestDownloadFailures`, `TestCheckRepairs`, `manifest` `TestFlippedBits` | Controlled in the bucket. A file that changes on a pod's disk is used until the next check |
| T3.4 | S, T | A bucket writer forges or changes an audit event | `internal/audit/audit.go` `Read`: 64 KiB cap, verify before decode, ID equals key | `TestReadTampered`, `TestReadWrongKey`, `TestReadTooLarge` | Controlled |
| T3.5 | S, T | A forgery signed with a revoked key, or an endorsement forged, moved to another scope or deleted | `internal/signing/endorsement.go` `Verifier.endorsed`, `loadEndorsement` (verified, scope and key ID checked, no self-endorsement), `verifier.go` `check` | `TestVerifyEndorsementRejects`, `TestVerifyEndorsed`, `TestVerifySecondRevocation` | Controlled. A deleted endorsement fails its scope closed, after a restart, because a pod caches endorsements it loaded. Forgeries dated before `-before` are accepted |
| T3.6 | T | A bucket writer stores a format a pod misreads | Schema version checks in the manifest, name claim, key set, revocations, checkpoint, endorsement, organization, lease and cursor decoders | `manifest` `TestSchemaVersion`, `names` `TestRead`, `signing` `TestDecodeSchemaVersion`, `TestDecodeEndorsementSchemaVersion`, `token` `TestDecodeRevocationsSchemaVersion`, `checkpoint` `TestSchemaVersion`, `org` `TestInvalid`, `lease` `TestSchemaVersion`, `eventbridge` `TestAdvanceSchemaVersion` | Controlled |
| T3.7 | T, S | A bucket writer rolls a manifest back, freezes it, shows pods different manifests, rewrites refs without an entry, removes review state, changes or removes a ref policy, or drops, reorders or replays whole signed entries | `internal/wal/guard.go` `Guard.Read` ([ADR 0052](adr/0052-signed-state-hash.md)): refuses a `seq` below the pod's high-water `seq`, a state that differs from the `state_sha384` the head entry signs, and review state, or its absence, that doesn't match the head entry's `review_sha384` ([ADR 0089](adr/0089-review-index.md)). It does the same for the ref policy and `ref_policy_sha384` ([ADR 0093](adr/0093-ref-policy.md)). The cache, both lookups, the upload-pack target, the settings use cases and the writer's read-back read through it, and `cache.go` `Read` serves no cached copy below the high-water `seq`. `storageapi/replay.go` replays the WAL backward in verify, and `storageapi/verify.go` `chain` reports the same mismatch | `wal` `TestGuardRead`, `TestPushRetryForged`, `TestCheckReviewHash`, `TestGuardChecksRefPolicy`, `cache` `TestReadBelowHighWater`, `TestReconcileRefusesForged`, `smarthttp` `TestForgedManifest`, `storageapi` `TestForgedManifest`, `TestVerifyReplay`, `TestVerifyReviewHash`, `TestVerifyRefPolicyHash` | Controlled for a rollback below the highest `seq` a pod has seen, for a state the entry at the manifest's `seq` doesn't sign, and for removed review state while that entry has a `review_sha384`, and for a changed, added or removed ref policy that the entry doesn't sign. Pods check only that entry, so dropped, reordered or replayed entries below it are found only when an operator runs verify. Accepted, as ADR 0052 lists: a rollback to a `seq` a pod hasn't passed, a losing writer's entry at the newest `seq` or with the same state below it, a head entry without a hash, a freeze and a split view. The swap of the head entry for a losing writer's entry, which ADR 0052 lists, also hides removed review state if that entry has the same state and no `review_sha384`. With mixed versions, a pod from before the check can accept a manifest without its review state and commit on top. Verify finds neither. No release can enable review yet, and ADR 0087 lets an operator enable it only when no such older pod runs. The same limits apply to a ref policy, which no release can set yet, but verify finds a policy that changes between two entries without a `SetRefPolicy` entry |
| T3.8 | I, E | A bucket writer flips visibility, removes revocations, repoints a name or deletes audit events or logout markers | Visibility is part of the signed state, so the controls of T3.7 cover it. None for the rest | `smarthttp` `TestForgedManifest`, `storageapi` `TestForgedManifest` | Controlled for visibility as far as T3.7. Accepted for the rest, see [question 1](#is-a-bucket-writer-an-attacker) |
| T3.9 | D | A bucket writer stores a huge manifest, claim, key set, revocations object or browser session record | None. These readers use an unbounded `io.ReadAll`. For a session record that is only GC, because exchange and logout read at most 4 KiB | None | Accepted: a bucket writer can already stop every pod, by deleting `auth/signing-keys` (pods refuse to start) or `auth/revocations` (every authenticated request fails). A pusher who grows the manifest is T1.19b |
| T3.10 | T | GC deletes live data because a bucket writer edited a manifest or deleted a claim | `internal/gc/gc.go`: 7-day retention, skips repositories whose manifest is unreadable or has no checksum, deletes no unnamed repository while a claim is unreadable, names a missing repository or repeats an ID, never lists `audit/`, `names/`, `auth/`, `orgs/`, `events/` | `gc` `TestRun`, `TestUncheckedManifest`, `TestUnreadableClaim`, `TestFlippedClaim`, `TestDuplicateClaims`, `TestRetentionEdge` | Accepted beyond these checks: a bucket writer can delete the data directly |
| T3.10a | T | GC deletes a live session, or deletes a logout marker while the session could still be used | `internal/gc/sessions.go` `session`: both the time in the ULID plus 8 hours and the record's expiry have passed, each object is older than 7 days, the marker goes first, and a GET shows it is gone before the record goes. GC lists `sessions/` only to find candidates. `internal/authn/token/session.go` `Exchange` and `End` use GET, so an incomplete listing only delays deletion | `gc` `TestSessions`, `TestSessionNotExpired`, `TestSessionFailsClosed`, `TestSessionMarkerMissingFromListing`, `TestSessionRestored`, `TestSessionStopped`, `TestSessionKeyRotatedOut`, the [session model](../model/README.md#browser-session-collection) | Controlled. GC checks no MAC on a record that names its own ID and the fixed lifetime, because its token key may be gone. No pod accepts such a session after that lifetime. GC keeps a damaged record, and its marker, and logs an error on every run until an operator deletes them |
| T3.11 | T | A store without conditional writes lets two writers win | `internal/objectstore/probe.go` `Probe` at startup | `TestProbeBrokenStores`, `TestProbeFaults`, `TestProbeRaces`, `cmd/margit-store` `TestServeProbeFailure` | Controlled |
| T3.12 | T | A lost CAS reply leads to a double commit or a lost acknowledged write | `internal/wal/push.go` `Writer.commit`, `readBack`. SDK retries off on `Put` (S3 `NopRetryer`, GCS single request) | `TestPushCASLanded`, `TestPushResends`, `TestPushRetryUnknownOutcome`, `s3` `TestLostReply`, `gcs` `TestPutErrors` | Controlled |
| T3.13 | R | CAS contention, from load or an attacker, hides behind retries, because pushes retry on a newer manifest up to 5 times ([ADR 0043](adr/0043-disjoint-cas-retry.md)) | `internal/usecases/push/push.go` `recheck` calls `Request.Retried`, which Smart HTTP counts in `margit_push_retries_total` | `push` `TestRetry`, `smarthttp` `TestPushRetryCounted` | Controlled |
| T3.14 | T | A pod serves a stale name claim after a hand edit to `names/` | `internal/names/names.go` `Cache` never expires, which is safe while claims never change ([ADR 0045](adr/0045-fetch-store-reads.md)) | `names` `TestCache` | Accepted: a hand edit needs a pod restart. Rename and transfer must make a stale claim detectable first, [#33](https://github.com/KimNorgaard/margit/issues/33) |
| T3.15 | I | Store credentials reach `git` through its environment | `gitexec.go` `Command`. Landlock denies `git` the server's `/proc/<pid>/environ` (T2.6) | `TestEnvironment`, `TestSandboxLayers` | Controlled |
| T3.16 | I, T | Requests to the store travel over plain HTTP or without certificate checks | The SDKs use TLS and system roots for AWS and GCS. `-s3-endpoint` accepts any URL, `http` included | `cmd/margit-store` `TestOutboundTLS` (S3 and the GCS token request, not the GCS connection that carries objects), `s3` `TestPayloadSigning` | Accepted: the deployer gives an `https` endpoint. S3 `PUT`s over HTTPS don't sign the payload, so TLS alone protects it ([cryptography](cryptography.md#signatures-and-macs)) |
| T3.17 | I | A bucket reader reads every repository, WAL metadata, browser session records and the audit log | None in margit | None | Accepted, see [question 2](#is-a-bucket-reader-an-attacker) |

### B4: pod to its keys

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T4.1 | S | A stolen signing key forges entries | Revocation with endorsements ([ADR 0031](adr/0031-signing-key-revocation.md)): `endorsement.go`, `cmd/margit-store/key.go` | `TestVerifyEndorsementRejects`, `TestKeyRevokeOwnKey` | Controlled after revocation. See [Accepted risks](#accepted-risks) for messages before `-before` |
| T4.2 | S | A misconfigured pod signs with a key its peers don't trust, or a key is both trusted and revoked | `serve.go` `loadLocal`, `parseFlags`, `key.go` `keyIDs` | `TestServeUntrustedOwnKey`, `TestRunUsage`, `TestParseFlagsRevoked` | Controlled |
| T4.3 | S | A weaker algorithm or a single signature is accepted | `verifier.go` `check`, `verify`: ML-DSA-87 and P-384 both required, fixed in code | `TestVerifyWeakerKeys`, `TestVerifySkips` | Controlled |
| T4.4 | S | A token key holder mints tokens for any subject and scope with no audit event | None | None | Accepted, [Spec 9 §11](spec/09-auth.md) |
| T4.5 | I | Private keys sit in pod memory and on the Secret volume, with no KMS or HSM | None | None | Accepted for core storage, for the specialist review in the [audit plan](storage-audit.md#integrity-against-a-bucket-attacker). See T2.6 for who else in the pod can read them |

### B5: pod and CLI to identity provider

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T5.1 | S, I | Discovery, JWKS, the token endpoint or the CLI's device flow over plain HTTP or through a redirect, leaking the client secret or an ID token | `oidc/verify.go` `Discover` (https for every endpoint), `oidc/client.go` `NewHTTPClient` (no redirects, 10 seconds), `cmd/margit/login.go` (`httpsURL`, `noRedirect`). The forge uses the same `Discover` and `NewHTTPClient` (`cmd/margit-forge/auth.go` `newIdentityProvider`) | `TestDiscoverRefused`, `TestNoRedirects`, `cmd/margit-store` `TestOutboundTLS`, `cmd/margit` `TestLoginRefuses`, `TestTLS`, `cmd/margit-forge` `TestNewAuthRefused`, `TestRedeem` | Controlled |
| T5.2 | D | The IdP or its JWKS is unreachable | `keyset.go` `keySet.VerifySignature` maps fetch failures to `ErrUnavailable`. Issued tokens keep working until they expire | `TestVerifyUnavailable`, `cmd/margit-store` `TestOIDCDiscoveryFails` | Controlled |
| T5.3 | D | The IdP rotates its keys, and logins with the new key fail | `keyset.go` `keySet.VerifySignature` refetches the JWKS when no key verifies, at most once a minute | `TestVerifyKeyRotation` | Controlled |
| T5.3a | S, D | A key the IdP removed, for example after a compromise, stays trusted until something triggers a refetch. Any unauthenticated token with an unknown key ID triggers one, with no rate limit | `oidc/keyset.go` `keySet` ([ADR 0051](adr/0051-idp-key-refresh.md)) trusts keys for at most 15 minutes and starts at most one JWKS fetch a minute | `TestVerifyKeyExpiry`, `TestVerifyFetchLimit` | Controlled |
| T5.4 | E | An IdP group admin gives a user `host:admin` through the scope map | The scope map is operator configuration, and human tokens live 8 hours | None | Accepted: IdP group admins are trusted as far as the scope map reaches |

### B6: pod to webhook receivers

Webhooks are operator configuration ([ADR 0024](adr/0024-webhooks.md)), so a receiver URL is not attacker-chosen.
Server-side request forgery becomes a threat when users can manage webhooks, and that feature needs its own ADR.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T6.1 | S, T | A receiver redirects margit to another address | `internal/eventbridge/send.go` `NewSender`: redirects refused | `TestSendRefused` | Controlled |
| T6.2 | S | A third party sends forged events to a receiver | `eventbridge/event.go` `signature` (HMAC-SHA256 in `X-Hub-Signature-256` and `X-Signature`) | `TestSend`, `TestSignature` | Controlled |
| T6.3 | S | A captured event is replayed | `event.go` `EventID`, stable per event | `TestEventID` | Accepted: receivers drop duplicates by ID ([Spec 10](spec/10-webhooks.md)) |
| T6.4 | I | The webhook secret or a token in the URL leaks through logs | The secret is an unexported field and never logged. `eventbridge/config.go` `checkURL` never quotes the URL. `send.go` `Send` drops the URL from transport errors, and `queue.go` `turn` logs the webhook name only | `TestSendRefused`, `TestSendErrorHidesURL`, `TestFailedDeliveryLogHidesURL`, `TestLoadConfigHidesURL` | Controlled |
| T6.5 | D | A slow or failing receiver delays other webhooks | `eventbridge/queue.go` `enqueue` and `turn`: a queue and senders for each webhook, turns of about 5 seconds for each repository, per-webhook backoff and cursor. `send.go`: 10-second timeout, 64 KiB read cap | `TestSlowWebhookDelaysNoOther`, `TestTurns`, `TestEntrySpansTurns`, `TestFailingWebhookDelaysOnlyItself`, `TestPanicDelaysOnlyItsWebhook`, `TestSendTimeout`, `TestSendResponseCap` | Controlled. A slow receiver still delays its own events ([ADR 0057](adr/0057-webhook-queues.md)) |
| T6.6 | I | Delivery over TLS without certificate checks | The client uses the default transport and system roots. No `InsecureSkipVerify` in the repository | `TestSendUntrustedCertificate` | Controlled. Plain `http://` URLs are accepted, because in-cluster receivers are usually plain HTTP services |
| T6.7 | E | Whoever controls a receiver's DNS points it at a cluster-internal or metadata address | None. Redirects are refused, but DNS answers aren't checked | None | Accepted: the operator chose the receiver. Requests are POSTs with a fixed body and the response is discarded, so cloud metadata endpoints that need a `PUT` or a header refuse them. User-managed webhooks need address checks in their ADR |

### B7: operator to pod

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T7.1 | I, D | Anyone on the pod network reads metrics or probes | `cmd/margit-store/admin.go` `adminHandler` serves only `/livez`, `/readyz` and `/metrics`, with no authentication | `TestAdminHandler`, e2e `TestServeWebhooks` (metrics carry no repository, receiver, secret or token names) | Accepted: the deployer restricts the admin listener with a NetworkPolicy ([deployment](deployment.md#networking)) |
| T7.2 | R | A pod's new signing key is published, and the pod crashes before writing its audit event | `serve.go` `publishKeys` writes the event after the key | `TestPublishKeys` | Accepted ([ADR 0026](adr/0026-audit-log.md)) |
| T7.3 | E | `host:admin` reaches every repository | `host:admin` tokens come only from `margit-store token issue` in a pod, or from the scope map | `storageapi` `TestIssueToken` | Accepted ([ADR 0036](adr/0036-storage-api-admin.md)) |
| T7.4 | R | A host action succeeds without its audit event | Token issue and revoke, login, browser session creation and logout, and organization creation write the event first and fail when the write fails. A revocation and a logout finish after their event even when the client disconnects (`internal/authn/token/audited.go`, `internal/authn/token/session.go`, `internal/usecases/createorg`) | `token` `TestIssueAudited`, `TestRevokeAuditedAuditFails`, `TestRevokeAuditedClientGone`, `TestSessionCreateFaults`, `TestSessionEndFaults`, `TestSessionEndClientGone`, `createorg` `TestCreateAuditFails`, `cmd/margit-store` `TestIssueAudited`, `TestSessionAuditFails` | Controlled. Session events prove the request, not that it completed. Exchanges for read tokens leave no event |

### B8: CLI on the client host

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T8.1 | I | Another local user reads the stored token | `cmd/margit/store.go` `store.write` (mode 0600, directory 0700), `store.load` refuses wider modes, or a Docker credential helper | `TestStoreModes`, `TestStoreRefuses`, `TestDockerHelper` | Controlled |
| T8.2 | I | The token is sent to another host or over plain HTTP | `cmd/margit/host.go` `normalizeHost` (https, or http only on loopback), `target`, `pkg/client` `New` (no redirects) | `TestNormalizeHost`, `FuzzNormalizeHost`, `TestNoTokenForOtherHost`, `client` `TestNoRedirect` | Controlled |
| T8.3 | I | Another git credential helper keeps the token | `cmd/margit/credential.go` `answer`: an ephemeral Bearer credential for git 2.46 and later ([ADR 0046](adr/0046-ephemeral-git-credential.md)) | `TestCredentialGet`, e2e `TestCLIGitCredential` | Accepted for helpers that ignore `ephemeral` and for git before 2.46, as ADR 0046 states. The deployment guide tells users to remove other helpers for margit's hosts |

### B9: browser to forge

Controls without a path are in `internal/transport/webui/auth.go`, and tests without a package are in `webui`.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T9.1 | S | A forged, replayed or injected login callback signs a visitor in as somebody else | `login`, `openLogin`, `callback`: fresh state, nonce and PKCE verifier in an AES-GCM cookie for 10 minutes, constant-time state compare. `cmd/margit-forge/auth.go` `redeem` checks the ID token, its audience and nonce | `TestCallbackRefused`, `TestCallbackReplay`, `TestLoginKey`, `cmd/margit-forge` `TestRedeem` | Controlled. The forge keeps no list of used logins, so the identity provider must accept a code only once. Another site can start a login, which signs visitors in only as themselves |
| T9.2 | S | A stolen session cookie is used elsewhere | The cookie is `__Host-`, `Secure`, `HttpOnly` and `SameSite=Lax`, holds a random 32-byte secret, and gives read access and, with `-browser-pull-requests` on, comments on, closes and describes pull requests, changes reviewer listings, and searches, assigns and removes reviewers as its owner, and with `-forge-credential-file` too, opens and refreshes pull requests | `TestSessionAcrossPods` (attributes), `TestCookieLifetimes`, `TestInvalidSession` | Accepted: the cookie is a bearer credential until logout, revocation or its 8-hour expiry, and isn't bound to a device. A new sign-in doesn't end the older session |
| T9.3 | T | Another site signs a visitor out | `logout`: POST only, `sameOrigin` (Fetch Metadata or the exact Origin), `csrfToken` (HMAC-SHA-384 over the session cookie) | `TestLogoutOrigin`, `TestLogoutToken` | Controlled |
| T9.4 | I, E | A page is built with another visitor's access, or a refused session silently becomes an anonymous one | `authenticate` copies the handler with a client for this request, `session` refuses malformed and repeated cookies, `pkg/client` `WithToken` never falls back | `TestInvalidSession`, `TestDuplicateSessionCookie`, `FuzzCookieValue`, `TestPrivateNavigation`, `client` `TestWithToken` | Controlled |
| T9.5 | I | A private page leaks through a cache, a frame or a referrer | `webui.go` `New`: `no-store`, `no-referrer`, `frame-ancestors 'none'` on every response | `TestPages`, `TestPrivateNavigation` (every response) | Controlled as far as the browser and proxies honor the headers |
| T9.6 | E, I | Repository text runs as script in a signed-in visitor's page | `html/template` escapes it, the only script is embedded in the binary and only hides and shows rows (`assets/refs.js`), and the content security policy blocks inline scripts and other origins. Markdown and code pass `internal/markup/filter.go` `filter`, which writes only allowed tags and attributes, or `highlight.go` `highlight`, which escapes every token | `TestRefMenu`, `TestRefMenuNotOnRefPages`, `TestHostileNames`, `TestHostileRefs`, `TestHostileCommits`, `TestFile`, `TestDiff`, `markup` `TestRenderFile`, `TestRenderAttacks`, `FuzzRender`, `FuzzHighlight` | Controlled |
| T9.7 | I | Cookies, codes or tokens reach logs or pages | `webui.go` `fail` logs the route's pattern and never the request's URL. `redeem` and `pkg/client/sessions.go` `post` drop the text of upstream errors | `TestNoLeaks`, `cmd/margit-forge` `TestServeSignIn` | Controlled in margit. An ingress that logs queries records the code and state of a callback. The code works once and needs the verifier from the login cookie |
| T9.8 | D | Request floods from anonymous visitors | `webui.go` `page`: 16 pages at once, then 503. Login, callback, logout and the profile page take no slot, and a visitor can make a callback send a request to the identity provider | `TestSlowReaders` | Accepted: per-address limits belong at the ingress, as in T1.19c |
| T9.9 | S | The next user of a shared browser signs in again after a logout | None. Logout leaves the identity provider's session alone | None | Accepted ([ADR 0075](adr/0075-browser-sessions.md)): that session belongs to the identity provider |
| T9.10 | S | A sign-in gives one person's handle to another person's account | `profile.go` `signInProfile`: assigns only for the human account storage names for the new session, and only if its subject is the issuer-qualified `sub` of the ID token. A mismatch sets no cookie. A handle grants no access | `TestSignInProfile` | Controlled. After a database restore, only the operator can keep a lost handle from going to somebody else ([recovery.md](recovery.md#restore-missing-handles)) |
| T9.11 | I | The profile page shows somebody else's handle, or tells a caller who has an account | `profile.go` `ownHandle`: asks storage for the caller on every request and takes the account from nowhere else. A caller without an account and one without a profile get the same page. The log and the error pages name nobody | `TestProfilePage`, `TestProfilePageFresh` | Controlled |
| T9.12 | I | A pull request page shows a record or a person to a visitor without access | `pulls.go` `pullCursor` and `changes.go` `diffRequest` refuse an anonymous visitor before any read. `internal/forge/pulls/read.go` `ReadList`, `ReadPull` and `diff.go` `ReadChanges`, `ReadFilePatch`, `ReadReview`: the API's checks with the session's read token, and the repository ID again after the last query or comparison. `cmd/margit-forge/pulls.go` `showPulls` passes on no account ID or subject | `TestPullsNeedSignIn`, `TestPullErrors`, `TestHostilePulls`, `TestChangesRefused`, `TestHostileChanges`, `TestReviewErrors`, `pulls` `TestReadPull`, `TestReadRefused`, `TestReadChanges`, `TestReadFilePatch`, `TestReadReview`, `cmd/margit-forge` `TestServePullPages` | Controlled. Comments and titles are what a writer typed, and can name anyone |
| T9.13 | T, R | Another site, a stale page or a second account opens, comments on, refreshes, closes or describes a pull request as the visitor, or a retry does it twice | `forms.go` `postComment` and `postClose`, `description.go` `postDescription` and `register.go` `postOpen` and `postRefresh`: POST only, `sameOrigin` before the body is read, then `submit` compares the form token and the handle's context, which covers the action and the parent of a reply, before the idempotency key is looked up. `internal/forge/pulls/post.go` `PostComment`, `PostClose`, `PostDescription`, `PostOpen` and `PostRefresh` ask storage for the caller, the repository and write access on every request, retries included | `TestCommentOrigin`, `TestCommentStaleToken`, `TestCommentRefused`, `TestCommentRetry`, `TestReplyRefused`, `TestReplyRetry`, `TestCloseOrigin`, `TestCloseStale`, `TestCloseRefused`, `TestCloseRetry`, `TestCloseRetryStaleToken`, `TestDescriptionOrigin`, `TestDescriptionRefused`, `TestRegisterOriginAndPath`, `TestRegisterRefused`, `TestRegisterRetry`, `TestRegisterRetryStaleToken`, `TestRegisterOtherLogin`, `pulls` `TestPostDescription`, `TestPostComment`, `TestPostCommentRefused`, `TestPostClose`, `TestPostCloseRefused`, `cmd/margit-forge` `TestServeComment`, `TestServeRegistrationForms` | Controlled. The context has no secret and only catches accidents. A stolen cookie can use every form until the session ends (T9.2) |
| T9.14 | I | A title, a description, a branch name, the text or the parent of a comment, an account ID or a session reaches a log, a URL or an error page | `forms.go` `failComment` and `failClose` and `register.go` `failRegister` repeat only a well-formed handle, and `description.go` `failDescription` not even that. The errors of `readCommentForm`, `readCloseForm`, `readDescriptionForm`, `readOpenForm`, `PostComment`, `PostClose`, `PostDescription`, `PostOpen` and `PostRefresh` hold no input and no text from storage or the database | `TestCommentRefused`, `TestCommentRetry`, `TestReplyRefused`, `TestReplyRetry`, `TestReadCommentFormRefused`, `FuzzReadCommentForm`, `FuzzReadCloseForm`, `TestReadCloseForm`, `TestCloseRefused`, `FuzzReadDescriptionForm`, `TestDescriptionRefused`, `TestReadOpenForm`, `FuzzReadOpenForm`, `TestRegisterRefused`, `TestOpenFieldsRefused`, `cmd/margit-forge` `TestServeComment`, `TestServeRegistrationForms`, `TestServeRegistrationFormsWithoutDatabase` | Controlled |
| T9.15 | T, R | Another site, a stale page, a second account or a form from before a restore lists the visitor as a reviewer or withdraws the listing | `listing.go` `changeListing`: `sameOrigin` before the body is read. A form to list has its token checked before storage is asked, and a stale one gets neither its handle nor any form back. `submit` compares the token and the handle's context before the idempotency key is looked up. `internal/forge/reviewers/post.go` `post` takes the account only from storage and asks it for write access on every submission. The operator replaces the CSRF key in a [restore](recovery.md#restore-with-the-pull-request-api) | `TestListingOriginAndPath`, `TestListingStaleToken`, `TestListingFormRefused`, `TestListingRetry`, `TestListingRetryAfterNewDecision`, `FuzzReadListingForm`, `reviewers` `TestPostListing`, `TestPostListingRefused`, `cmd/margit-forge` `TestServeListing` | Controlled if the operator follows the restore steps, as in T12.10 ([ADR 0095](adr/0095-browser-reviewer-assignment.md#restore)) |
| T9.16 | I | A visitor without write access finds out who reviews a pull request or who is listed, or a writer finds out who is suspended | `reviewers.go` `reviewers` refuses an anonymous visitor before any read. `internal/forge/reviewers/page.go` `ReadSessionPage`: the checks of the API with the session, before the first lookup and after the last one, and a lookup of the pull request in the repository for a search too. `search.find` asks for account states in every search, so an outage of them doesn't single out suspended people. Errors hold no search and no handle. `forms.go` `offerForms` links to the page only for a writer | `TestReviewersPage`, `TestReviewersPageRefused`, `TestReviewersLink`, `reviewers` `TestReadSessionPage`, `TestReadSessionPageRefused`, `TestSearchWithoutAccountStates`, `cmd/margit-forge` `TestServeReviewersPage` | Controlled. Accepted, as in T12.9: every writer can read all listings, and an ingress that logs URLs records searches |
| T9.17 | T, R | Another site, a stale page, a second account, a typing error or a form from before a restore assigns or removes a reviewer, or its answer tells who is suspended | `assignment.go` `changeReviewer`: `sameOrigin` before the body is read. `submit` compares the retry handle's context, which covers the reviewer's handle, and then the token, before the idempotency key is looked up. `internal/forge/reviewers/post.go` `PostAssignment` and `PostRemoval` take the account only from storage and make every check of the API with the session. `search.assign` gives everyone who can't be assigned the same answer after the same storage requests. No error page or log line holds the handle. The operator replaces the CSRF key in a [restore](recovery.md#restore-with-the-pull-request-api) | `TestReviewerFormOriginAndPath`, `TestReviewerFormStaleToken`, `TestReviewerFormRefused`, `TestReviewerFormRetry`, `TestReviewerFormRetryStaleToken`, `FuzzReadReviewerForm`, `reviewers` `TestPostAssignmentAndRemoval`, `TestPostAssignmentRefusedAlike`, `TestPostAssignmentAccessLost`, `TestPostAssignmentRefused`, `cmd/margit-forge` `TestServeAssignment` | Controlled if the operator follows the restore steps, as in T12.10 ([ADR 0095](adr/0095-browser-reviewer-assignment.md#restore)) |
| T9.18 | S | A comment, description or file looks like a part of margit's own page, such as another comment or a form | `filter.go` keeps no class, form or margit ID, and refuses HTML that a browser could read as closing an element of the page. `assets/style.css` styles margit's elements only outside `.md`, and formatted text has a border | `markup` `TestRenderAttacks`, `FuzzRender`, `TestStyleKeepsOutOfFormattedText` | Controlled. Text can still say anything within its border |
| T9.19 | D, E | A crafted Markdown or source file keeps a parser busy, fills memory or finds a bug in a parser | `renderer.go` `Render`: at most 2 child processes, killed after 300 ms for a text and 1 second for a page, with at most 8 MiB of output. `markup.go` `Child` and `limits_linux.go` limit memory and CPU time. The child has an empty environment | `markup` `TestRendererFailures`, `TestRendererLimits`, `TestChildCPULimit` | Slowness and memory are controlled. Code execution in the child is accepted: it runs as the forge's user and can read the forge's files. The parsers are written in Go, and two of the modules use `unsafe` ([dependencies.md](dependencies.md#goldmark)) |
| T9.20 | S, I | A label makes a commit or tag look signed by somebody else, or shows a person's handle to an anonymous visitor | `signature.go` `signature`: only the state `verified` can get a handle, an unknown state gets no label, and the popover says that the author isn't checked. `nameSigners` takes the account only from storage, which leaves it out for anonymous callers, and asks for no handle on their pages. A failed lookup leaves "Signed" | `TestSignatureLabels`, `TestSignerHandles`, `profiles` `TestLookupAll` | Controlled. The handle can be of a person whose token was stolen to register a key (T1.23b) |

### B10: forge to pod

Controls without a path are in `internal/authn/token/session.go`, and tests without a package are in `token`.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T10.1 | S | A caller other than the forge uses the session routes | `internal/authn/oidc/sessions.go` `authenticated`: a 32-byte client secret, compared in constant time before the body is read, with a second one for rotation. The routes are off by default. `pkg/client` `NewSessions` needs an `https` origin without a user, path, query or fragment | `oidc` `TestSessionAuthentication`, `TestSessionRoutes`, `cmd/margit-store` `TestSessionFlags`, `client` `TestSessionFailure`, `TestSessionActiveAccountsNotSent` | Controlled. The hop from the ingress to the pod is plain HTTP (T1.21) and also carries this secret, ID tokens and digests |
| T10.2 | S | An ID token for another client, or from another login, starts a session | `oidc/sessions.go` `create`: only the forge's audience, and a nonce is required. `cmd/margit-store/oidc.go` `checkSessionFlags`: the forge's client ID differs from the others | `oidc` `TestSessionIDToken`, `cmd/margit-store` `TestSessionsAcrossPods`, `TestSessionFlags` | Controlled. Storage keeps no replay table, so a holder of the ID token and the forge's client secret can start more sessions while the token is valid, as in T1.4a |
| T10.3 | E | A session gives more than read access | `reduceScopes` at creation, and `openSession` refuses a record with any other scope. Only a session created with `write` records where the person could write, its tokens never carry that, the write access route answers with nothing but a repository ID, and the active accounts route of the sessions adds only account IDs from the request | `TestSession`, `TestSessionWritable`, `TestSessionExpiry`, `cmd/margit-store` `TestSessionsAcrossPods`, `TestSessionWriteAccess` | Controlled. Scopes are fixed at sign-in, so a user removed from a group keeps read access, and can still use the pull request forms, for up to 8 hours unless an operator revokes the subject |
| T10.4 | S, T | A forged, changed or moved session record | `openSession`: a MAC in its own domain, ID equal to the key, fixed lifetime | `TestSessionExpiry`, `TestSessionExchangeRefused`, `FuzzSessionExpiry` | Controlled |
| T10.5 | S | A session is used after logout or revocation | `check`, which `Exchange` and `Principal` share, checks revocations and then reads the marker by an uncached GET, and any error but "not found" refuses. `End` succeeds only when the marker is confirmed | `TestSessionEnd`, `TestSessionEndRace`, `TestSessionEndFaults`, `TestSessionEndSkew`, `TestSessionRevoked`, `TestSessionExchangeStoreFails`, `TestSessionPrincipalRefused`, `cmd/margit-store` `TestBrowserLogoutAcrossPods` | Controlled. An exchange that overlaps the logout can finish, a read token issued earlier works for up to 5 minutes, and a revocation takes up to 10 seconds plus one GET. A deleted or rolled back marker restores the session until it expires (T3.8) |
| T10.6 | S, I | The forge or its client secret is compromised | A session's tokens only read, the write access route lets nobody write, and the secret alone opens no session, because each call also needs a session's digest or an ID token for the forge | `cmd/margit-store` `TestBrowserForgeSecret` | Accepted: a compromised forge reads as every visitor it serves while their sessions last. The secret together with bucket read access opens every live session. The operator rotates the secret and revokes the affected subjects |
| T10.6a | I | A caller uses the write access route to find out where a person may write or which repositories exist | `oidc/sessions.go` `serve`: needs the forge's client secret and a live session. `cmd/margit-store/oidc.go` `writable`: a denial is the same whether or not the repository exists | `cmd/margit-store` `TestSessionWriteAccess`, `TestRepoAccessWritable`, `oidc` `TestSessionWriteAccess` | Controlled. A compromised forge learns where its visitors may write |
| T10.7 | D | A user signs in many times and fills the bucket | None. Each session adds a record and an audit event, and a logout adds a marker and another event. GC deletes session objects after about 7 days, and lists all of `sessions/` once an hour. Audit events stay | None | Accepted until "Quotas and limits" in [features.md](features.md#later) |
| T10.8 | I | A caller uses the active accounts route to find out who has an account or is suspended | `internal/transport/storageapi/active.go` `getActiveAccounts`: needs a writer's Bearer token and the forge's reviewer secret, compared in constant time before the body is read. Unknown and suspended accounts are left out alike. `cmd/margit-store/account_serve.go` `readReviewerSecrets`: the pod refuses to start with a reviewer secret that equals a session secret or the OIDC client secret. `pkg/client/active.go` `ActiveAccounts` needs `https`, follows no redirect and drops the text of upstream, transport and token source errors | `storageapi` `TestActiveAccountsClientCredential`, `TestActiveAccountsOrder`, `TestActiveAccountsNoLeaks`, `cmd/margit-store` `TestReviewerSecretFiles`, `TestServeActiveAccounts`, `client` `TestActiveAccountsNotSent`, `TestActiveAccountsErrors`, `TestActiveAccountsMalformedLocation`, `TestActiveAccountsTransportErrors`, `TestTokenSourceErrorRedacted` | Controlled. Accepted: a compromised forge with a writer's token can check any account ID ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)). The route is closed until the operator sets `-reviewer-secret-file` |
| T10.8a | I | A caller uses the active accounts route of the sessions to find out who has an account or is suspended | `internal/authn/oidc/sessions.go` `activeAccounts`: needs the session secret and the reviewer secret, both compared in constant time before the body is read, and then every check of the write access route. Unknown and suspended accounts are left out alike, and an outage is 503 without a list. `cmd/margit-store/account_serve.go` `readReviewerSecrets` keeps the two secrets different | `oidc` `TestSessionReviewerSecret`, `TestSessionActiveAccounts`, `cmd/margit-store` `TestSessionActiveAccounts`, `TestReviewerSecretFiles` | Controlled. Accepted: a compromised forge can check any account ID with the live session of a visitor who may write ([ADR 0095](adr/0095-browser-reviewer-assignment.md)). The route is closed until the operator sets `-reviewer-secret-file` |
| T10.9 | I | A caller reads a registration that the forge hasn't published, or learns who opened a pull request | `internal/transport/storageapi/registration.go` `getRegistration`: needs the Bearer token of a signed-in caller with `Read` and a forge credential for the repository, both checked before the IDs, and answers from the manifest that authorized the caller. `internal/authn/forgeclient` compares digests in constant time and the repository by its ID | `storageapi` `TestGetRegistrationPermissions`, `TestGetRegistrationTurnedPrivate`, `TestGetRegistrationNoLeaks`, `cmd/margit-store` `TestForgeClientRegistration` | Controlled. A compromised forge reads the registrations of its repositories with the token of any reader, if it knows their IDs. The route is closed until the operator sets `-forge-clients-file` |
| T10.10 | T | A forge takes an outage, a restore or another repository for a missing registration, and gives up one that exists | `registration.go` `getRegistration`: only a complete index under the request's marker and repository ID answers `not_registered`. Everything else is 409 or 500, and a missing repository has no code. `pkg/client/registration.go` takes a code only with its own status, and reports every answer to a registration that proves nothing as an unknown outcome. `internal/forge/pulls/dispatch.go` ends an attempt only on a refusal that proves something, and only if no other send is unresolved | `storageapi` `TestGetRegistrationAbsent`, `TestGetRegistrationUnavailable`, `TestGetRegistrationUnverifiedManifest`, `TestGetRegistrationDamagedIndex`, `TestClientRegistrationReplacedAnswer`, `client` `TestRegisterOutcomes`, `TestGetRegistrationErrors`, `pulls` `TestSendRefused`, `TestDispatchOutcomes`, `TestDispatchLookupFails`, `TestDispatchOverlap` | Controlled in storage and the client. A commit with an unknown outcome can still land after the answer, so the forge keeps the registration pending ([ADR 0102](adr/0102-registration-manifest-cap.md#refusal-and-unknown-outcome)). The forge registers only with `-forge-credential-file` |
| T10.11 | S, E | A forge names someone else as the opener or author, or registers for a caller who can't write or who lost access during the request | `internal/transport/storageapi/register.go` `registrant` and `caller`: needs the Bearer token of a person with `Write`, the account that authentication found and a forge credential for the repository. The body has no field for a person, and every attempt repeats the whole check, also for a registration that exists. `internal/usecases/register/register.go` `prepare` stops if the check returns another caller. With a browser session, `sessionregister.go` `Register` repeats the checks of the session, its account and `Write` instead | `storageapi` `TestRegisterRoutes`, `TestRegisterPermissions`, `TestRegisterBody`, `TestRegisterReauthorized`, `TestRegisterTurnedPrivate`, `TestSessionRegisterReauthorized`, `cmd/margit-store` `TestForgeClientRegistration`, `TestSessionRegistration`, `TestSessionRegistrationLateCheck` | Controlled. A compromised forge can register as anyone whose write token it holds, or whose browser session can write. The routes are closed until the operator sets `-forge-clients-file`, and no release can enable review |
| T10.12 | S, E | Someone approves as another person, withdraws an approval without being its reviewer or an admin, or decides after losing access during the request | `internal/transport/storageapi/decision.go` `approve`, `withdraw` and `decisionCaller`: the reviewer or withdrawer is the account that authentication found, an approval has no field for a person, and every attempt repeats the whole check, with `Admin` for someone else's approval and also for a receipt. A withdrawal's first check accepts `Write` or `Admin`, because the body names the reviewer, and never replaces those of the attempts. The forge credential gives nothing here. `internal/usecases/decide/decide.go` `prepare` stops if the check returns another caller | `storageapi` `TestDecisionRoutes`, `TestDecisionPermissions`, `TestDecisionBody`, `TestDecisionReauthorized`, `TestWithdrawActions`, `cmd/margit-store` `TestForgeClientRegistration` | Controlled. Accepted: a compromised forge can approve as anyone whose write token it receives ([ADR 0086](adr/0086-approval-attestations.md#consequences)). No release can enable review |
| T10.13 | S, E | Someone merges as another person or without the forge, a forge cancels the merge of another client or reads its receipt, or either acts after losing access during the request | `internal/transport/storageapi/merge.go` `merge`: needs the Bearer token of a person with `Write`, the account that authentication found and a forge credential for the repository, and the binding must name that person and client. `admitForge`: a cancellation takes only the forge credential, refuses any `Authorization` header without verifying it, and answers alike for a missing repository and one outside the client's list. `internal/transport/storageapi/receipts.go` reads receipts after the same check, only under the client ID of the credential, and answers alike for an unknown operation ID and one of another client. Every attempt of a merge or a cancellation repeats the whole check, also for a receipt. `internal/usecases/decide/merge.go` stops if a check returns another caller or client | `storageapi` `TestMergeRoute`, `TestCancelMergeRoute`, `TestMergePermissions`, `TestCancelMergePermissions`, `TestCancelMergeLookupFails`, `TestMergeBody`, `TestMergeReauthorized`, `TestMergeManifestTooLarge`, `TestMergeReceipts`, `TestMergeReceiptsPermissions`, `TestMergeReceiptsLookupFails`, `cmd/margit-store` `TestForgeClientRegistration` | Controlled. Accepted: a compromised forge can merge as anyone whose write token it receives, within the ref policy, and can cancel any merge of its own client ([ADR 0101](adr/0101-forge-cancellation-actor.md#consequences)). Whoever has a forge credential reads every receipt of that client in its repositories, and storage checks no person's access there ([ADR 0108](adr/0108-merge-receipt-credentials.md#consequences)). No release can enable review |

### B11: pod to account recovery bucket

With `-account-pin-file`, a serving pod needs to finish the export of a live generation even when another pod wrote it.
It loads the static credentials from `-archive-credentials-file` at startup ([deployment](deployment.md#enable-accounts)).
The recovery bucket has its own administrator and retention policy.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T11.1 | I, T, D | A compromised pod reads the archive or creates records that block recovery or falsely attest to a binding or suspension | `internal/accounts/recovery_publish.go` `Recovery.checkParent` compares the epoch, generation and directory digest with the operator's independent evidence | `accounts` `TestPublishRecoveryRefuses` | Accepted. The pod also holds signing keys. Its signatures alone cannot establish which records predate a compromise ([ADR 0079](adr/0079-storage-account-directory.md)) |
| T11.2 | T, D | An export hides a lost record, or a pod accepts a record whose retention has expired | `internal/accounts/archive_store.go` `ExportMissing` rereads the key after checking the bucket. `cmd/margit-store/account_archive.go` `requireRetention` refuses reported delete markers and requires unexpired COMPLIANCE retention on the version read | `accounts` `TestExportMissing`, `cmd/margit-store` `TestArchiveDeleteMarker`, `TestArchiveVersionRetention` | Controlled for known losses and reported markers. A marker can appear between the last read and the write ([Spec 3](spec/03-bucket-layout.md#44-account-directory)) |
| T11.3 | I | Renewed live S3 credentials use the archive access key for account requests | `cmd/margit-store/account_archive.go` `openLiveStore` and `separateCredentials.Retrieve` reject the archive access key ID | `cmd/margit-store` `TestOpenAccounts`, `TestServingStoreRenewsCredentials` | Controlled for identical key IDs. Only the deployer can tell whether two keys belong to the same principal |

### B12: API client to forge

Controls without a path are in `internal/forge/pulls/handler.go`, and tests without a package are in `pulls`.

| ID | STRIDE | Threat | Control | Test | Status |
|---|---|---|---|---|---|
| T12.1 | S, E | Another site makes a visitor's browser open, refresh, describe or close a pull request or comment | `bearer`: only an `Authorization: Bearer` header counts, and no cookie is read. No response allows another origin | `TestHandlerRefusesCredentials` | Controlled |
| T12.2 | S | A writer opens, refreshes or closes a pull request or comments in somebody else's name, or edits the description of somebody else's | `(*handler).writer`: the opener, closer, editor or author of a version or comment comes only from storage's caller route. `EditDescription` checks the opener in the statement that stores the text. `readPost` refuses unknown fields | `TestHandlerOpenAndGet`, `TestHandlerClose`, `TestHandlerRefresh`, `TestHandlerComment`, `TestHandlerRefusesInput`, `TestHandlerRefusesClose`, `TestHandlerRefusesComment`, `TestEditDescription`, `TestHandlerEdit` | Controlled |
| T12.3 | I, E | A caller without access opens, refreshes, closes, describes, retries, lists or reads a pull request, its diff or its comments | `openPull`, `listPulls`, `getPull`, `getDiff`, `addComment`, `closePull`, `refreshPull`, `editDescription`, `listComments`: storage checks read access on every request, and write access before the key is looked up. Opening and refreshing check write access again after the comparison. `call.checkRead` checks read access and the repository ID again before a pull request, a comment, a list of either, a 409 about the state of a pull request or a 422 about its branches is sent, also in the response to a POST or its retry. Records are found by the repository ID that storage returned | `TestHandlerClose`, `TestHandlerRefresh`, `TestHandlerRefreshCompareFails`, `TestHandlerRefreshLosesAccess`, `TestHandlerComment`, `TestHandlerCommentReplay`, `TestHandlerReplay`, `TestHandlerCompareFails`, `TestHandlerOpenAndGet`, `TestHandlerList`, `TestHandlerReadLosesAccess`, `TestHandlerPostLosesAccess`, `TestHandlerDiff` | Controlled. A revocation reaches storage within 10 seconds plus one GET (T1.3) |
| T12.4 | I | A token, the reviewer secret, the forge client credential or a person's subject reaches a log, a response or another host | `storageError`, `databaseError`, `pendingError`, `body` and `newCommentBody` drop them. `pkg/client` follows no redirect, and `cmd/margit-forge` accepts only an `https` storage URL. `cmd/margit-forge/pulls.go` `readForgeCredential` takes the credential only from a file, and its errors quote neither the file nor its path. It refuses an OIDC client secret file that contains the credential's secret, also in the trailing whitespace that is trimmed before use, because the client secret goes to the identity provider, and a database password that contains it. Each file is read once, so the compared content is the one in use | `TestHandlerStorageFails`, `TestHandlerWithoutDatabase`, `cmd/margit-forge` `TestCheckURL`, `TestForgeCredentialFlag`, `TestForgeCredentialInOIDCSecret`, `TestForgeCredentialInOIDCSecretWhitespace`, `TestForgeCredentialInDatabasePassword`, `TestServeReadsSecretsOnce`, `TestServeRegisters` | Controlled in margit. An ingress that logs `Authorization` headers records tokens |
| T12.5 | E | The forge is compromised and uses the tokens of its API callers | None. The forge drops a token after its request | None | Accepted: a compromised forge can act as every caller whose token it sees, until the token expires or is revoked |
| T12.6 | T | Somebody with write access to the database changes who opened or closed a pull request, its description, its state, its versions or a comment | None in the forge. Storage takes no evidence from it, so a forged registration makes `independent_review_eligible` true, but storage still refuses every approval of a version that it didn't register. The [documented role](deployment.md#register-pull-requests-in-storage) can't change what a registration names, and can write one only with the grants to register | `TestApproveRefused`, `TestDocumentedGrants`, `TestHandlerRegistersWithDocumentedGrants` | Accepted ([ADR 0076](adr/0076-pull-request-versions.md)) |
| T12.7 | D | Request floods, or a writer who fills the database | `route`: 16 requests at once, and 16 more of the reviewer routes, then 503. `readPost` bounds the body, `readOpen` the title and the refs, and `readPage` a page. The number of pull requests, versions and comments has no limit | `TestHandlerBusy`, `TestHandlerRefusesInput`, `TestHandlerRefusesComment`, `TestHandlerRefusesPage` | Accepted: per-address limits belong at the ingress, and a limit per person waits for "Quotas and limits" in [features.md](features.md#later) |
| T12.8 | T, R | A request from before a restore arrives after it, and repeats a comment or an edit of a description, or closes, refreshes or opens a pull request again | `intent.go` `(*handler).intentWriter` and `checkIntent`: every write carries an HMAC under the CSRF key over the account and the repository, compared before the idempotency key is looked up. The operator replaces the CSRF key in a [restore](recovery.md#restore-with-the-pull-request-api) | `TestHandlerIntent`, `TestIntentAfterRestore`, `TestIntentLostReply`, `FuzzCheckIntent`, `cmd/margit-forge` `TestServePullsWithoutDatabase` | Controlled if the operator follows the steps. The forge can't detect a restore, a reused CSRF key or a client that gives an old decision a new value ([ADR 0099](adr/0099-forge-writes-after-restore.md)) |
| T12.9 | I | A caller finds out who uses the forge, who reviews a pull request, or who is suspended | `internal/forge/reviewers` `(*handler).writer`, `Search`, `Assigned`, `search.outcome`: every route needs write access, checked before the first lookup and, for search, reading and assignments, again before the answer. Search finds only people who listed themselves in that repository, and leaves out suspended ones without a trace, also while storage can't read account states. An unknown, unlisted, expired or suspended person gets the same 422. No log line holds a search or a handle | `reviewers` `TestHandlerSelfAccess`, `TestHandlerSearchRefused`, `TestSearchPagesPastSuspended`, `TestSearchWithoutAccountStates`, `TestHandlerAssignedRefused`, `TestHandlerAssignRefused`, `TestHandlerAssignRefusedAlike`, `TestHandlerAssignmentAccess`, `cmd/margit-forge` `TestServeReviewers`, `TestServeReviewersWithoutDatabase` | Controlled. Accepted: every writer can read all listings of the repository, and an ingress that logs URLs records search prefixes and removed handles ([ADR 0084](adr/0084-reviewer-search-and-assignment.md)) |
| T12.10 | T, R | Somebody is listed or assigned against their will, also by a request from before a restore | `AddListing` takes the account only from storage's caller route, and `Assign` needs an unexpired listing. `checkConsent` and `pulls.RequireIntent` compare an HMAC under the CSRF key before the idempotency key is looked up, and the operator deletes all listings and replaces that key in a [restore](recovery.md#restore-with-the-pull-request-api). For a person who lost write access, the operator [removes the listing by hand](deployment.md#remove-a-reviewer-by-hand), after checking the server and the rows, and compares the rows again before a retry | `reviewers` `TestHandlerSelfConsent`, `TestListingAfterRestore`, `TestAssignmentAfterRestore`, `TestAssignAfterWait`, `cmd/margit-forge` `TestServeReviewers`, `TestRemoveReviewerByHand` | Controlled if the operator follows the steps, with the limits of T12.8 ([ADR 0097](adr/0097-reviewer-consent-after-restore.md)). Accepted: whoever can write to the forge database can list and assign anyone who has a profile. An assignment grants no access and never counts as an approval |

## Accepted risks

| Risk | Reason |
|---|---|
| A compromised forge acts with the tokens of its API callers (T12.5) | The forge must present the caller's own token, because storage authorizes only the caller |
| Whoever can write to the forge database can change its pull requests and comments (T12.6) | Storage never uses them as evidence |
| A writer can open any number of pull requests and add any number of comments (T12.7) | A limit waits for "Quotas and limits" |
| A compromised storage pod can read account history and create signed recovery records (T11.1) | Every pod can finish a committed generation's export. After suspected compromise, keep account access and provisioning closed until independent evidence establishes the history |
| A stolen session cookie works until logout, revocation or expiry (T9.2) | It is a bearer credential for at most 8 hours, which gives read access and, with `-browser-pull-requests` on, comments on, closes and describes pull requests, changes reviewer listings, and searches, assigns and removes reviewers as its owner, and with `-forge-credential-file` too, opens and refreshes pull requests |
| A read token outlives the logout by up to 5 minutes (T10.5) | Pods verify tokens locally. The forge drops the token after the page |
| A deleted or rolled back logout marker restores a session (T3.8, T10.5) | A bucket writer can already remove revocations, and the session still expires after 8 hours |
| A compromised forge reads as its visitors, and its client secret with bucket read access opens every live session (T10.6) | The forge handles the cookies, and storage must accept its calls. Session tokens only read, and sessions are short |
| A compromised forge with a writer's token, or with the live session of a visitor who may write, checks whether any account ID is active (T10.8, T10.8a) | The forge must be able to ask about the people it lists, and storage doesn't know who they are |
| Sessions and their audit events have no limit per user (T10.7) | A limit waits for "Quotas and limits" |
| Logout leaves the identity provider's session (T9.9) | That session belongs to the identity provider |
| Request floods on the web UI (T9.8) | Per-address limits belong at the ingress |
| Objects no ref reaches stay readable by ID (T1.11) | Git protocol v2 serves any object by ID, and the repository is the read boundary. Purge is [#147](https://github.com/KimNorgaard/margit/issues/147) |
| A bucket writer changes unsigned state (T3.8, T3.10) | Signing the manifest, revocations and claims would not stop rollback without a trusted copy outside the bucket. The deployer limits bucket write access |
| A bucket writer rolls the manifest back to a `seq` a pod hasn't passed, points it at a losing writer's entry or a head entry without a hash, freezes it or shows pods a split view (T3.7, T3.8) | Detecting these on every read needs a copy of the state outside the bucket, which stays a deployment's choice. Verify finds a state change no entry records ([ADR 0052](adr/0052-signed-state-hash.md)) |
| A bucket writer stores huge objects (T3.9) | A bucket writer can already stop every pod by deleting the key set or the revocations |
| A bucket reader reads every repository (T3.17) | The bucket holds no secret, and store-side encryption covers the reader without pod access |
| A revoked token works for up to 10 seconds plus one GET (T1.3) | Pods verify tokens locally and revalidate the revocations every 10 seconds |
| A token key holder mints tokens without an audit event (T4.4) | Tokens are verified locally with HMAC. Token keys are as sensitive as the signing keys |
| A forgery signed with a revoked key before `-before` is endorsed | The operator picks `-before` from the `key revoke` report ([ADR 0031](adr/0031-signing-key-revocation.md)) |
| Private keys without a KMS or HSM (T4.5) | Core storage. The audit's specialist review decides |
| Plain HTTP from the ingress to the pod (T1.21) | TLS ends at the ingress. A mesh or the cluster network protects the hop |
| A new signing key's audit event can be lost (T7.2) | The key must be published before anything is signed with it |
| `host:admin` is full access (T7.3) | It can issue any repository scope. The API never issues it |
| Unauthenticated admin listener (T7.1) | It serves only probes and metrics, and a NetworkPolicy restricts it |
| Webhook replay (T6.3) | Receivers drop duplicates by event ID |
| Plain HTTP webhook receivers (T6.6) | In-cluster receivers are usually plain HTTP services |
| DNS of a receiver points at an internal address (T6.7) | Blind POSTs with a fixed body, to a receiver the operator chose |
| An IdP group admin grants `host:admin` (T5.4) | The operator writes the scope map |
| A stolen ID token is exchanged while valid (T1.4a) | It is a bearer credential, and subject revocation ends it |
| Clock skew beyond 1 minute (T1.6b) | The deployer keeps clocks in sync |
| Private repository names and emails in logs (T1.20a) | Logs are operator data |
| Plain HTTP or an unverified store endpoint (T3.16) | The deployer configures the endpoint |
| A compromised `git` commits missing or forged objects during a push (T2.6) | It needs a bug in `git` that gives code execution, and the damage stays in repositories the pusher may push to. Only a second pack parser outside `git` would stop it ([ADR 0068](adr/0068-compromised-git-during-a-push.md)) |
| Another credential helper keeps the token (T8.3) | margit can't control other helpers. The credential is ephemeral where git supports it |
| A hand edit to `names/` needs a pod restart (T3.14) | Claims are written once. #33 adds detection before claims can change |
| Request floods from one address or principal (T1.19c) | Per-address limits belong at the ingress, which sees the client's address. Per-principal fairness waits for "Quotas and limits" |
| Bucket space used by one principal's pushes (T2.9b) | The total has no limit, and committed history is kept forever. A limit waits for "Quotas and limits" |
| Replaced packs stay on an idle pod or in old bucket versions (T2.11) | Compaction keeps every object, so a replaced pack holds only objects the repository still has. A purge ([#147](https://github.com/KimNorgaard/margit/issues/147)) must also clear pod caches and noncurrent versions |
| Cache thrashing between tenants (T2.9) | An evicted repository costs a download and stays correct. A principal can only evict repositories it can read |

## Open items

None.
Every threat above is controlled or accepted.

## Deployer requirements

margit relies on the deployer for:

- Live bucket write and delete access limited to the pods and named administrators.
- For accounts, a separate backup administrator and principal, with the pod limited to reads, retention inspection and conditional creates in the recovery bucket.
  Deny the pod permission to delete records or change retention.
  Keep the [COMPLIANCE locks current](deployment.md#keep-archive-records-under-retention) and retain checksums, timestamps and historical verification keys outside the live trust domain.
  Fence old archive credentials before [recovery](recovery.md#recover-the-account-directory).
- Store-side encryption and IAM for bucket read access.
- `audit/` under versioning or S3 Object Lock, and the store's access logs, where deletions must be detectable.
  Not every store supports this safely, and Object Lock needs a retention set on each object, not a default one ([recovery.md](recovery.md#versioning)).
- TLS at the ingress, and protection of the ingress-to-pod hop, for the forge too.
- Callback queries of the forge kept out of ingress logs.
- An identity provider that accepts each authorization code only once.
- Request rate and connection limits per client address at the ingress.
- A NetworkPolicy on the admin listener.
- The signing key, token key, OIDC client secret, webhook secret and store credential Secrets readable only by the pods.
- The forge's Secrets readable only by the forge pods, except the client secret for the session routes and the reviewer secret, which the storage pods also read.
- `Authorization` headers kept out of the logs of the forge's ingress.
- The OIDC scope map writable only by administrators, because it decides who gets `host:admin`.
- An `https` endpoint for an S3-compatible store.
- Pod and operator clocks synchronized, within 1 minute.

## Updating this document

Update this document in the same change when a change:

- adds or removes a trust boundary, an asset or an actor,
- changes a control or a test named here,
- closes an open item or accepts a new risk.
