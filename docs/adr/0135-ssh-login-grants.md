# 0135. SSH login keys and eight-hour grants

- Status: accepted
- Date: 2026-12-31
- Feature: [SSH transport #45](https://github.com/KimNorgaard/margit/issues/45)
- Supersedes only the action lists in [0021](0021-visibility-and-builtin-authorizer.md), [0033](0033-storage-api-foundation.md) and [0081](0081-caller-identity.md) for `ManageSSHKeys`, and the [0023 login state and callback result](0023-oidc-login.md#endpoints) for this sign-in.

## Context

A [storage account](0077-storage-accounts.md) identifies a person but grants no repository access.
The built-in authorizer needs scopes, and group membership can change.
[SSH login](../prior-art.md#lessons-for-ssh-transport) needs a persistent key and a separate, expiring grant.

## Decision

### Storage page

Keep the page off until the SSH transport and algorithm decision is accepted.
Enable it on storage with OIDC, accounts and `-ssh-login-forge-url` set to the forge's public HTTPS origin, or `none` only without a forge.
The forge's `-ssh-login-storage-url` names storage's public HTTPS origin and adds only a link.
Both flags are independent of review settings.
Each server refuses startup if the peer shares its `-public-url` hostname even across ports ([0091](0091-browser-approval.md#rollout)).

- The link and renewal use `GET /-/ssh/login`, always starting OIDC with `max_age=0` and `LoginState` version 4.
  Follow [0091](0091-browser-approval.md#sign-in) for callback, origin and form checks.
  Require both [account checks](../spec/09-auth.md#77-account-checks-at-sign-in) and verified `auth_time` between login start minus one minute and callback plus one minute.
- Issue only a ten-minute `__Host-margit-ssh` cookie (`SSHLoginConfirmation`, separate MAC domain) binding subject, account, token ID, times and Git scopes.
  If Git scopes are empty, exceed 2 KiB encoded or make the cookie exceed 4 KiB, omit them and allow only listing and revocation.
- `GET /-/ssh/keys` lists fingerprints, types, state and expiry.
  Form POST there prepares or confirms add, renewal or revocation (64 KiB maximum).
  Both require the cookie and host action `ManageSSHKeys`, granted by default to humans.
  Storage checks the active account and permits only its own keys.
- Add requires a public key and [proof](0104-ssh-commit-signatures.md#routes) under `margit-ssh-login` over `margit-ssh-login-v1`, storage origin and account ID, each followed by LF.
  Accept only key types enabled for SSH login by the transport decision.
  Login and signing registrations are independent.
- Show subject, account, action, fingerprint, exact scopes and expiry.
  Bind them and the key's event ID or absence to this sign-in with a MACed form token expiring with the cookie.
  Reject stale forms and recheck expiry, authority, ownership and revocations on each write attempt.

### Repository access

- Add or renew replaces one key's grant until eight hours after the earlier of `auth_time` and callback, without leeway.
  Keep confirmed repository read and write scopes from sign-in including wildcards, reduce repository `admin` to `write` and drop everything else.
  Renewal requires a newer sign-in and no key upload.
- Verify the SSH signature before reading the registry and authenticate by canonical key type and SHA-256 fingerprint.
  At authentication and before every authenticated command reread the grant and key and check ownership, [suspension and cutoff](0083-account-suspension.md#enforcement) and token and subject revocations.
  Reject unauthenticated commands, revoked keys, missing or expired grants and failed checks even for public reads.
  Admitted commands may finish.
- Authorization and admission get subject, grant token ID and scopes.
  Pass the [checked account ID](0088-checked-account.md) separately through every push retry for the signed entry.
  [OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31) and [membership #32](https://github.com/KimNorgaard/margit/issues/32) can replace grant lookup without changing registered keys.

### Persistence

- New `internal/sshlogin` stores protobuf `SignedSSHLoginKeys` covering `SSHLoginKeys` in its own signature domain at `auth/ssh-login-keys`.
  Follow [signer key writes](../spec/03-bucket-layout.md#410-signer-keys) for directory binding, generation checks, conditional writes and lost replies.
  Refuse missing or invalid state and generations below the highest known before sending the read.
- Cache the verified epoch for anonymous login before enabling SSH and its pages.
  Retry transient startup failures in the background at most once per minute.
  Missing or invalid state or a changed epoch disables only SSH and its pages until restart after repair.
  HTTP Git and readiness stay independent.
- Reserve one registry read slot per pod for each of SSH authentication, authenticated commands, authenticated browser requests and authenticated revocation.
  Authentication attempts and commands may share reads within their own slot only if the read starts after all participants arrive.
  Refuse the request after 30 seconds including wait and read.
- Keep fingerprint, type, permanent owner ID, event ID, revocation and optional `SSHGrant` (subject, token ID, sign-in time, scopes and expiry).
  Limit the registry to 4 MiB, 512 active keys and 8,192 total.
  Each owner, even suspended, can have five active and 50 total.
  Reserve 4 KiB per active entry including the largest grant and framing.
  Revocation frees the active slot and permanently bars the fingerprint with a tombstone of at most 192 bytes.
  At capacity refuse adds without eviction and preserve renewal and revocation.
- Operators use `margit-store ssh-login-keys init` once and `sign` to verify and re-sign before key retirement.
  `revoke <fingerprint>` revokes any owner's key, including a suspended owner's.
  `exempt` sets a flag on one tombstone excluding it only from its owner's 50-key limit.
- Write signed [audit](0026-audit-log.md) events before issuing a cookie (`SSHLoginIssued`, subject, ID, expiry) and each registry write attempt including operator revocation (`SSHLoginKeysChanged`, actor, operation, directory, epoch, proposed generation and applicable fingerprint, type, owner, grant ID and expiry).
  Record exact reduced scopes at issuance, add and renewal, never credentials or proofs.
- Stop every pod before `restore` and verify the backup against its SHA-256 digest kept outside the bucket as in [0104](0104-ssh-commit-signatures.md#rotation-and-recovery).
  Verify the independently retained signed audit events and require the operator to attest to complete coverage from backup through shutdown, including attempts in flight at backup.
  Preserve the backup's owners, tombstones and exemptions, clear grants and apply every attempted revocation.
  Tombstone every fingerprint absent from the backup that anyone attempted to add.
  Exempt all tombstones created by restore from the owner limit.
  Audit events confer no rights, so operators must reapply any later exemptions.
  If evidence is missing or registry limits would be exceeded, refuse restore and require a newer verified backup or keep SSH off.
  `init` and `restore` generate a fresh random epoch bound into login state and confirmation.
  Reread and match the epoch after OIDC, on each page request, at grant issuance and before each form CAS.

## Alternatives

- Permanent scopes outlive group membership.
- [WriteSelf](0104-ssh-commit-signatures.md#routes) prevents read-only users from revoking their keys.

## Consequences

- Group changes can take eight hours to apply.
  A fresh pod can accept a replayed signed registry and its unexpired grants.
  A later write can make the loss of revocations permanent and allow renewal.
  After rollback, reconcile revocations with the independent audit history before restarting SSH.
  The bucket alone cannot reveal missing final events.
- At the total key limit, additions stop permanently, even with exemptions.
  Accept the [GCS limit](../spec/02-object-store.md#a4-write-rate-per-object) of one write per second for all registry changes, including renewals.
- The formats and page are additive and opt-in.
  Replace [planned API registration](../planned-design.md#ssh-transport) with this page at implementation.
- Test both deployments, host separation, ownership, stale forms, clock skew, push attribution, races and restore.
  Test transient and permanent startup failures, capacity, exemptions and owner and operator revocation under load.
  Check renewal, expiry and revocation across pods and on open connections.
