# 0143. Edit branch protection on storage

- Status: accepted
- Date: 2027-01-01
- Feature: [Branch protection in settings #1536](https://github.com/KimNorgaard/margit/issues/1536) and [Web navigation and settings #1515](https://github.com/KimNorgaard/margit/issues/1515)
- Supersedes only for this editor the login state and callback result in [0023](0023-oidc-login.md#endpoints) and the restriction of `ReadSelf` to the caller route in [0081](0081-caller-identity.md#decision).

## Context

A repository administrator [replaces every branch rule](0093-ref-policy.md#setting-a-policy) in one write.
The forge's [session token](0075-browser-sessions.md#storage-contract) is read-only and [writable positions](0090-browser-review-actions.md#session-routes) make no distinction between write and admin.
[Storage owns authorization](../concepts/architecture.md#why-storage-and-the-forge-are-split) and must support [administration without PostgreSQL](../principles.md#keep-core-operations-independent-of-postgresql).
The [web UI](../prior-art.md#lessons-for-the-web-ui) and [ref policy](../prior-art.md#lessons-for-ref-policy) lessons apply.

## Decision

### Sign-in and return

- Follow [0091](0091-browser-approval.md#rollout) with independent, optional HTTPS origins `-ref-policy-storage-url` on the forge and `-ref-policy-forge-url` on storage.
  Require distinct hostnames even across ports.
  Repository → Settings → Branch protection explains reauthentication and links to storage's new `GET /-/ref-policy/login` with only `org`, `repo` and `repository_id`.
- Bind these in `LoginState` version 5.
  Use storage OIDC with [0135](0135-ssh-login-grants.md#storage-page)'s `max_age=0`, verified `auth_time` and both account checks.
  Check the sign-in's authority before narrowing it to `<org>/<repo>:admin` for this editor alone.
  Issue no access token.
- Before final account confirmation require a signed `RefPolicyGrant` audit event recording subject, account ID, token ID, repository path and ID, issue time and expiry.
  Bind those values in a ten-minute `__Host-margit-ref-policy` cookie with its own MAC domain and [0091](0091-browser-approval.md#sign-in)'s protections.
  Only storage's new `GET` and `POST /-/ref-policy/edit` accept it and neither accepts other credentials.
- At callback, on every editor request and again after reading the body before each write, require unexpired authority, clear revocation checks, an active human account, matching path and repository ID, host `ReadSelf` and repository `Read` and `Admin`.
  Deny without disclosing rules on failure.
- On every outcome including cancellation and expiry, link to `/{org}/{repo}/settings/branch-protection` using the configured forge origin and verified repository names.
  Fall back to the forge root without verified context.
  Accept no return URL and send no result or credential back.

### Edit and confirm

Storage shares [Spec 13 §6.3](../spec/13-storage-api.md#63-ref-policy) validation and the `wal.SetRefPolicy` path with `internal/transport/storageapi`.
Apply [0091's page and POST protections](0091-browser-approval.md#page-and-approval), including origin and form token checks.

1. GET reads the rules and revision from storage.
   Keep drafts only in the storage page, outside URLs, cookies and logs.
1. The first POST previews the entire replacement against that revision.
   Show subject, account ID, repository path and ID, revision and every old and new rule including removals.
   Preserve and display exact ref bytes, approval counts, check contexts and reporters, signer accounts and fingerprints.
   Warn that approvals, checks or pins block branch creation.
   Refuse edits the page cannot display and round-trip in full.
1. Skip canonically equal rules and leave [restore renewal](0093-ref-policy.md#restore) to the API.
   Include [`ssh_signers_version: 1`](0134-required-ssh-signatures.md) even when removing the last pin.
1. Only an explicit **Replace entire policy** POST may write as the checked actor.
   Verify a separate MACed token binding the action, sign-in, repository ID, original revision and complete canonical request to the preview.
   It expires with the cookie.

### Outcomes

- On a stale preview or ordinary 409 reread under the same checks and show current rules alongside the preserved proposal.
  Require a fresh preview and confirmation against the selected current revision.
  Never rebase automatically.
- After [`manifest_too_large`](0119-check-and-policy-manifest-cap.md#decision) explain how to make room.
  After that refusal or a lost reply allow only an explicitly confirmed identical retry under the valid grant.
  An earlier attempt may still commit.
- Report only the rules and revision storage confirms, without attributing a matching policy to this attempt.
  A failed read, closed window or return proves nothing.
  The forge refreshes through its authorized read and shows unavailable on failure.

## Alternatives

- A forge session route would let a compromised forge replace protection for visiting administrators.
- A forge-supplied draft could remove rules before the administrator starts editing.

## Consequences

- The new browser and audit contracts are additive and nonbreaking.
  Following [ADR 0109](0109-review-grant-event.md#reading), the Storage API audit response exposes `ref_policy_grant` with the same fields as the event, including the revocable token ID.
  The ref policy API, existing session privileges, manifest and WAL formats stay unchanged.
- Under [Spec 4 §6.2](../spec/04-formats.md#62-release-compatibility-policy), release N adds readers for the login state, grant, confirmation and audit event.
  Only N+1 or later can issue them.
  If v0.2.0 ships the first readers, its branch protection page remains read-only.
- IdP group changes may take ten minutes to affect an issued grant.
- Test without PostgreSQL or JavaScript, with swapped tabs and repositories, forged returns, expired or revoked grants, lost permissions and denied audit writes.
  Race a controller, drop a committed reply, fail the reread and verify unchanged saves, pin preservation and explicit removal.
