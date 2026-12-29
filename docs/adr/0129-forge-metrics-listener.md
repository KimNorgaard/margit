# 0129. Forge metrics listener

- Status: proposed
- Date: 2026-12-29
- Feature: Approval, merge and PostgreSQL metrics, [#1329](https://github.com/KimNorgaard/margit/issues/1329)
- Supersedes, only for imports of `internal/metrics` by `cmd/margit-forge`, the rules in [0001](0001-project-layout.md#packages) that the store and the forge never share internal packages and that forge packages never import store packages, and the rule in [0074](0074-web-ui-architecture.md#process-and-credentials) that the forge never imports storage internals

## Context

`margit-forge` has one HTTP listener, which serves browsers and API clients through the ingress, and it exports no metrics.
Operators need its merge results and database pool state to tell a refused merge from a slow database.
[ADR 0032](0032-health-endpoints-and-metrics.md) covers only `margit-store`, whose admin listener is on by default.
ADR 0001 and ADR 0074 each forbid the forge to import the store's internal packages, and `.golangci.yaml` enforces this, so the forge can't use `internal/metrics`.
[Browsing must work without PostgreSQL](../principles.md#keep-core-operations-independent-of-postgresql), so metrics can't depend on it either.

## Decision

### Listener

- A new flag `-admin-listen` of `margit-forge serve` names the address of a second HTTP listener.
  It is empty by default, and the forge then opens no second port.
- The listener serves only `GET` and `HEAD` on `/metrics`.
  Other methods there get 405, and every other path gets 404.
  It has no probes, profiling, pages or API routes.
- It uses plain HTTP without authentication, as in ADR 0032.
  The operator keeps it off the ingress and restricts it to the scraper with a NetworkPolicy.
- The public listener never serves metrics, whether the flag is set or not.
  `/metrics` there stays the page of an organization with that name.
- The two listeners have separate handlers and `http.Server` values.
  If the admin address can't be opened, `serve` exits with an error before it opens the public listener.
  If the admin listener fails later, the forge logs the error and keeps serving users.
- On shutdown it closes after the public listener and merge recovery have stopped, so a scrape can still read their last results.

### Metrics

- The listener works without a database configured and while the database is down.
  A scrape reads only process memory, including `sql.DB.Stats`, and never opens a connection, sends a query or calls storage.
- Without a database configured, the pool and query metrics are absent.
- The [label rules of Spec 12](../spec/12-operations.md#51-labels) apply.
  Every label value comes from a fixed set in code.
  No label holds a pull request, an account, SQL text, a database host or user, or error text.
- The implementation of #1329 chooses names, labels and buckets within these rules and adds them to Spec 12.

### Imports

- `internal/metrics` becomes a package that the store and the forge share.
  It imports only the standard library and has no storage dependencies.
- It gains a counter that is read at scrape time, for the cumulative values in `sql.DB.Stats`.
- Only `cmd/margit-forge` gets an exception to ADR 0001 and ADR 0074, and only for `internal/metrics`.
  The depguard rule `forge` adds exactly `internal/metrics$` to its list and allows no other new import.
- `internal/transport/webui` gets no exception and still can't import `internal/metrics`.
- A new strict depguard rule limits the non-test files of `internal/metrics` to the standard library, so the package can't bring in storage code.
- This ADR changes no other rule of ADR 0001 or ADR 0074.

## Alternatives

- **`/metrics` on the public listener.**
  The ingress would expose it, so it would need a credential or an address list, and the path belongs to an organization.
- **On by default, as in `margit-store`.**
  An upgrade would open an unauthenticated port that existing network policies may not cover.
- **A copy of `internal/metrics` for the forge, or a move to `pkg`.**
  A copy needs every fix twice, and `pkg` would make it a public contract.
- **`prometheus/client_golang`.**
  ADR 0032 rejected its dependencies, and the forge needs nothing more from it.

## Consequences

- The flag is additive and nothing breaks.
  No storage format, storage invariant or Forge API route changes.
  The path and the metrics become an operator contract.
- Anyone who can reach the port can read merge counts and database load.
- Turning the listener on without a NetworkPolicy exposes it to the pod network.
- The implementation updates the principles, the architecture, Spec 12 with its traceability rows, the threat model and the deployment guide.
- These tests cover the operator boundary.
    - Without the flag, `serve` opens only the public port.
      With it, `/metrics` answers on the admin port.
    - `/metrics` on the public port returns no metrics with the flag set or unset.
    - The admin port answers 404 for `/`, `/livez`, a repository page, a Forge API route and `/debug/pprof/`, and 405 for a `POST` to `/metrics`.
    - An admin address in use stops startup.
      A failure of the admin listener after startup leaves the public one serving.
    - A scrape succeeds without a database, with an unreachable one and with an exhausted pool, and opens no connection.
    - After merges, refusals and database errors, the output holds no repository, pull request, account, host, SQL or error text.
    - `just lint` rejects an import of a storage package in `cmd/margit-forge`, an import of `internal/metrics` in `internal/transport/webui` and a non-standard import in `internal/metrics`.
