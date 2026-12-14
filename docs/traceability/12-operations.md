# Operations traceability

This file maps every MUST and MUST NOT in [Spec 12, Operations](../spec/12-operations.md) to its code and tests.

| ID | § | Requirement | Code | Test | Status |
|---|---|---|---|---|---|
| OPS-1 | 3 | Any other path MUST be answered with `404 Not Found`. | `cmd/margit-store/admin.go` `adminHandler` | `cmd/margit-store/admin_test.go` `TestAdminHandler` | verified |
| OPS-2 | 3 | Any other method on these paths MUST be answered with `405 Method Not Allowed`. | `cmd/margit-store/admin.go` `adminHandler` | `cmd/margit-store/admin_test.go` `TestAdminHandler` | verified |
| OPS-3 | 3 | The Git listener MUST NOT serve these paths. | `cmd/margit-store/serve.go` `serve` | `cmd/margit-store/serve_e2e_test.go` `TestServe` | covered |
| OPS-4 | 3 | The admin listener MUST open before the pod starts its startup steps, and MUST stay open until the Git listener has shut down and its running requests have finished. | `cmd/margit-store/serve.go` `serve`<br>`cmd/margit-store/serve.go` `startAdmin` | `cmd/margit-store/admin_test.go` `TestServeProbesDuringStartup`<br>`cmd/margit-store/admin_test.go` `TestStartAdminOutlivesContext`<br>`cmd/margit-store/serve_e2e_test.go` `TestServeAdminOutlivesGit` | covered |
| OPS-5 | 4 | A client MUST rely on the status code only. |  |  | external |
| OPS-6 | 4 | A probe MUST NOT read from or write to the object store. | `cmd/margit-store/admin.go` `adminHandler` | `cmd/margit-store/admin_test.go` `TestServeProbesDuringStartup` | covered |
| OPS-7 | 5.1 | A label value MUST come from a fixed set named in this document or from the operator's configuration. | `cmd/margit-store/admin.go` `storeTimer.Do`<br>`internal/transport/smarthttp/smarthttp.go` `(*handler).commit`<br>`internal/eventbridge/bridge.go` `(*Bridge).sweep` | `cmd/margit-store/admin_test.go` `TestStoreTimer`<br>`internal/transport/smarthttp/push_test.go` `TestPushResults` | covered |
| OPS-8 | 5.1 | A label MUST NOT carry a repository or organization name or ID, a principal, a token, a key, a secret or a URL. | `cmd/margit-store/admin.go` `storeTimer.Do`<br>`cmd/margit-store/serve.go` `serve`<br>`cmd/margit-store/serve.go` `startBridge` | `cmd/margit-store/admin_test.go` `TestStoreTimer`<br>`cmd/margit-store/serve_e2e_test.go` `TestServe` (e2e) | verified |
| OPS-9 | 5.6 | A pod that does not hold the lease MUST NOT report the metric, and a pod that loses or releases the lease MUST drop the series it reported. | `internal/eventbridge/bridge.go` `(*Bridge).Run`<br>`internal/eventbridge/bridge.go` `(*Bridge).sweep` | `internal/eventbridge/metrics_test.go` `TestBacklogDroppedWithoutLease`<br>`internal/eventbridge/metrics_test.go` `TestBacklogDroppedWhenLeaseLost`<br>`internal/eventbridge/metrics_test.go` `TestBacklogDroppedOnShutdown` | verified |
