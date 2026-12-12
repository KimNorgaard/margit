# 10. Webhooks

- Status: draft
- Updated: 2026-12-12

## Abstract

This document specifies the HTTP requests margit sends to webhook receivers after a push.
Each request carries one push event for one ref, in the shape of GitHub's push event, signed with HMAC-SHA256 under a secret the receiver shares.
Tekton Triggers and Flux receivers accept these requests without changes.
Every event has an ID that stays the same across retries, so a receiver can drop duplicates.

## 1. Introduction

CI and GitOps tools learn about pushes from webhooks.
The two we care about most, Tekton Triggers and the Flux notification controller, already understand GitHub's webhooks.
We send GitHub's push event and GitHub's signature header, so neither tool needs a margit plugin.

We follow GitHub's format only as far as those receivers read it.
Tekton's GitHub interceptor checks the signature and the event type and does not read the body unless an option asks it to.
Flux's `github` and `generic-hmac` receivers check the signature and never read the body.
Tekton TriggerBindings do read the body, so the fields they commonly name are present and keep GitHub's meaning.

A webhook is a receiver URL, a set of repositories, and a secret.
How webhooks are configured is outside this series.

## 2. Events

A push entry in the write-ahead log ([Spec 5, The write-ahead log and commit protocol](05-wal.md)) can update several refs at once.
GitHub's push event describes one ref, so a push entry with N ref updates produces N events, in the order the entry lists them.
Other entry types produce no event.

### 2.1. Event ID

The event ID is derived from the event, not chosen at delivery time.
A pod that retries an event, or a second pod that delivers it again, sends the same ID, and a receiver that has seen the ID MAY drop the request.

The ID is a version 8 UUID ([RFC 9562](https://www.rfc-editor.org/rfc/rfc9562)) built as follows:

1. Compute SHA-256 over these four parts, each followed by one zero byte:
    1. the ASCII string `margit-event`,
    1. the repository ID,
    1. the entry's sequence number in decimal ASCII, without leading zeros,
    1. the full ref name, such as `refs/heads/main`.
1. Take the first 16 bytes of the digest.
1. Set the top four bits of byte 6 to `1000` (the version) and the top two bits of byte 8 to `10` (the variant).
1. Write the 16 bytes as lowercase hex in the usual `8-4-4-4-12` form.

The zero byte after each part keeps the parts apart, so repository `X1` at sequence `2` and repository `X` at sequence `12` get different IDs.
Changing this construction would make receivers treat every old event as new, so an implementation MUST NOT change it.

### 2.2. Payload

The body is a JSON object with these members.

| Member | Type | Value |
| --- | --- | --- |
| `ref` | string | The full ref name. |
| `before` | string | The ref's old OID, or 40 zeros when the push created the ref. |
| `after` | string | The ref's new OID, or 40 zeros when the push deleted the ref. |
| `created` | boolean | True when the push created the ref. |
| `deleted` | boolean | True when the push deleted the ref. |
| `repository.id` | string | The repository ID. |
| `repository.name` | string | The repository name. |
| `repository.full_name` | string | `<org>/<repo>`. |
| `repository.clone_url` | string | margit's public URL, then `/<org>/<repo>.git`. |
| `repository.default_branch` | string | The default branch without `refs/heads/`. |
| `repository.private` | boolean | False only for a public repository. |
| `head_commit` | object or null | `{"id": <after>}`, or null when the push deleted the ref. |
| `commits` | array | Always empty. |

Git allows ref names that are not valid UTF-8, and JSON strings must be.
A pod MUST write each byte of `ref` and `repository.default_branch` that is not part of valid UTF-8 as U+FFFD.
The event ID is computed from the raw ref name, so two such refs still get different IDs.

GitHub's `forced`, `pusher`, `sender` and `compare` members are absent.
Telling a forced update from a fast-forward needs the Git objects, and push entries do not record the pusher.
A receiver that needs commit details SHOULD fetch them from the repository.

## 3. Request

A pod delivers an event with one `POST` to the webhook's URL.

| Header | Value |
| --- | --- |
| `Content-Type` | `application/json` |
| `User-Agent` | `margit-store/<version>` |
| `X-GitHub-Event` | `push` |
| `X-GitHub-Delivery` | The event ID. |
| `X-Hub-Signature-256` | `sha256=` and the lowercase hex HMAC-SHA256 of the body, keyed with the webhook's secret. |
| `X-Signature` | The same value as `X-Hub-Signature-256`. |

`X-Hub-Signature-256` is what Tekton's GitHub interceptor and Flux's `github` receiver check.
Flux's `generic-hmac` receiver reads `X-Signature` in the same format, so margit sends the value under both names.
A receiver SHOULD compute the HMAC over the body bytes as received and compare in constant time.

The signature proves that the sender knows the secret.
It does not prove when the event was sent, so a captured request can be replayed.
The event ID lets a receiver that keeps recent IDs drop a replay.

## 4. Outcome

A delivery succeeds when the receiver answers with a 2xx status.
Every other status, a transport error and a timeout count as failure.

- A pod MUST NOT follow a redirect.
  A 3xx answer is a failure, so a receiver cannot point margit at another address.
- A pod MUST give up on one request after 10 seconds, which is GitHub's own limit.
- A pod reads at most 64 KiB of the response body and ignores its content.
- A pod MUST NOT log the secret or the body.

## 5. Not specified yet

- When events are delivered, how pods share the work, and the cursors that record what each webhook has received are not specified yet.
  They will define at-least-once delivery, retries with backoff, and per-webhook ordering.

## References

- S. Bradner, "Key words for use in RFCs to Indicate Requirement Levels", BCP 14, RFC 2119, March 1997.
- B. Leiba, "Ambiguity of Uppercase vs Lowercase in RFC 2119 Key Words", BCP 14, RFC 8174, May 2017.
- K. Davis, B. Peabody, P. Leach, "Universally Unique IDentifiers (UUIDs)", [RFC 9562](https://www.rfc-editor.org/rfc/rfc9562), May 2024.
- GitHub, [Webhook events and payloads](https://docs.github.com/en/webhooks/webhook-events-and-payloads), push event.
- GitHub, [Validating webhook deliveries](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries).
- Tekton Triggers, [GitHub interceptor](https://github.com/tektoncd/triggers/blob/main/pkg/interceptors/github/github.go).
- Flux, [Receiver handlers](https://github.com/fluxcd/notification-controller/blob/main/internal/server/receiver_handlers.go).
- [Spec 1, Overview and terminology](01-overview.md).
- [Spec 5, The write-ahead log and commit protocol](05-wal.md).
- [ADR 0024, Webhooks from the WAL](../adr/0024-webhooks.md).
