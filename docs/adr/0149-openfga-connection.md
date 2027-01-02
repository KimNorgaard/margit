# 0149. Connect storage to OpenFGA over HTTPS

- Status: accepted
- Date: 2027-01-02
- Feature: [ReBAC via OpenFGA #31](https://github.com/KimNorgaard/margit/issues/31) and [Organization members and teams #32](https://github.com/KimNorgaard/margit/issues/32)

## Context

[Storage](../concepts/architecture.md#components) checks human grants and writes relationships through OpenFGA.
[ADR 0146](0146-openfga-relationship-writes.md#store-and-model) pins the store and model but leaves the connection and credentials open.
A shared key can reach every store in a deployment.
Operations that need OpenFGA must [fail closed](../principles.md#fail-closed) during an outage while public reads remain available.

## Decision

### Configuration and transport

- With no OpenFGA settings, `margit-store` keeps the built-in authorizer and makes no OpenFGA calls.
  Setting any of the four new options requires all four, `-oidc-issuer` and `-account-pin-file` for [checked accounts](0088-checked-account.md).
  Use `-openfga-origin` for the HTTPS origin and `-openfga-key-file` for the key path.
  Require canonical ULIDs for `-openfga-store-id` and `-openfga-model-id`.
  Use the same names without the dash in the configuration file and redact all four values in `config show`.
  Reject incomplete or invalid settings at [startup](0014-server-startup.md#startup), including an unreadable or malformed key file.
  [Offline validation](0142-server-configuration-files.md#offline-commands) runs the same local checks and reports that it skipped model verification.
- Use an isolated OpenFGA deployment dedicated to one storage instance.
  Mount a dedicated file containing one [pre-shared key](https://openfga.dev/docs/getting-started/setup-openfga/configure-openfga#pre-shared-key-authentication) on storage pods only.
  Use 32 random bytes in unpadded URL-safe base64 with at most one trailing newline.
  Read the encoded key once at startup and send it only as `Authorization: Bearer <key>`.
  Never accept the key inline, from the environment or from a caller.
  Keep credentials and raw provider errors out of diagnostics and responses.
- In the proposed `internal/authz/openfga` package, use `net/http` directly to the configured host and optional port.
  Reject user information, paths, queries and fragments.
  Verify the hostname and certificate chain against system roots, including any CA the operator installs.
  Follow [no redirects](../prior-art.md#outbound-http) and ignore environment proxy settings.
- To rotate, enable both keys on OpenFGA and restart storage pods with a new immutable secret version containing only the new key.
  Before removing the old key, verify that every serving process started with that version and can reach the pinned model.

### Model verification and outages

At startup, read `GET /stores/{store_id}/authorization-models/{model_id}` and compare the pinned model with the shipped definition.

- An authentication refusal (401 or 403), confirmed missing store or model, wrong ID or different definition fails startup.
  If discovered after startup, block dependent operations until the operator corrects the mismatch and restarts the pod.
  Never select another store or the latest model.
- If OpenFGA is unreachable or verification is inconclusive, allow startup with the model unverified.
  Retry verification on the next dependent request before using relationships.
  Until verification succeeds, return an availability error for dependent operations, including management writes.
  Keep [public reads and local decisions](0144-organization-access.md#authority) available and [readiness](0032-health-endpoints-and-metrics.md#probes) unchanged.

Limit startup verification to one second.
Give each remote call one second or the remaining request time, whichever is shorter, from connection through response body.
Limit each response body to 1 MiB and reject larger responses without using partial results.
Give management and inspection requests ten seconds in total, including revision checks, retries and recovery reads.
Include first-use verification in the first call’s budget and honor cancellation.
Keep [list limits and error responses](0148-inspecting-organization-access.md#lookup-and-failure) and [final write checks](0147-checked-write-access.md#final-write-check).
Treat transport, authentication and provider failures as errors.
Never fall back to built-in permissions or cached decisions.
Keep ADR 0146's primary reads, revision checks and lost-reply recovery without transport retries on writes.
Fence traffic and drain old writers before changing stores, models or authorization modes.
Follow [restore procedures](0146-openfga-relationship-writes.md#revocation-and-recovery) before reopening traffic even if the model verifies.

## Alternatives

- Sharing a deployment lets a leaked key change unrelated stores.
- Requiring a live provider for readiness removes every storage pod during a shared outage.

## Consequences

- The opt-in configuration extends the operator contract without breaking existing deployments or changing stored formats or public APIs.
- Test invalid settings, redaction and zero OpenFGA traffic when disabled or offline.
  Test [conflicting environment settings](../prior-art.md#the-collector-address-and-tls), untrusted certificates, wrong hostnames and redirects with a second listener that must receive no key.
- Test rotation, wrong pins, startup and runtime outages, deadlines and recovery against real OpenFGA.
  Verify public reads and readiness survive while dependent reads and writes fail closed.
