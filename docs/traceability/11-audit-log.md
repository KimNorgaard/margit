# Audit log traceability

This file maps every MUST and MUST NOT in [Spec 11, Audit log](../spec/11-audit-log.md) to its code and tests.

| ID | § | Requirement | Code | Test | Status |
|---|---|---|---|---|---|
| AUDIT-1 | 2 | A pod MUST generate the request ID itself and MUST NOT take it from the client, because a client could otherwise make two requests look like one. | `internal/requestid/requestid.go` `Middleware` | `internal/requestid/requestid_test.go` `TestMiddlewareIgnoresClientID` | verified |
| AUDIT-2 | 2 | A record MUST NOT hold an access token, a secret, or any other credential. | `internal/authn/token/audited.go` `IssueAudited`<br>`internal/authn/token/audited.go` `RevokeAudited`<br>`cmd/margit-store/oidc.go` `issueAudited` | `internal/authn/token/audited_test.go` `TestIssueAudited` | covered ([#364](https://github.com/KimNorgaard/margit/issues/364)) |
| AUDIT-3 | 3.3 | A reader that decodes an event whose body carries a field number it does not recognize gets no body, and MUST skip the body rather than fail. | `internal/audit/audit.go` `Read`<br>`internal/transport/storageapi/audit.go` `toAuditEvent` | `internal/audit/audit_test.go` `TestReadUnknownBody` | covered |
| AUDIT-4 | 4 | Both signatures MUST verify against trusted key IDs, exactly as for a WAL entry. | `internal/audit/audit.go` `Read`<br>`internal/signing/verifier.go` `(*Verifier).Verify` | `internal/audit/audit_test.go` `TestReadTampered`<br>`internal/signing/verifier_test.go` `TestVerifyRejects` | verified |
| AUDIT-5 | 5 | If the result is over 64 KiB, the writer MUST fail, because readers refuse it (section 7). | `internal/audit/audit.go` `(*Writer).Write` | `internal/audit/audit_test.go` `TestWriteTooLarge` | verified |
| AUDIT-6 | 5 | A writer MUST NOT report an event as written until a write or a read-back has shown it in the bucket. | `internal/audit/audit.go` `(*Writer).Write`<br>`internal/createonly/createonly.go` `Put` | `internal/createonly/createonly_test.go` `TestPutExists`<br>`internal/audit/audit_test.go` `TestWriteFails` | covered ([#364](https://github.com/KimNorgaard/margit/issues/364)) |
| AUDIT-7 | 5 | A writer MUST NOT overwrite or delete an event. | `internal/audit/audit.go` `(*Writer).Write`<br>`internal/createonly/createonly.go` `Put`<br>`internal/gc/gc.go` `(*GC).delete` | `internal/createonly/createonly_test.go` `TestPutExists`<br>`internal/gc/gc_test.go` `TestRun` | covered |
| AUDIT-8 | 7 | A reader of `audit/<ulid>` MUST check, in this order: | `internal/audit/audit.go` `Read` | `internal/audit/audit_test.go` `TestReadTooLarge`<br>`internal/audit/audit_test.go` `TestReadTampered`<br>`internal/audit/audit_test.go` `TestReadWrongKey` | verified |
| AUDIT-9 | 7 | If any check fails, the reader MUST treat the object as corrupt and MUST NOT report the event. | `internal/audit/audit.go` `Read`<br>`internal/transport/storageapi/audit.go` `(*handler).auditEvent` | `internal/transport/storageapi/audit_test.go` `TestListAudit` | covered |
