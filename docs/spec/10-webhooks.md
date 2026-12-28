# 10. Webhooks

- Status: draft
- Updated: 2026-12-28

## Abstract

This document specifies the HTTP requests margit sends to webhook receivers after a push, and how pods deliver them at least once and in order.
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
Telling a forced update from a fast-forward needs the Git objects.
Push entries record the pusher's subject in `Entry.actor` ([Spec 4, Data formats](04-formats.md)), but the payload does not carry it, because GitHub's `pusher` and `sender` describe user accounts, which margit does not have.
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

## 5. Delivery

Delivery is at least once.
A pod records that a webhook has an entry's events only after the receiver accepted every one of them, so a crash between the send and the record repeats the events and never drops them.
The event ID stays the same on every repeat, which is what lets a receiver drop the duplicate.

Each webhook gets each repository's events in sequence order, and within one entry in the order the entry lists its ref updates.
A pod does not send the events of an entry until the webhook has accepted every event before them.
A receiver that fails holds up only its own events.
Other webhooks, and the same webhook's events for other repositories, go on.

### 5.1. Cursors

What each webhook has received lives in the repository's cursor at `events/cursors/<repo-id>` ([Spec 4, Data formats](04-formats.md)).
It maps each webhook name to the highest sequence number whose events the webhook has accepted.
The cursor is the only delivery state in the bucket, and it is safe without the lease, because its values only rise.

A pod MUST raise a webhook's value only after the receiver answered 2xx to every event of every entry up to the new value.
An entry with no ref updates, such as the entry that creates a repository, has no events and counts as delivered.
A pod reads the entries above the cursor through the manifest it read in the same pass ([Spec 5, The write-ahead log and commit protocol](05-wal.md)), and it MUST verify each entry's signatures before it sends anything from it ([Spec 7, Signatures](07-signatures.md)).
Compaction folds older entries out of the manifest into checkpoints ([Spec 4, Data formats](04-formats.md)), so the entry after a webhook's value may not be in the manifest.
When the value is below the manifest's `seq` and `entries` is empty or starts above the value plus one, the pod follows the manifest's `checkpoint` and each `previous` until it has read the checkpoint that holds the entry after the value.
It reads no checkpoint otherwise, so a webhook that keeps up costs no extra reads.
Every committed entry stays on the chain, once.
So the manifest's entries MUST end at `seq` without a gap or a repeat, each checkpoint's entries MUST end just below the oldest entry the pod already holds, and the entries MUST reach back to the one after the value.
Anything else is damage, and the pod MUST treat it as a failed delivery and MUST NOT skip past it.
The pod also checks the lease before each checkpoint it reads, as it does before each event (Section 5.2).
An entry or checkpoint that does not verify, or cannot be read, counts as a failed delivery and is retried (Section 5.4).
It is never skipped.
An entry that registers an automatic version has no events, but in the log of a manifest below version `5` it is damage ([Spec 4, Data formats](04-formats.md), section 4.13).
A pod MUST treat a `RegisterAutomaticVersion` as an entry that does not verify when the `schema_version` of the manifest it read in the same pass is below `5`.
If the pod counted it as delivered, a push that an operator later puts back at that sequence number would never be sent.

A webhook name that the cursor does not hold gets a start value the first time a sweep reads that repository (Section 5.2).
The start is the newest committed entry whose signed time is at least one hour old, or `0` when there is none.
The pod searches the manifest's entries first and reads down the checkpoint chain only while every entry it has read is younger than an hour.
A chain that ends before entry 1 is damage, and the pod finds no start, because a start of `0` would deliver everything once the chain is repaired.
The pod MUST write the start to the cursor before it sends any event, so a webhook whose first delivery fails keeps its place.
A start MUST NOT replace a value the cursor already holds, because a start skips entries without delivering them, and another pod may have recorded an earlier value first.
A pod that cannot find a start, because an entry or checkpoint does not verify, delivers only to the webhooks that already have a value.
Nor does a pod send anything to a webhook without a value after a push (Section 5.3), because it would begin at entry 1.
Without that write, a pod that starts more than an hour later would choose a newer start and skip the events that failed.

The hour bounds two cases.
A webhook added to the configuration gets at most the last hour of pushes again.
A new repository loses events only if no pod delivers for it for an hour, and that needs every pod to be down, because another pod takes over the lease in about 30 seconds.
Pod clocks that differ by minutes change neither case.

A pod that reads a cursor whose `schema_version` is `0` or unknown MUST NOT deliver for that repository.

### 5.2. Sweep

One pod at a time sweeps every repository.
The pods choose it with the lease at `events/lease` ([Spec 4, Data formats](04-formats.md)).
Every pod tries to take the lease every 10 seconds, and the holder sweeps every 10 seconds.
Before each repository and each event, the holder renews the lease if 5 seconds have passed since its last renew.
Once its lease has passed the deadline that Spec 4 sets, it stops sending and forgets the work its sweeps found, because the next holder's sweep finds the same work.
What it recorded in cursors before then stays, and stopping is no failure, so it changes no webhook's retry delay.
A pod that shuts down stops sending the same way, and still records in the cursor what receivers accepted before it stopped.
On shutdown, the holder writes the lease free, so another pod can take it at once.

