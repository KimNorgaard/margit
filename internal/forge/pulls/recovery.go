package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"runtime/debug"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// recoverEvery is the longest wait between two rounds, and a merge's first
	// backoff. Every wait is shortened by up to half at random, so pods that start or
	// fail together drift apart.
	recoverEvery = 10 * time.Second

	// maxRecoverBackoff also bounds how long after its deadline a merge waits for its
	// cancellation, if a worker is free.
	maxRecoverBackoff = 2 * time.Minute

	// recoverTimeout bounds one attempt. It is the sum of the limits that RecoverMerge
	// sets for its steps, so a slow step never takes time from the next one.
	recoverTimeout = 2*databaseTimeout + lookupTimeout + cancelTimeout

	recoverWorkers  = 8
	recoverPageSize = 100

	// maxRecoverRetries bounds the merges whose backoff a pod remembers.
	//
	// ponytail: a merge that finds it full is tried in every round, at most
	// recoverWorkers at once. If that many are ever stuck, keep the backoff in the
	// database.
	maxRecoverRetries = 10_000
)

// MergeRecovery ends the pending merges of every repository in the background
// (docs/adr/0092-browser-merge.md#recovery). Every forge pod runs its own, and they
// share nothing but the database and storage.
type MergeRecovery struct {
	log *slog.Logger

	// Tests replace these.
	every   time.Duration
	list    func(ctx context.Context, after MergeCursor) ([]MergeOperation, MergeCursor, error)
	attempt func(ctx context.Context, op MergeOperation) error

	// mu guards retries. It is never held during a query or a request.
	mu      sync.Mutex
	retries map[mergeKey]mergeRetry
}

var errRecoverPanicked = errors.New("pulls: merge recovery panicked")

type mergeKey struct{ repositoryID, operationID string }

// mergeRetry is what a pod remembers about a pending merge. All of it can be lost,
// which costs an early retry.
type mergeRetry struct {
	next    time.Time
	delay   time.Duration
	running bool
	round   uint64 // the last round that listed the merge

	// overflow marks a merge that found retries full. It is forgotten after the
	// attempt, so it never costs another merge its backoff.
	overflow bool
}

// NewMergeRecovery returns a MergeRecovery. storage and credential are as for
// RecoverMerge.
func NewMergeRecovery(db *sql.DB, storage *client.Client, credential string, log *slog.Logger) *MergeRecovery {
	return &MergeRecovery{
		log:   log,
		every: recoverEvery,
		list: func(ctx context.Context, after MergeCursor) ([]MergeOperation, MergeCursor, error) {
			return PendingMerges(ctx, db, after, recoverPageSize)
		},
		attempt: func(ctx context.Context, op MergeOperation) error {
			return RecoverMerge(ctx, db, storage, credential, op)
		},
		retries: map[mergeKey]mergeRetry{},
	}
}

// Run goes through the pending merges in rounds until ctx ends, and tries each one
// that isn't in backoff or still being tried. It is called once.
//
// The end of ctx also cancels the running attempts. Run returns after the last of
// them, and the caller closes the database only then. A canceled attempt loses
// nothing, because the merge stays pending until its receipt is recorded, and
// another pod or the next start asks storage again.
func (r *MergeRecovery) Run(ctx context.Context) {
	var attempts sync.WaitGroup
	defer attempts.Wait()
	workers := make(chan struct{}, recoverWorkers)

	var cursor MergeCursor
	var round uint64
	wait := mrand.N(r.every) // #nosec G404 -- Jitter needs no secure randomness.
	for pause(ctx, wait) {
		ops, next, err := r.page(ctx, cursor)
		if err != nil {
			if ctx.Err() == nil {
				r.log.WarnContext(ctx, "list pending merges", "error", databaseError(err))
			}

			// The round goes on where it stopped, so a page that fails now and then
			// doesn't keep the merges after it from their turn.
			wait = jitter(r.every)
			continue
		}
		for _, op := range ops {
			if !r.claim(op, round) {
				continue
			}
			select {
			case workers <- struct{}{}:
			case <-ctx.Done():
				return
			}
			attempts.Go(func() {
				defer func() { <-workers }()
				r.try(ctx, op)
			})
		}
		cursor, wait = next, 0
		if next == (MergeCursor{}) {
			r.forget(round)
			round++
			wait = jitter(r.every)
		}
	}
}

