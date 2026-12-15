# 0057. Delivery queues per webhook

- Status: accepted
- Date: 2026-12-15
- Feature: none, storage audit finding [#462](https://github.com/KimNorgaard/margit/issues/462)
- Supersedes: the nudge rule in "Event bridge" in [0024](0024-webhooks.md), and delivery inside the sweep and nudges on the `Run` goroutine in "Event bridge" in [0039](0039-concurrent-sweeps.md)

## Context

The event bridge delivers inside its sweep ([ADR 0039](0039-concurrent-sweeps.md)).
A sweep worker sends a repository's whole backlog to one webhook after another, the sweep waits for every worker, and nudges wait for the sweep.
A receiver that takes up to 10 seconds to answer 2xx never triggers the backoff, so its backlog holds back every other webhook until it is sent.
One push can cause that backlog, because it creates one event per ref and margit accepts 8 MiB of ref updates, which is tens of thousands of refs.
The cursor advances only after a whole entry, so a time limit on a pass can't split such a push by itself.

## Decision

The sweep finds work, and each webhook has its own queue and senders in `internal/eventbridge` that deliver it.

### Queues

- The unit of work is a pair of one repository and one webhook.
  Each webhook has a first-in, first-out queue of pairs, and at most `Config.Workers` goroutines deliver from it.
  `-sweep-workers` sets that number, so a receiver still gets at most that many requests at once from one pod.
- A sweep worker reads the repository's manifest and cursor and writes start values for new webhooks, as before.
  It then queues a pair for each webhook whose cursor value is below the manifest's `seq` and whose backoff has passed.
  The sweep never waits for a delivery.
- Each store read in a sweep or a turn has a 20-second timeout (`lease.Validity`), and so has each wait for the listing's next result.
  The senders keep the lease renewed, so its deadline no longer ends a read that hangs.
- A pair is queued or running at most once in a pod, so each webhook still gets each repository's events in order.
  A nudge for a running pair queues it again when its turn ends.
- A pod that loses the lease empties its queues, and the new holder's sweep finds the same work.
- `Run` waits for the senders before it releases the lease.
- `leaseMu` guards every use of the lease, because senders now check it while `Run` takes or renews it.
  Each acquire has a 20-second timeout, so one that hangs can't block the senders for longer.

### Turns

- A sender gives a pair one turn.
  The turn reads the manifest and the cursor again and sends the events above the cursor value, in order.
  It holds one decoded entry in memory at a time.
- A turn sends nothing while the pair's backoff runs, also when a nudge queued it.
- A turn sends nothing to a webhook that the cursor doesn't hold.
  Only the sweep writes start values, so a nudge can't replay a repository's history to a new webhook.
- A store read that fails or times out in a turn counts as a failed delivery.
- A turn sends no new event once 5 seconds (`turnTime`, a constant) have passed since its first send.
  It then writes the cursor for the entries it finished, and the pair goes to the back of the queue if events remain.
  One request can take 10 seconds, so a turn spends at most about 15 seconds sending.
- A turn can end inside an entry.
  The bridge keeps the entry's sequence number and the count of accepted events in memory, next to the pair's backoff, and the next turn or retry continues after them.
  The cursor still advances only after the whole entry.
  A pod that restarts or takes over the lease sends the entry again from its first event, with the same event IDs.
- A failed delivery ends the turn and starts the pair's backoff, as before.
  The first sweep or nudge after the backoff queues the pair again.

### Nudges and the lease

- `Bridge.Nudge` queues a pair for each matching webhook and returns.
  The nudge channel and its limit of 64 go away, because a pair is queued at most once.
- A turn on the lease holder delivers everything above the cursor value, under the lease's context, and checks the lease before each event as before.
- A turn on any other pod delivers only when the webhook's cursor value is one below the manifest's `seq`.
  It gets one turn, and the holder's sweep delivers the rest.
- The rule applies to each webhook separately.
  Today one webhook that lags stops the nudge for every webhook of the repository.

### Bounds

The bounds cover the time spent sending.
Store reads and the cursor write add to a turn, each within its own timeout.

| Affected delivery | Longest wait caused by a slow receiver |
|---|---|
| Another webhook, any repository | None |
| The same webhook, another repository | One turn of a running pair, plus one turn for each pair ahead of it in the queue divided by `-sweep-workers` |
| The same webhook and repository | The backlog ahead of it, because order requires it |

## Alternatives

- **A time limit per pass, with delivery still in the sweep.**
  The sweep still waits for the slowest pass.
  A slow webhook that matches 1,000 repositories with backlogs would take 1,000 passes divided by 16 workers on every sweep.
- **A limit on sweep workers per webhook.**
  A few slow webhooks together still use every worker, and repositories skipped at the limit can starve, as ADR 0039 found for compactions.
- **Nudges handled during a sweep, and nothing else.**
  Only events whose nudge runs on time are protected.
  Retries and missed nudges still wait for the sweep.
- **A queue per webhook without turns.**
  Sixteen repositories with long backlogs would hold every sender of a webhook, and one pusher can create them.
- **Progress inside an entry stored in the cursor.**
  It changes the cursor format to save repeats after a restart, which receivers already drop by event ID.
- **A separate flag for senders per webhook.**
  Nothing yet shows that a deployment needs to tune sends and sweeps apart.

## Consequences

- No format, bucket key, payload or delivery guarantee changes.
  The change isn't breaking.
- A pod can run up to `-sweep-workers` senders for each webhook, so its peak of concurrent store requests and of decoded entries in memory grows with the number of webhooks.
  An entry of a push with the most refs margit accepts takes several MiB (unmeasured).
- Each turn reads the manifest, the cursor and the entries for itself.
  An entry that several webhooks lack is read and verified once for each, and a webhook far behind reads the checkpoint chain again every turn.
  A receiver that takes over 5 seconds per event gets one event per turn, so a large entry is read again for each of its events.
- Webhooks of one repository write its cursor at about the same time, so more writes get a 412 and retry.
  Every write stays conditional and only raises values.
- `margit_webhook_backlog_entries` counts what each webhook lacked when the sweep read the repository, so it includes entries about to be sent.
  `margit_eventbridge_sweep_duration_seconds` no longer includes deliveries.
- The implementation updates "Event delivery" in `docs/architecture.md`, `docs/deployment.md`, T6.5 in `docs/threat-model.md`, Spec 10 sections 5.2 to 5.4 and Spec 12 section 5.6, with their traceability rows.
- Tests:
    - A receiver that blocks with a backlog on more repositories than there are workers delays neither another webhook's event nor the next sweep.
      The test fails on today's code.
    - With one worker, a repository with a long backlog on a slow receiver lets another repository's event through after one turn.
    - One entry with many refs spans several turns, sends each event once and in order, and moves the cursor only at the end.
    - After a restart inside an entry, the entry is sent again from its first event.
    - A nudge is delivered to a webhook that is up to date while another webhook of the repository lags.
    - A nudge that arrives while its pair runs is delivered without waiting for a sweep.
    - A pod without the lease sends only the newest entry, and for one turn.
    - A store read that hangs while the lease is renewed ends at its timeout, and the pair is delivered later.
    - A nudge during a pair's backoff sends nothing.
    - A nudge for a webhook without a start value sends nothing, and the sweep then starts it at most one hour back.
    - A lost lease empties the queues and stops every sender, and `Run` releases the lease only after they stop.
    - Order per webhook and repository holds with several workers, under `-race`.
    - `TestPerfRepos` runs again for `docs/performance.md`.