A sweep lists `names/` to find every repository ([Spec 2, The object store contract](02-object-store.md)).
A name claim's repository ID never changes ([Spec 6, Names and repository creation](06-names.md)), so a pod reads each claim once and remembers the ID.
For each repository that at least one webhook matches, the pod reads the manifest with a plain GET and the cursor, and writes start values where they are missing.
It then puts the repository in the queue of each webhook whose value is below the manifest's `seq` and whose retry delay has passed (Section 5.4).

A value above the manifest's `seq` means that an operator put an older manifest back, or that a push was committed and delivered between the two reads.
The pod reads the manifest again to tell them apart, and logs a warning if the value is still above `seq`.
It does not lower the value, so the webhook gets no events until new pushes pass it or an operator deletes the cursor.
Once the cursor is deleted, a new push with the same sequence number and ref as a push that the restore undid repeats its event ID, so a receiver that drops IDs it has seen can drop the new event.

The sweep does not wait for any delivery.

The holder reads several repositories at once, as many as `serve -sweep-workers` allows (16 by default).
One repository at a time would take 106 seconds at 1,000 repositories and 20 ms per store request, ten times the interval ([ADR 0039](../adr/0039-concurrent-sweeps.md)).

A receiver may take up to 10 seconds to accept each event, and a push that updates many refs creates many events.
If webhooks shared one queue, the slowest receiver would set the pace for all of them.
So each webhook has its own queue, first in, first out, and a pod delivers from it for up to `-sweep-workers` repositories at once.
A receiver can therefore get several requests at once from one pod, each for a different repository.

A repository at the head of a queue gets one turn.
The pod reads its manifest and cursor again and sends the events above the webhook's value.
Once 5 seconds have passed since the first request of the turn, the pod starts no other request, raises the webhook's value for the entries the receiver accepted in full, and puts the repository at the back of the queue if events remain.
A long backlog in one repository then delays the webhook's other repositories by a turn at a time.

A turn can end between two events of one entry.
The pod remembers in memory how many of that entry's events the receiver accepted, and continues after them on the next turn or retry.
The cursor does not record this, so a pod that starts or takes over the lease sends the entry's events again from the first.

Within a pod, a repository is in a webhook's queue or in a turn at most once, so order per webhook and repository holds.
The webhooks of one repository share its cursor, and they tend to finish a push at the same moment.
A pod therefore writes each cursor for one webhook at a time, so that its own writes do not fail each other.

A store read that never answers would hold its place forever, because other deliveries keep the lease renewed.
A pod gives up on each store read of a sweep or a turn after 20 seconds.

Two pods can still send the same event.
A holder that pauses in the middle of a send can finish it after another pod has taken over, and the new holder sends the event again, because the old one had not recorded it.
Both raise the cursor, so neither loses the other's progress, and the receiver drops the repeat by event ID.

### 5.3. After a push

A sweep comes every 10 seconds, which is slow for a CI pipeline waiting on a push.
So the pod that commits a push also tries to deliver it at once ([Spec 8, Git over HTTP](08-git-http.md)).
It does so whether or not it holds the lease.
A merge through the Storage API ([Spec 13, Storage API](13-storage-api.md), section 4.7) is a push too, but the pod that commits it leaves it to the sweep.

After the manifest compare-and-swap succeeds, the pod puts the repository in the queue of each matching webhook.
If the repository is in a turn for that webhook already, the pod queues it again when the turn ends.
The turn works as Section 5.2 describes when the pod holds the lease.
Without the lease, the pod sends only when the webhook's cursor value is exactly one below the manifest's `seq`, so that the newest entry is the only one the webhook lacks, and it takes one turn only.
The holder's next sweep finds what is left.
Each webhook is judged alone, so one that has fallen behind does not slow the others.

This step MUST NOT delay or fail the push.
A pod that delivers after a push and the lease holder can send the same event, and the receiver drops the repeat by event ID.

### 5.4. Retries

A pod retries a failed delivery after a delay that starts at 1 second and doubles after each failure, up to 5 minutes.
It never gives up.
A sweep or a push that comes before the delay has passed sends nothing to that webhook for that repository.
A store read that fails or times out during a turn counts as a failed delivery.
A fault in the pod's own code while it builds or sends a webhook's events counts as a failed delivery for that webhook only, because delivery runs in the process that serves Git and must not take it down.
An accepted entry resets the delay.
The delay is kept in the pod's memory, so a new holder retries at once.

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
- [ADR 0057, Delivery queues per webhook](../adr/0057-webhook-queues.md).