func (r *MergeRecovery) page(ctx context.Context, after MergeCursor) ([]MergeOperation, MergeCursor, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	return r.list(ctx, after)
}

// claim reports whether op is due, and if so marks it as running.
func (r *MergeRecovery) claim(op MergeOperation, round uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := op.key()
	rt, known := r.retries[k]
	if !known {
		rt.overflow = len(r.retries) >= maxRecoverRetries
	}
	rt.round = round
	due := !rt.running && !time.Now().Before(rt.next)
	rt.running = rt.running || due
	if known || due {
		r.retries[k] = rt
	}
	return due
}

// try makes one attempt and records when the next one may start. The log names no
// merge and quotes no error (docs/adr/0101-forge-cancellation-actor.md,
// docs/adr/0108-merge-receipt-credentials.md).
func (r *MergeRecovery) try(ctx context.Context, op MergeOperation) {
	attemptCtx, cancel := context.WithTimeout(ctx, recoverTimeout)
	defer cancel()
	err := r.safeRecover(attemptCtx, op)
	delay := r.done(op, err)
	if err == nil || ctx.Err() != nil {
		return
	}

	// Until the deadline this is the normal answer for a merge that nobody has
	// confirmed yet.
	if e, ok := errors.AsType[*client.Error](err); ok && e.Code == client.CodeReceiptNotFound {
		return
	}
	r.log.WarnContext(ctx, "recover merge", "retry_in", delay, "error", recoveryError(err))
}

// recoveryError returns an error with a fixed text for err, which can hold text from
// the database or a proxy. The client keeps only the codes that it knows.
func recoveryError(err error) error {
	if e, ok := errors.AsType[*client.Error](err); ok {
		if e.Code != "" {
			return fmt.Errorf("pulls: storage answered with status %d and code %s", e.StatusCode, e.Code)
		}
		return fmt.Errorf("pulls: storage answered with status %d", e.StatusCode)
	}
	for _, fixed := range []error{errRecoverPanicked, ErrReceiptMismatch, client.ErrReceiptMismatch, client.ErrReceiptRequest} {
		if errors.Is(err, fixed) {
			return fixed
		}
	}
	if errors.Is(err, errNoReceipt) {
		return storageError("merge receipt", err)
	}
	return databaseError(err)
}

// done records the result of an attempt and returns the wait before the next one.
func (r *MergeRecovery) done(op MergeOperation, err error) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := op.key()
	rt := r.retries[k]
	if err == nil || rt.overflow {
		delete(r.retries, k)
		return 0
	}
	rt.running = false
	rt.delay = min(max(2*rt.delay, r.every), maxRecoverBackoff)
	wait := jitter(rt.delay)
	rt.next = time.Now().Add(wait)
	r.retries[k] = rt
	return wait
}

// forget drops the merges that the finished round didn't list, because another pod
// or an operator settled them.
func (r *MergeRecovery) forget(round uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, rt := range r.retries {
		if rt.round != round && !rt.running {
			delete(r.retries, k)
		}
	}
}

// safeRecover turns a panic into an error. Recovery runs in the process that serves
// the forge, so one merge that panics must not crash every pod in turn. The log has
// the stack but not the panic value, which can hold anything.
func (r *MergeRecovery) safeRecover(ctx context.Context, op MergeOperation) (err error) {
	defer func() {
		if recover() != nil {
			r.log.ErrorContext(ctx, "merge recovery panicked", "stack", string(debug.Stack()))
			err = errRecoverPanicked
		}
	}()
	return r.attempt(ctx, op)
}

func (op MergeOperation) key() mergeKey {
	return mergeKey{op.Binding.RepositoryId, op.Binding.OperationId}
}

// jitter returns between half of d and d.
func jitter(d time.Duration) time.Duration {
	half := d / 2
	return half + mrand.N(half) // #nosec G404 -- Jitter needs no secure randomness.
}

// pause waits for d and reports whether ctx is still live.
func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
	return ctx.Err() == nil
}
