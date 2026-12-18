# Storage audit plan

This plan covers the initial audit of the [core storage milestone](features.md).

The storage layer is the foundation for everything margit builds on top of it.
Design work can proceed during the audit.
Implementation that builds on core storage waits for the [exit criteria](#entry-and-exit).
Ongoing assurance work continues alongside implementation after that point.
The audit covers consistency, durability, availability, security, dependencies and documentation.

The audit borrows the methods that high-assurance reviews use.
It doesn't aim for a certification.
FIPS 140-3 validates cryptographic modules, Common Criteria evaluates products against a protection profile, and NIST SP 800-53 is the control catalog an agency uses to authorize a system it operates.
None of these fits an open-source project on its own.
The goal is evidence that the storage layer is correct and secure, plus the artifacts a deployer needs to authorize their own deployment.

## Scope

In scope:

- Everything behind the Storage API and the Git transport: the object store backends, the WAL and manifest, the local cache, signing, names and organizations, the Git subprocess boundary, compaction, retention and GC.
- Authentication, authorization and the audit log, because they decide who reaches the storage layer and what record it leaves.
- Webhooks, as the path that publishes WAL events and the one place margit makes outbound requests to addresses a user chooses.
- Dependencies, the container image and the release pipeline.

Out of scope:

- The forge, the web UI and ref policy.
- The operator's object store, network and Kubernetes cluster.
  The audit writes down what margit requires of them (see [Deployer artifacts](#deployer-artifacts)).

## Entry and exit

Entry:

- Every core storage feature is done.
- `serve` verifies WAL entry signatures.
  Without that, the bucket-attacker defenses can't be audited.
- Specs exist for the parts core storage added after the current [spec series](spec/): authentication, authorization, the audit log, webhooks, compaction and GC.

Exit:

- Every finding has an issue with a severity: critical, high, medium or low.
- Critical and high findings are fixed and retested before new features build on core storage.
  The maintainer may instead accept the risk of a high finding in an accepted ADR that states the risk and the reason, and the finding's issue links it.
  [ADR 0068](adr/0068-compromised-git-during-a-push.md) does this for [#640](https://github.com/KimNorgaard/margit/issues/640).
- Medium and low findings are fixed or accepted, with the reason recorded in the issue.

The [independent review](#independent-review) is not part of the exit, and other milestones don't wait for it.

## Order

1. Write the threat model and the traceability matrix.
   The other areas use them to decide what to check.
1. Run consistency, availability, security, dependency and code assurance work in any order.
1. Fix critical and high findings from step 2, except a high finding the maintainer accepts as Exit describes.

A finding that requires changing a storage invariant or an accepted ADR goes through a new ADR.
New tools the audit adds, such as a formal model or a fault-testing harness, get a row in `features.md` first, as `AGENTS.md` requires.

## Consistency and durability

The question is whether an acknowledged write can ever be lost, and whether two writers can ever both win.

Exists today:

- A linearizability test with Porcupine in `internal/wal`.
- The fault-injecting proxy (`internal/faultproxy`).
- Backend contract tests (`internal/objectstore/objectstoretest`) against the fake store and real servers.

Work:

- **Formal model** in TLA+ or P of the commit protocol, compaction, retention, GC and cache reconcile, running concurrently.
  The commit part covers the create-only upload order (pack, idx, entry), the manifest CAS, the read-back after a failed CAS, the resends, and the conflict and unknown-outcome results.
  Properties to check:
    - No acknowledged write is lost.
    - No two writers commit the same sequence number.
    - GC never deletes an object that a live manifest, an in-flight writer or the retention window still needs, including when pod clocks disagree.

  A second configuration adds a bucket-writer action that writes any manifest ([ADR 0052](adr/0052-signed-state-hash.md)).
  The properties above don't hold in it, because the bucket writer can roll the manifest back.
  Properties to check there:
    - A pod never accepts a `seq` below one it had accepted or committed before the read started.
    - Every state a pod accepts, when the entry at its `seq` has a hash, is the state a signed entry produced.
- **Model-to-code conformance.**
  Record histories from the Go code under fault testing and check them against the model's transitions, so the model checks the code and not only the design.
  State the bounds the model checker uses.
- **Fault testing against real backends.**
  Use the proxy for partitions, latency, lost responses after the store applied a request, throttling (503 SlowDown) and killed processes.
  Check each history with Porcupine, with bounded concurrency per history so the check finishes.
  Run against AWS S3, MinIO, Ceph RGW and GCS, because their conditional-write behavior differs.
  Cover the edge cases each backend handles differently: `If-None-Match: *` against `If-Match`, ETag formats, and object lock.
- **Crash consistency.**
  Add failpoints between every step of a push, a compaction and a GC run, and between each step and the cache update.
  Kill the process at each failpoint and show that readers never see a partial state and that a restart recovers.
- **Cache consistency.**
  Show that a pod's cache never serves a torn or stale state as current, across concurrent pushes, compaction, eviction and restarts, and that a crash leaves no partial file the cache later trusts.
- **Orphaned objects.**
  Show that repeated aborted pushes can't fill the bucket without bound before GC removes their uploads.
- **Corruption.**
  Flip bytes in a pack, idx, entry and manifest, both in the bucket and in a pod's cache.
  Every case must be detected and refused, never served.
  Decide whether margit needs a periodic scrub.
- **Recovery drills.**
  Lose a pod's cache, lose a pod during a push, restore a repository to an earlier state.
  Object versioning restores single objects, so restoring the bucket object by object can produce a torn state.
  The drill shows that margit refuses a torn state, and writes down the restore procedure that works.
  Restoring a manifest from a backup lowers its `seq`, so a running pod that has seen a higher `seq` refuses it until the pod restarts ([ADR 0052](adr/0052-signed-state-hash.md)).

Outputs: the model and its checked properties, the failpoints and fault-testing harness with results, and a recovery runbook.

## Availability

The object store provides most of the availability.
margit can still cause an outage on its own, through unbounded retries, leaks, lock contention or a full cache disk.
The question is whether margit degrades safely and recovers.

Work:

- Check every timeout and retry against the store (the commit timeout, per-request timeouts, resends) for unbounded waits and retry storms.
- Set scale targets first: repositories, refs, pack sizes, concurrent pushes and fetches, and soak duration.
  Then load and soak test against them, with pass criteria for latency, memory, goroutines, file descriptors and recovery time.
- Measure a cold start: a pod with an empty cache serving its first requests, and many pods restarting at once.
- Check that health endpoints report a pod unready when it can't serve, and ready again when it can.
- Check that cache disk exhaustion fails requests without corrupting the cache.

Outputs: the scale targets, the measured limits and the failure behavior documented for operators.

## Security

### Threat model

Write the threat model before the rest of the security work.
It names the assets (repository data, WAL history, signing keys, tokens, audit records, object store credentials), the actors and the trust boundaries.
The boundaries are client, pod, `git` subprocess, object store, signing keys, identity provider, webhook receivers and operator.

It answers explicitly:

- Whether someone with write access to the bucket counts as an attacker.
  Signed WAL entries exist because the design says yes.
- Whether someone with read access to the bucket counts as an attacker, which decides whether margit needs encryption beyond what the store provides.
- Which risks margit accepts, such as objects no ref reaches staying readable by object ID ([SECURITY.md](../SECURITY.md#data-exposure)).

Output: `docs/threat-model.md`, with each threat mapped to a control and a test, or marked accepted with a reason.

### Integrity against a bucket attacker

A specialist reviews:

- The hybrid ML-DSA-87 and ECDSA P-384 signature, its domain separation prefix and the rule that both signatures must verify.
- Verifying signatures over the stored bytes before parsing them, because protobuf encoding isn't canonical.
- Whether signed entries bind the pack, idx and manifest by digest, so that changing any of them is detected.
- Rollback, freeze and split view: whether a bucket attacker can serve an older valid state, stop updates, or show different pods different valid states, and how margit detects it.
- Whether the WAL is tamper-evident across entries, against deleting, reordering or replaying whole signed entries (unverified today).
- Git's own object hash: margit stores SHA-1 repositories today, and SHA-256 repositories are not specified yet.
- Key custody: where private keys live in memory, whether a KMS or HSM can hold them, the random source and nonce handling for ECDSA and ML-DSA, and constant-time comparison for token MACs.
- Key IDs, the key set, rotation, retired keys, revocation and recovery from a compromised key.
- Which algorithms run inside Go's FIPS 140-3 module and which don't, including the crypto `git` uses, for deployers that need FIPS mode (unverified).

### Authentication, authorization and audit

- Check that every read and write path calls the authorizer, including the Storage API, the Git transport and webhook delivery.
- Check that authorization fails closed on errors, timeouts and unknown subjects.
- Check OIDC and token validation: algorithm confusion, issuer and audience checks, clock skew, key rotation at the identity provider, expiry, revocation delay and rate limits.
- Check token handling: storage, comparison and revocation.
- Check that the audit log records every action the design says it records, and that entries can't be changed or removed without detection.
  Repository actions are WAL entries and commit with the action.
  Host actions are written under `audit/`, and the audit checks what happens when that write fails or the action crashes in between.
- Check that a flood of requests can't make audit writes fail and so stop legitimate actions.

### Untrusted input

Fuzz every parser at a trust boundary: pkt-line, Git protocol v2 commands and capabilities, manifest and WAL entries, names, refnames, tokens, webhook configuration and object store responses.
Scheduled fuzzing exists (`fuzz.yml`).
The audit sets coverage and run-time targets for each fuzz target and checks them.

- **Run time.** Every target runs 5 minutes a day.
- **Coverage.** The inputs a target has found cover at least 90% of the statements of its parser that an input can reach.
  All targets met this on 2026-12-15, after 20 to 45 seconds each.
  Statements that no input can reach are request validation, connection errors and retries in the two `FuzzReplies` targets, and the missing `refs/` prefix in the two refname targets, which always add it.
  To measure it, copy the target's directory under `$(go env GOCACHE)/fuzz` to the package's `testdata/fuzz/`, and run the target with `go test -run` and `-coverprofile`.

### Git subprocess boundary

`git upload-pack` and `git receive-pack` parse attacker-controlled packs in the same pod that holds signing keys, token secrets, object store credentials and other tenants' cache.
A bug in `git` must not reach those.

- **Configuration.**
  Check that a client can't influence the environment or configuration passed to `git`: `GIT_*` variables, system and global config (`GIT_CONFIG_NOSYSTEM`, `GIT_CONFIG_GLOBAL`), `protocol.allow`, hooks, `core.*`, include files and attributes.
  Check that refnames and paths can't be read as command-line options.
- **Object validation.**
  Decide whether `receive.fsckObjects` and `transfer.fsckObjects` are on, and test malformed objects.
- **Containment.**
  Check what the subprocess can reach: inherited environment variables and file descriptors, `/proc`, other repositories' cache directories, key material on disk.
  Check the limits on CPU, memory, processes and file descriptors per subprocess.
  Check the pod's runtime settings: non-root user, read-only root filesystem, dropped capabilities, seccomp profile.
- **Paths.**
  Check names and refnames for path traversal into the cache.

### Tenant isolation

- Show that one repository can never read another repository's objects through the cache, the alternate object directory used during push, or object IDs shared between repositories.
- Show that organization and repository names can't collide or be reused to reach another tenant's data.

### Transport and data at rest

- TLS on every connection: clients to margit, margit to the object store, the identity provider and webhook receivers.
  Check versions, cipher suites and certificate validation.
- Whether requests to the object store sign the payload or send it unsigned.
- Permissions on the local cache and temporary directories, and whether the cache needs encryption.
- Deletion: whether deleting a repository or a GC run removes cached copies and temporary files on every pod, and how bucket versioning keeps data after margit deletes it.

### Webhooks

- Server-side request forgery: requests to cluster-internal and cloud metadata addresses, DNS rebinding and redirects.
- Payload signatures, secret storage and secret rotation.
- Whether a receiver can learn about a repository after the webhook owner loses access to it.

### Logs and metrics

Check that logs, metrics, traces and error messages never contain tokens, keys, webhook secrets, object store credentials or authorization headers, and decide whether private repository names may appear.

### Denial of service

Test:

- Push side: oversized packs, pack bombs, deep or wide trees, huge ref counts, slow clients that hold a push open, many concurrent pushes.
- Fetch side: expensive object walks and pack generation, many concurrent clones.
- Authentication and authorization floods.
- Cache thrashing between tenants on one pod.
- Webhook backlogs.

Each needs a limit, and each limit needs a test.

## Dependencies and supply chain

The question is whether every dependency is needed, maintained and trustworthy, and whether a user can verify that a release is what the source says.

Exists today:

- `principles.md` allows a dependency only when it replaces substantial code.
- Dependabot opens weekly updates for Go modules, GitHub Actions, the Dockerfile and `compose.yaml`.
- CI runs `govulncheck` and `gosec`, and a scheduled OpenSSF Scorecard run.
- Actions and the base image are pinned by digest.
- Releases are signed and ship an SBOM and build provenance ([#9](https://github.com/KimNorgaard/margit/issues/9)).

Work:

- **Inventory.**
  List every dependency with its purpose: Go modules (direct, indirect and tools), `git` and the other Alpine packages in the image, the base image, GitHub Actions and the test-only services in `compose.yaml`.
- **Vet each direct dependency** against written criteria:
    - Need: what it replaces, and whether the standard library or a few hundred lines could replace it.
    - Footprint: how many modules it pulls in, and whether it uses `unsafe`, cgo, `init` side effects or network access at startup.
    - Maintenance: release cadence, number of active maintainers, response to past vulnerabilities.
    - Security posture: its own Scorecard result, signed releases, vulnerability history.
    - License compatibility.
- **Review the largest dependency.**
  The AWS SDK pulls in SSO, SSO OIDC, STS and sign-in modules.
  Decide which ones margit needs.
  STS stays if Kubernetes workload identity (EKS IRSA or Pod Identity) is supported, because the alternative is static keys.
- **The image.**
  `govulncheck` covers Go code only, so add a check that reports when Alpine has newer versions of the image's `git`, the libraries it links or the root certificates ([#449](https://github.com/KimNorgaard/margit/issues/449)).
  The image installs whatever `git` the Alpine release ships, which makes image builds unreproducible.
  Decide how margit pins `git`, tests against that version and follows git security advisories.
- **Updates.**
  Write the rule for reviewing a dependency update: read the upstream changes, not only the CI result.
  Set how fast updates for critical and high vulnerabilities must ship.
- **CI and the repository.**
  Check branch protection, the permissions and secrets each workflow gets, OIDC instead of long-lived secrets, and open Scorecard findings.
- **Our own releases.**
  Set a SLSA Build level as the target, assess the pipeline against it, check that the binaries and the image build reproducibly, check that the SBOM lists `git` and the Alpine packages, and document how a user verifies a release.

Outputs: `docs/dependencies.md` with the vetting criteria, the update rules and the inventory with a vetting record per direct dependency.
These become a standing policy, applied to every new dependency after the audit.

## Documentation and traceability

The question is whether the specs still describe the code, and whether every claim in them is tested.

Work:

- Extract every MUST and MUST NOT in [docs/spec](spec/) and every invariant in [architecture.md](architecture.md#storage-invariants).
- Map each one to the code that implements it and to a test that fails when it breaks.
- Fix the gaps: a requirement without a test gets one, and a spec that disagrees with the code gets corrected in whichever is wrong.
- Rewrite `architecture.md` as a design overview with one diagram that links to the specs.

Output: the traceability matrix, kept in the repository and checked when a spec or invariant changes.

## Deployer artifacts

A deployer authorizing margit needs these, and the audit produces them:

- What margit requires of the object store, network, identity provider and cluster, and what each party is responsible for.
- A data flow and a list of ports, protocols and outbound connections.
- An inventory of the cryptography: algorithms, keys, where they live and which module implements them.
- A mapping from margit's controls to NIST SP 800-53 control families, for deployers that use it.

## Code assurance

- Line-by-line review, against a [written checklist](review-checklist.md), of the object store backends, commit, reconcile, cache, signing, authentication, authorization, the Git subprocess boundary, webhooks, compaction and GC.
- Static analysis with CodeQL in addition to the existing linters.
- Mutation testing on the same packages, including `internal/createonly` and the commit packages under `internal/usecases`, with a target efficacy of 90% per package ([ADR 0047](adr/0047-scheduled-mutation-testing.md)), to show that the tests catch faults and don't only run the code.
- Coverage targets for those packages in the merged unit and e2e report ([#71](https://github.com/KimNorgaard/margit/issues/71)).
  Each package reaches 95%, and a test runs every statement that decides whether to commit, retry, delete or serve.
  A person checks each statement that stays uncovered.
  The target isn't a CI gate.

## Independent review

Internal and agent-run reviews aren't independent, and independence is what a high-assurance audit relies on.
A third party reviews the threat model, the cryptography, the commit protocol with its formal model, and the implementation of the Git subprocess boundary, authorization and the object store backends.
Trail of Bits, NCC Group and Cure53 do this kind of review.
OSTIF arranges and funds audits for open-source projects.
margit has no budget for a paid review.
It applies to OSTIF for a review of a later, more complete release, with the storage layer kept in the review's scope.
Until then, the internal and agent-run reviews stand in, and margit doesn't call them independent.

Each of the review's findings gets an issue with a severity, and the reviewer retests the fixes where possible.

The reviewers get the threat model, the model-checking and fault-testing results and the traceability matrix before they start.
The published report and margit's response to each finding go into the repository.
