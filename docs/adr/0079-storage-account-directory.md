# 0079. Storage account directory

- Status: accepted, directory version 1, the binding limit and uncached token checks superseded by [0083](0083-account-suspension.md)
- Date: 2026-12-22
- Feature: [Canonical accounts and external identity bindings #715](https://github.com/KimNorgaard/margit/issues/715)

## Context

[ADR 0077](0077-storage-accounts.md) gives a human one permanent account across sign-in clients.
Two storage pods can try to create the same binding, and a lost reply can hide which write won.
A valid signature authenticates a directory but cannot tell a new pod whether a restore dropped a later binding.
Reissuing an ID after that loss could let one person count as two reviewers.

## Decision

### Format and initialization

- `internal/accounts` reads the contended key `auth/accounts` by GET.
  Cap the entire object at 8 MiB before decoding.
  Limit encoded bindings, including their framing, to 7 MiB.
  Reserve 1 MiB for all other fields, framing and signatures.
  Bound the issuer and client configuration so the largest supported generation, recovery metadata and signatures always fit that reserve.
  The new protobuf `margit.v1.SignedAccountDirectory` wraps the encoded `AccountDirectory` and both [Spec 7](../spec/07-signatures.md) signatures.
  Sign the encoded payload, prefixed with `margit.v1.AccountDirectory` and a zero byte.
  Verify both signatures against configured trust before decoding the payload.
  Reject revoked keys.
- Version 1 stores a directory ULID, archive epoch ULID, generation, initialization and latest audit intent IDs, fresh 16-byte random writer token, configured issuer, confirmed client IDs by role and bindings sorted by exact subject bytes.
  Each binding stores the verified `sub`, account ULID and creation audit event ID.
  Reject unknown versions, duplicate subjects or account IDs, invalid fields and configuration mismatches.
  Read the current object for each resolution.
- An operator runs the new `margit-store account init` once for a fresh deployment with the same signing and audit configuration as storage.
  Confirm the common subject namespace and complete client set.
  Create an empty generation 1 with a fresh directory ID using a create-only write.
  Pin the directory ID, epoch ID and starting generation outside the bucket in every pod's configuration.
  Never delete or automatically initialize the directory.

### Publication and audit

- For every directory mutation, write a signed audit intent first under [ADR 0026](0026-audit-log.md).
  Include the actor, directory ID, proposed generation and writer token.
  For a binding include the proposed account ID and issuer-qualified subject.
  Abort on audit failure.
  Keep the initialization event ID in the directory.
  An intent alone never proves success.
- Only [provisioning policy #716](https://github.com/KimNorgaard/margit/issues/716) can authorize a new binding.
  Insert one binding in order to the verified set, advance the generation and replace the object by CAS against the version read.
  Preserve every existing binding and its event ID.
  Refuse new bindings beyond the binding limit without blocking existing bindings or operator maintenance.
- Follow the [conditional write rules](../spec/03-bucket-layout.md) with SDK retries disabled.
  After conflict or uncertain outcome, reread and verify the directory.
  Use the winning binding even if another pod won, subject to the recovery check below.
  On a definite conflict with no binding, retry from fresh state within the request deadline.
  If still uncertain, refuse issuance.
  Never use a candidate ID before confirmation.

### Recovery copy

- Require a separately administered backup bucket with independent retention and credentials for the storage account feature.
  Under `accounts/<directory-id>/<epoch>/`, create one immutable record per committed generation with its signed audit intent.
  Key records by generation.
  Start each epoch with a full signed snapshot.
  Later records contain the exact signed envelope headers and signatures, the changed fields, the inserted binding if any and SHA-384 digests of the prior and resulting directory bytes.
  Specify a canonical payload encoding in Spec 4 so replay reproduces the signed bytes exactly.
  Reject noncanonical encodings and verify every reconstructed directory.
  Retain the archive's independently recorded object checksums, timestamps and historical verification keys outside the live trust domain.
  The live directory remains the only source for login.
- Before a pod uses a generation or attempts the next mutation, `internal/accounts` exports the verified generation and signed intent to that key.
  The live payload retains the previous digest and mutation kind so any pod can reproduce the record after a crash.
  Require a byte match on conflict or lost reply.
  Cache confirmation only for the exact bytes on that pod.
  Before each routine CAS, bypass that cache and read back the current archive record.
  Abort the write if the record is unavailable or differs.
  Missing evidence, a mismatch or an uncertain copy blocks use.
  A candidate that lost the live CAS is never exported.
- Generations therefore form a contiguous history of usable states.
  Recovery reads consecutive keys in the pinned epoch from its pinned starting generation through the first confirmed absence with all writers fenced.
  A later live generation may have committed without export.
  In routine recovery verify and export any such live generation before proceeding.
  If lost, it could never have been used.
  An unmatched intent proves no binding.
  If retention or completeness is in doubt, keep provisioning disabled.

### Operations

- Upgrade all pods and tools before enabling accounts.
  Drain old login paths and exclude older pods after cutover.
  Directory failures must leave service-account Git access running.
- With writers stopped, `margit-store account clients` replaces the client set after renewed namespace confirmation for the same issuer.
  Validate against the old configuration and deploy the new one before restarting.
  For routine rotation, stop all old signers before `account resign` signs the verified set under replacement keys.
  Verify the live generation and its export under the replacement keys before retiring the old keys.
  Both operations use audited CAS, advance one generation, preserve every binding and confirm export.
- On suspected compromise never re-sign live data.
  Directory signatures have no [endorsement scope](0031-signing-key-revocation.md).
  Accept historical bytes signed by retired keys only for offline recovery against independently protected archival digests and historical trust records predating compromise.
  Quarantine unproven later changes and block account access and provisioning until independently reconciled.
- Before restoring either bucket, stop writers, fence delayed writes and disable provisioning.
  `margit-store account recover` checks the pinned ID and complete retained history, including unchanged prior bindings.
  Fence old archive credentials and keep disputed records for investigation.
  Restore the reconciled set under current keys with a fresh writer token and the next proven generation in a fresh epoch.
  Its snapshot records the parent epoch, last proven generation and digest.
  Pin the new epoch and starting generation outside both buckets before resuming.
  Audit first, CAS against the inspected live version or use create-only for a missing object in a fresh restore bucket, then confirm export before reopening.
  Never reset an installation with `account init`.
  Live rollback outside this procedure remains a risk.

## Alternatives

- Separate account and binding keys can leave one without the other after a crash.
- Rebuilding from audit attempts can import losing proposals.

## Consequences

- The additive bucket format and audit events require updates to the architecture and Specs 1, 3, 4, 7, 9 and 11 at implementation.
  Existing deployments stay unchanged until opt-in.
  Each lookup reads the full directory and each insertion rewrites it.
  The archive grows by one delta per normal change.
  During a backup outage, only pods that already confirmed the current generation can resolve accounts.
  An outage between the preflight read and export can leave every pod unable to resolve accounts or complete human sign-in until export succeeds.
  Recovery replays the epoch in order.
- Race first sign-ins across clients and pods, inject lost replies and crash between audit and CAS.
  At the binding limit, test client changes, key rotation and recovery with maximum metadata sizes.
  Test stale restores, old pods and backup failure before and after CAS on cold and warm pods.
  Reconstruct exact bytes across releases and recover past a disputed archive key.
  Fuzz the envelope and payload decoders.
