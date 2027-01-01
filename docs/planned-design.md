# Planned design

This document holds the design of features that are not built yet.
[concepts/](concepts/architecture.md) describes what runs today, and [features.md](features.md) lists every feature with its milestone.
Use these notes to scope the feature issue and identify [decisions that need an ADR](../CONTRIBUTING.md#when-an-adr-is-required).
Accepted ADRs take precedence over these notes.
When a feature is built, its text moves to `docs/concepts/` and the [specs](spec/).

## Overview

The storage pods gain SSH, OpenFGA and the rest of policy.
The optional forge adds a projector for repository activity.
The diagram shows the proposed full deployment.
The forge UI that runs today browses public repositories, and private ones after sign-in ([ADR 0075](adr/0075-browser-sessions.md)).
It also shows pull requests, their changes and their comments to signed-in users, who can comment on, close and describe them if the operator turns the [pull request forms](how-to/deploy-forge.md#browser-forms-approval-links-and-reviewers) on, and open and refresh them if the forge can also [register them](how-to/deploy-forge.md#register-pull-requests-in-storage).
It calls the Storage API directly from the server ([concepts/forge.md](concepts/forge.md)).
The [Forge API](concepts/forge.md#profiles-and-pull-requests-in-postgresql) already serves pull requests, versions, diffs, comments, approvals and merges.

```mermaid
flowchart TB
    client[git client / Flux / Tekton]
    cli[margit CLI]
    ui[Web UI]

    subgraph forge[Forge - optional]
        fapi[Forge API]
        proj[WAL projector]
        pg[(Postgres)]
    end

    subgraph storage[Storage pods]
        git[Smart HTTP / SSH + Storage API]
        pol[Policy package]
        events[Event bridge]
    end

    rebac[(OpenFGA)]
    bucket[(Object storage<br/>manifests, WAL entries, packs)]

    client -->|Smart HTTP, SSH| git
    cli --> git
    cli --> fapi
    ui -->|browse| git
    ui -->|review| fapi
    fapi -->|merge, browse, compare| git
    proj -->|read WAL via Storage API| git
    proj -->|derived indexes and cursors| pg
    fapi -->|collaboration records| pg
    git --> pol
    pol --> rebac
    git --> bucket
    events --> bucket
    events -->|webhooks| client
```

## SSH transport

| Transport | Milestone | How it works |
|---|---|---|
| SSH | Git compatibility | `golang.org/x/crypto/ssh` server runs the same commands over the session channel |

The [SSH session and stream handlers](spec/15-git-ssh.md) still need repository authorization, cache and hook integration and startup wiring.
[ADR 0136](adr/0136-ssh-git-sessions.md) calls for a private cache per command and a fresh snapshot check before committing a push.

- All pods share one host key, loaded from a Kubernetes Secret, so clients never see a host-key change.
- On pod termination, the server stops accepting new connections and lets running sessions finish within the termination grace period.

| Client | Credential | Milestone |
|---|---|---|
| git over SSH | SSH login key registered to an account on the storage page ([ADR 0135](adr/0135-ssh-login-grants.md)) | Git compatibility |

## Trusted-proxy authentication

| Client | Credential | Milestone |
|---|---|---|
| Behind an identity-aware proxy | Proxy-asserted identity, with mTLS or a shared secret | Git compatibility |

## Push certificates

margit will run `git receive-pack` with these settings:

- `receive.certNonceSeed` from a Secret shared by all pods, and `receive.certNonceSlop`, so push certificates verify when the two HTTP requests of a push hit different pods.
  Git derives the nonce from the repository path too, so every pod uses the same cache path for a repository.

## Repository rename and transfer

A pod never reads a name claim twice, so this feature must first let a pod detect a stale repository ID from the manifest ([concepts/storage.md](concepts/storage.md#names-organizations-and-repository-ids)).

- A rename or transfer is serialized through the repository's manifest:
  1. CAS the manifest to record the pending new name.
     A second rename of the same repository fails here.
  1. Claim the new name with a create-only write.
  1. Replace the old name with a redirect.
  1. CAS the manifest to finish the rename.

  A crash between steps leaves the pending name in the manifest, and the next operation on the repository completes or rolls back the rename.

## Policy

Admission runs authorization first ([concepts/identity-and-policy.md](concepts/identity-and-policy.md#principals-tokens-and-visibility)), then these steps in order, and each step fails closed:

1. Host baseline policy.
1. Repository ref rules.
1. Signature, approval and status-check requirements.
1. External admission webhooks, for secret scanning or org-specific checks.

Policy data comes from three places:

| Data | Source | Evaluated |
|---|---|---|
| Ref rules (protected refs, required signatures, approvals and checks) | The repository's manifest ([ADR 0093](adr/0093-ref-policy.md)), plus the host baseline | Locally, against the same manifest snapshot as the CAS |
| Attestations (approvals, status checks) | Typed WAL entries | Locally, from the [review index](adr/0089-review-index.md) that the manifest snapshot names |
| Identity relations (members, teams, roles) | OpenFGA | Remote call, with a short-TTL decision cache |

- A host baseline policy applies to every repository from the first push.
  Repository policy can add restrictions but never remove the baseline's.
- OpenFGA is the only external service policy talks to, and policy calls it through the `authz` interfaces ([principles](principles.md#abstractions-at-known-seams)).
- With OpenFGA, facts margit owns, such as which organization a repository belongs to, are sent as contextual tuples on each check.
  margit never writes them to OpenFGA, so they can't drift.
  Facts OpenFGA owns (organization members, teams and roles) are managed through the membership API in storage.
- If OpenFGA is unreachable, pushes and reads that need it are rejected.
- The host baseline policy can forbid public repositories entirely, which suits internal deployments.
- Commit signatures and push certificates use whatever keys users choose.
  Policy has a per-algorithm allowlist, so an operator can stop accepting `ssh-ed25519` without a release.

### Ref policy

[ADR 0093](adr/0093-ref-policy.md) is the accepted design for protecting branches.
[concepts/identity-and-policy.md](concepts/identity-and-policy.md#branch-protection-and-change-control) covers it, because all of it is built.

[ADR 0098](adr/0098-required-status-checks.md) is the accepted design for required checks.
[Spec 5](spec/05-wal.md) and [Spec 13](spec/13-storage-api.md) cover what exists, which is the format of a result in the review index, the WAL entry that records a report, and the routes that report and list results.
[Authorization](concepts/identity-and-policy.md#principals-tokens-and-visibility) has the scope `check` for reporters.
The [ref policy](concepts/identity-and-policy.md#branch-protection-and-change-control) holds the checks that a rule requires, and pushes to a branch with such a rule are refused.
A merge into it looks up the results.
An admin sets such a rule through the Storage API.

- A rule names each required check and the service account that reports it.
- A merge to a branch with required checks needs `success` from that account for the exact source commit.

[ADR 0134](adr/0134-required-ssh-signatures.md) specifies required SSH signatures.
The [wire format, policy hash, API fields and admission checks](concepts/identity-and-policy.md#required-ssh-signatures) exist.
Storage still refuses all pins.
Release N needs to allow renewal and removal but refuse a current-revision PUT that adds a pair to any branch.
Only N+1 or later can add pins, after all pods can enforce them.

Rules for tags and the host baseline need their own decisions.

### CODEOWNERS

- Path-scoped approval rules read `CODEOWNERS` from the target ref's current tip in the manifest snapshot, never from the pushed commit.
  A push can't grant its author ownership.
- For a new ref, `CODEOWNERS` is read from the default branch.
  If neither exists, only organization owners can approve.
- A change to `CODEOWNERS` needs approval from the current owners of that file.
- Team entries resolve through OpenFGA.

### Merging protected refs

A protected ref accepts only a fast-forward to a commit that already satisfies its rules.
The forge's merge button moves the ref to the pull request's head commit.
It never creates a merge or squash commit on the server.

- Approvals and status checks bind to the head commit, so they stay valid at merge time.
- Commit signatures are the authors', made on their own machines.
- A pull request whose head isn't a descendant of the target tip must be rebased first, and the new head needs fresh approvals and checks.

Server-created merge commits need a margit merge key in the trust root and a rule for matching the merged tree to the approved one.
That is a later ADR.

## Attestation

| What | Proves | Mechanism |
|---|---|---|
| Commit signature | Who holds the key that signed the commit, which can be someone else than the author it names | SSH first ([ADR 0104](adr/0104-ssh-commit-signatures.md)). The [keys and results](concepts/identity-and-policy.md#ssh-commit-and-tag-signatures) exist in the Storage API, and the web UI shows them. GPG, x509 and gitsign later |
| Ref-update record | Who moved the ref, from which OID to which | Push certificate (`git push --signed`) verified in `pre-receive`. The WAL entry records the signer, or the authenticated principal for unsigned pushes |
| Approval | A reviewer approved a head commit for a target ref | Typed WAL entry |
| Status check | A CI system reported a result for a commit | Typed WAL entry, posted through the Storage API |

- A push certificate is signed by the client, so it proves the pusher's intent.
  `pre-receive` checks both `GIT_PUSH_CERT_STATUS` and `GIT_PUSH_CERT_NONCE_STATUS`, because git doesn't reject a bad certificate on its own.
- Approvals and native status checks posted through the API are signed by margit, so they prove which authenticated principal reported them.
  An approval signed with the reviewer's own key is a later addition.
- Storing attestations as WAL entries makes them ordered, signed and atomic with ref updates, with no ref namespace to manage.

Verifying a signature is the easy part.
Most of the work is trust-root management: which keys are valid for which identity at signing time, plus rotation and revocation.

## APIs and CLI

The Storage API gains rename, transfer, provenance, getting and listing merges, and membership.

- Browse and compare need git objects, so they stay in storage.
  The Forge API proxies them.
- The forge reads the WAL through the Storage API and never reads the bucket.
  Its projector cursor lives in Postgres.
- The [`margit pr` commands](reference/cli.md#pull-requests-margit-pr) use the Forge API.
- Subcommands for a part that isn't deployed report that it is missing.
  They don't fail in some other way.

## Forge

[ADR 0078](adr/0078-forge-persistence.md) separates collaboration records from indexes that the forge can rebuild.

- PostgreSQL holds the [profiles and pull requests](concepts/forge.md#profiles-and-pull-requests-in-postgresql) and the [schema migrations](how-to/deploy-forge.md#forge-postgresql-database).
  Only a version that the forge [registered in storage](spec/14-forge-api.md#52-registering-in-storage) can qualify for independent review.
  A pull request that was opened without registration never does.
  Back up these records separately from the bucket.
  If PostgreSQL is unavailable, affected operations return 503.
  Git and lightweight browsing continue through storage.
- The planned `margit-forge project` command will validate stored positions at startup.
  It will apply each batch from the [projector](concepts/architecture.md#reading-repository-activity) and advance the cursor in one transaction.
  Replaying an entry twice has the same effect as replaying it once.
  After a restore, the same sequence can name a different entry.
  The projector therefore stores the `repository_id`, `seq` and `entry_id` that [WAL read returns](spec/13-storage-api.md#91-entry-ids) with its cursor, and checks the cursor before it applies newer entries ([ADR 0115](adr/0115-wal-entry-id.md)).
  Every storage pod must run a release with both ID fields before the projector is turned on.
  After `Continue`, the projector applies the newer entries.
  After `Mismatch` or `Rewind`, block affected collaboration operations and reconcile with storage before rebuilding the projection.
  After an error, the projector keeps its cursor, applies nothing and reports the failure.
- Before restoring either store, even one repository manifest, stop affected collaboration writes and drain in-flight operations.
  After the restore, reconcile identities, versions and operation outcomes before reopening affected records.
  Keep disputed results blocked.
- Storage and the forge each refuse delayed requests from before a restore.
    - Storage refuses delayed registrations, approvals and merges, because the operator gives every affected repository a new `restored-` marker ([ADR 0087](adr/0087-review-storage.md#restore)).
    - The forge refuses delayed collaboration writes, which storage never processes.
      It does so [today](concepts/forge.md#profiles-and-pull-requests-in-postgresql) for opening, refreshing, commenting, closing and editing a description, for listing requests and for reviewer assignments.
      The operator replaces the forge's CSRF key, which makes the intent value of a Forge API write ([ADR 0099](adr/0099-forge-writes-after-restore.md)), the consent value of a listing request ([ADR 0097](adr/0097-reviewer-consent-after-restore.md)) and the token of a browser form stale.
- Storage verifies identity, permissions and admission independently of PostgreSQL.
  It records the facts needed to enforce independent review and decides whether a fast-forward can commit.

## Open questions

- The admission contract in detail: inputs, timeouts and webhook payloads.
- The decision cache TTL for OpenFGA checks, which trades check latency against how fast revocation takes effect.
- Post-quantum SSH host keys and key exchange, and what `x/crypto/ssh` supports when SSH lands.
- Whether the Storage API can start a compaction or a GC run on demand.
  Both run on a schedule today, and the API has only verify and usage.
