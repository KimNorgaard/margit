# 0112. Automatic pull request versions

- Status: accepted, the rule in "Consequences" that release N+1 is the first that writes version 5, only for commits to and compaction of a manifest that already has it, superseded by [0114](0114-version-five-review-hash.md)
- Date: 2026-12-27
- Feature: [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53), for [#1122](https://github.com/KimNorgaard/margit/issues/1122) and [#1123](https://github.com/KimNorgaard/margit/issues/1123)
- Supersedes, only for the two routes and automatic versions below:
    - Who requests, authors and resends a version in [0076](0076-pull-request-versions.md), [0078](0078-forge-persistence.md#ownership-and-availability), [0087](0087-review-storage.md#operations) and [0090](0090-browser-review-actions.md#session-routes), and 0076 giving the forge credential no registration.
    - The forge looking up the registration after a lost reply or before a resend in [0076](0076-pull-request-versions.md), [0087](0087-review-storage.md#operations), [0090](0090-browser-review-actions.md#registration-and-retries) and [0102](0102-registration-manifest-cap.md#refusal-and-unknown-outcome).
    - What ends an attempt after a refusal, and the write check before publication, in [0090](0090-browser-review-actions.md#registration-and-retries).
    - The late size check in [0102](0102-registration-manifest-cap.md#check), registrations keeping that order in [0107](0107-merge-manifest-cap.md#check), and 0102's record of sends and end of an attempt after `manifest_too_large` in ["Refusal and unknown outcome"](0102-registration-manifest-cap.md#refusal-and-unknown-outcome).
    - The client file in [0087](0087-review-storage.md#forge-credential) and nine record kinds in [0098](0098-required-status-checks.md#storage).
    - For a repository with an automatic version, manifest versions 3 and 4 in [0087](0087-review-storage.md#formats), [0089](0089-review-index.md#signed-root) and [0093](0093-ref-policy.md#storage), and only version 4 having `ref_policy`.
    - Only `CancelMerge` having a `forge:` actor in [0101](0101-forge-cancellation-actor.md#signed-entry), the `actor` values in [0026](0026-audit-log.md#who-acted), and WAL read returning it unchanged in [0035](0035-storage-api-wal-audit-read.md#wal-entries).
    - The actor taken from the principal in [0033](0033-storage-api-foundation.md#endpoints), only for `automatic-versions`, because `moved-versions` writes no entry.
    - The wrapper's checks and 404 in [0033](0033-storage-api-foundation.md#routes-and-authorization), the challenge in [0020](0020-authn-authz-admission.md#smart-http), the decoder's error text in [0038](0038-storage-api-openapi.md#wire-changes), and other routes keeping credentials and challenges in [0101](0101-forge-cancellation-actor.md#decision), [0108](0108-merge-receipt-credentials.md#decision) and [0110](0110-merge-ticket-credential.md#what-an-answer-means).

## Context

After a push, somebody must press Refresh before the new commits can be reviewed.
The page also offers it when only the target moved, even if the source needs a rebase.
The forge then holds no person's token, so it can't register a version.

## Decision

The forge registers a version when the source of an open, registered pull request has moved, never when only the target moved.
A move away and back counts, even if the source ends at the same OID.
The forge polls, so a burst of pushes between two polls gives one version, for the last source move it observed, and not one per push.
This is off by default, and a push never waits for the forge.

The entry's actor is `forge:<client-id>`, with the authenticated client ID, and the request carries no person's credentials.
The forge is the version's author, but it is a service and can't approve.
A push by someone other than the opener changes neither the opener nor the account the push is attributed to.
The opener and introducers stay excluded under [ADR 0086](0086-approval-attestations.md#what-counts-at-merge), and comments and approvals stay on their version.

### Storage routes

A client in `-forge-clients-file` needs the new list `automatic_versions`, a subset of its `repositories`.
Two POST routes under `/-/api/v1/repos/{org}/{repo}/review/` take only `Margit-Forge-Client`, with the [checks of ADR 0110](0110-merge-ticket-credential.md#before-the-body) except its flag, and answer a missing permission like a missing repository (403).

- `moved-versions` takes a bounded list of pull request and version IDs, and returns from one manifest whether each branch moved and its last `seq` (`source_seq`, `target_seq`).
- `pull-requests/{id}/automatic-versions` takes new and previous version IDs and the observed `source_seq`, and returns both tips and the merge base.
- Both name the repository ID and marker, need a complete index, and return no ref name, account ID or subject.
- Neither accepts a person, ref or commit, because storage takes refs from its record and tips from the manifest that the CAS replaces.
- Both answer 400 with the same fixed message to every body that the JSON decoder refuses, such as malformed JSON or an unknown or duplicate field.
  The decoder's own text can repeat what the body holds.

| State, first match on every CAS attempt | Answer to `automatic-versions` |
|---|---|
| Same client and request already registered | The first answer and no write, even if a branch moved since |
| Version ID otherwise in use, or previous version unregistered | 409 |
| `source_seq` later than the source's last move | 409 `source_seq_ahead`, not final |
| `source_seq` earlier than that move or not later than the previous version, or the move already has an automatic version | 409 `superseded`, final because `seq` only grows |
| Branch gone, no merge base or an ADR 0087 limit exceeded | 409 |
| Manifest over the [cap](0102-registration-manifest-cap.md#check) | 409 `manifest_too_large`, before any upload |
| None of these | One CAS commits the version and source move |

### Formats

- Entry body `RegisterAutomaticVersion` and record kind 10 hold the request, client ID, tips and merge base, and kind 11 holds each pull request's last source move with an automatic version.
- The entry follows the [header rules of ADR 0101](0101-forge-cancellation-actor.md#signed-entry), WAL read shows the actor as `forge` and no body, and audit events never use `forge:`.
- Every version lookup, including approval, withdrawal and merge, reads kinds 4 and 10 from one manifest.
  An ID in both is corrupt, an unreadable path refuses the operation, and a person can't register an ID in kind 10.
- `Registration` gains `automatic`, true only with an empty author, which the [merge preflight](0099-forge-writes-after-restore.md#merge) compares and older clients refuse, and never shows the client ID.
- The first automatic version raises the manifest to `schema_version` 5 for good, with `review` required and `ref_policy` optional.
  Releases before N (see the rollout) refuse it, because they could miss kind 10 and register the same ID again.

### Forge

With `margit-forge serve -automatic-versions`, every pod polls and compares state.

- It first commits a pending row with the whole request, one per pull request and `source_seq`, so all pods send the same request.
- It publishes the answer only if the pull request is open and `moved-versions` reported its current version as moved at that `source_seq`.
- A row never blocks a close, a merge or a person's refresh, and waits while a merge is pending.
  If that merge is cancelled, the forge resumes the row and compares the source again, so it finds a move made in the meantime.
  A close, completed merge, `superseded` or a version registered after the move ends it.
- After any other refusal or an unknown outcome, it resends the same request, with a stored wait that doubles from 10 seconds to 15 minutes.
  This includes `manifest_too_large`, because compaction can make room.
  It doesn't look up the registration first, because that needs a person's token, and storage gives the first answer again if the version was registered.
- After a [restore](0087-review-storage.md#restore), storage refuses the marker.
  If a row is lost otherwise, storage refuses a second ID for that move, and Refresh or the next push continues.

GET of a pull request adds `source_moved`, `target_moved` and `fast_forward`, and Compare with `review=true` returns both `seq` values from the manifest of its tips.
The forge uses `moved-versions` only with the permission and if both match, after one retry, and otherwise a different tip means moved and an equal one unknown (null).

| Current tips | `fast_forward` | Refresh form, checked again on submit |
|---|---|---|
| Source ahead of target | `possible` | If either branch moved |
| Diverged | `rebase_needed`, with advice to rebase and push | Only if the source moved |
| Target contains source | `integrated`, still `open` because [ancestry doesn't prove a merge](../prior-art.md#merge-retries-and-recovery) | No |
| Branch gone, no merge base or failed comparison | null, with any known reason | No |

## Alternatives

- **The pusher or opener as author.** The log would name a person who asked for nothing.
- **A user token, service account or registration reads.** Each gives the forge more than it needs.
- **New fields in `ReviewVersion`.** Its author must be a person.
- **Deduplicate only in PostgreSQL.** A lost row or faulty forge could add versions without a bound.
- **Register during the push.** Storage doesn't know the current version or whether the pull request is open.
- **A version for each target move.** Every merge to `main` would add one to every open pull request.

## Consequences

- Roll out in this order:
    1. Ship the list of earlier versions with their comments ([#1124](https://github.com/KimNorgaard/margit/issues/1124)).
    1. Upgrade all storage pods to release N, the first that reads version 5, then to N+1, the first that writes it ([Spec 4](../spec/04-formats.md#62-release-compatibility-policy)).
    1. Upgrade the forge, add the permission, which storage before N+1 refuses at startup, and set the flag.
- Removing the permission or flag stops automatic versions.
  A repository that has one can't go back to a release before N, other repositories keep their version, and the API fields are additive.
- The forge database needs a migration, and pull requests without a stored repository name wait for their next refresh.
- A stolen credential with the permission and known IDs learns branch movement, tips and merge bases, and can add one version per source move, which voids no valid approval.
- `just perf` measures the loop and each page's comparison before the interval and list limit are set.
- Update the architecture, threat model, guides, `docs/ui.md`, and Specs 1, 4, 5, 9, 11 to 14 and their traceability.
- Test every table row, a burst between polls, a move away and back to the same OID, a push by someone other than the opener, a cancelled merge, credential isolation, lost replies, overlapping sends, races with refresh, merge and close, restore, both lookup kinds and mixed releases.
