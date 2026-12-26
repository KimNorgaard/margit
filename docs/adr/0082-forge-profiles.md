# 0082. Forge profiles and automatic handles

- Status: accepted, the rule that others see a handle only beside a collaboration record, only for signers, superseded by [0104](0104-ssh-commit-signatures.md)
- Date: 2026-12-23
- Feature: [Forge profiles and automatic username assignment #720](https://github.com/KimNorgaard/margit/issues/720)

## Context

[Forge persistence](0078-forge-persistence.md) stores profiles in PostgreSQL, keyed by [storage account ID](0077-storage-accounts.md).
People need a readable name without filling in a form.
The [caller API #718](https://github.com/KimNorgaard/margit/issues/718) is proposed to return the subject and account ID but no claims.
The forge verifies claims only in its [sign-in callback](0075-browser-sessions.md), and browsing must work without a database.

## Decision

- **Record.** A new package `internal/forge/profiles` owns the table `margit_collaboration.profiles`.
  It holds only `account_id` (primary key), `handle` (unique) and `created_at`.
- **Identity.** `Auth.Redeem` also returns the verified `sub` and the configured claims from the ID token that creates the session.
  After storage creates that session, the callback exchanges it for a read token and calls the caller API.
  Create a profile only for a human with an account ID whose returned subject equals the [issuer-qualified](0025-oidc-subject-issuer.md) `sub`.
  Profile code receives no tokens, and claims are never stored, logged or put in a cookie.
  This is an internal forge write, so the browser session stays read-only.
- **Default handle.** Use `user-` and the first 16 lowercase base32 characters of the SHA-256 of the account ID.
  It reveals no claim.
- **Claim handle.** An operator can select one string claim and a format, `full` or `local-part` (the text before `@`).
  Without an `@`, `local-part` uses the entire string.
  Lowercase ASCII, replace each run of other characters than `a-z0-9` with `_`, and trim `_` from both ends.
  Use the default handle if the claim is missing, not ASCII, empty or over 64 characters after normalization, reserved or already taken.
  The `email` claim also requires `email_verified` to be the JSON value `true`.
  Reserve `admin` and `margit` plus operator entries normalized by the same rules as candidate handles.
- **Example.** With the `email` scope, `-profile-handle-claim=email` and `-profile-handle-format=full` (new flags), verified `kn@netic.dk` becomes `kn_netic_dk`.
  This is off by default because the handle exposes the address.
- **Concurrency and retries.** In one transaction, insert with `ON CONFLICT DO NOTHING`, then read by account ID.
  If no row exists, the handle is taken, so insert the default handle the same way and fail if that is taken too.
  The account ID is the idempotency key required by ADR 0078, the fixed request is "create this account's profile", and the row is the result.
  Claims are not part of the request, so the first commit wins and a retry after a lost reply returns that row.
- **Stability.** Never refresh, change or reuse a handle.
  Later sign-ins, email changes, linked logins and new settings leave it alone, and [renames #727](https://github.com/KimNorgaard/margit/issues/727) need their own decision.
  After a restore, block assignments until operators reconcile missing reservations against retained history.
  If reservations cannot be recovered, keep assignment disabled.
  Permissions, authorship and reviewer equality use the account ID, never the handle.
- **Visibility.** `GET /-/profile` shows a signed-in user their own handle.
  Resolve the caller afresh, returning 401 without a valid session, 403 on denial, 404 without a bound profile and 503 on an unavailable dependency.
  Others see it only beside a collaboration record in a repository that storage lets them read.
  There is no public profile page or list, and [search #721](https://github.com/KimNorgaard/margit/issues/721) defines its own checks.
- **Outage.** Without a configured database, profiles are off.
  On invalid credentials, suspension, denial or a subject mismatch, refuse sign-in and issue no session cookie.
  On a transient caller or database failure, skip the profile, keeping sign-in available for browsing.
  Limit the profile step to two seconds and log no identity data.
  The next sign-in tries again, and `/-/profile` returns 503 while the database is unavailable.
  Startup and repository pages never wait for PostgreSQL, and Git never uses it.

## Alternatives

- Numbered suffixes on a collision create lookalike names that depend on sign-in order.
- Refusing sign-in on a collision would let a display name block access.
- Matching profiles by email could give a reassigned address someone else's profile.

## Consequences

- The table is an additive migration, and no storage format or API changes.
  A user who has only used the CLI has no profile until a browser sign-in, and their records show no handle.
- Operators should select a claim users cannot edit, because the first user to claim a name keeps it.
- Test every fallback, the example, email changes, two logins of one account, subject mismatch, suspended accounts and visibility.
  On PostgreSQL, race sign-ins for one account and for one handle, and lose a commit reply.
  Stop PostgreSQL before startup and during sign-in, and check that browsing and Git still work.
