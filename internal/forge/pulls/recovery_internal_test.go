package pulls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

var errStuck = errors.New("stuck")

// pendingFake holds pending merges, and pages through them as PendingMerges does.
type pendingFake struct {
	mu       sync.Mutex
	ids      []string // descending
	repo     string
	pageSize int
	tries    map[string][]time.Time
	active   int
	peak     int

	// cursors are those of every page read. The next failures reads after failAfter
	// fail.
	cursors   []string
	failAfter string
	failures  int

	// outcome is what an attempt returns. nil settles the merge.
	outcome func(ctx context.Context, id string) error
}

func newPendingFake(n int, outcome func(context.Context, string) error) *pendingFake {
	f := &pendingFake{repo: "repo", pageSize: 3, tries: map[string][]time.Time{}, outcome: outcome}
	for i := range n {
		f.ids = append(f.ids, fmt.Sprintf("%05d", n-i))
	}
	return f
}

func (f *pendingFake) list(_ context.Context, after MergeCursor) ([]MergeOperation, MergeCursor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursors = append(f.cursors, after.pullRequestID)
	if f.failures > 0 && after.pullRequestID == f.failAfter {
		f.failures--
		return nil, after, errors.New("connect to user=sentinel")
	}
	var ops []MergeOperation
	for _, id := range f.ids {
		if after != (MergeCursor{}) && id >= after.pullRequestID {
			continue
		}
		ops = append(ops, MergeOperation{Binding: storageapiv1.MergeBinding{RepositoryId: f.repo, PullRequestId: id, OperationId: id}})
		if len(ops) == f.pageSize {
			return ops, MergeCursor{f.repo, id}, nil
		}
	}
	return ops, MergeCursor{}, nil
}

func (f *pendingFake) attempt(ctx context.Context, op MergeOperation) error {
	id := op.Binding.OperationId
	f.mu.Lock()
	f.tries[id] = append(f.tries[id], time.Now())
	f.active++
	f.peak = max(f.peak, f.active)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()
	err := f.outcome(ctx, id)
	if err == nil {
		f.remove(id)
	}
	return err
}

func (f *pendingFake) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = slices.DeleteFunc(f.ids, func(other string) bool { return other == id })
}

func (f *pendingFake) tried(id string) []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tries[id])
}

func (f *pendingFake) recovery(log *slog.Logger) *MergeRecovery {
	r := NewMergeRecovery(nil, nil, "", log)
	r.list, r.attempt = f.list, f.attempt
	return r
}

// start runs r in the bubble, and the returned function stops it and waits.
func start(t *testing.T, r *MergeRecovery) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func (r *MergeRecovery) remembered() map[mergeKey]mergeRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.retries)
}

// The wait doubles from the first backoff to the longest. A round can add up to
// recoverEvery to it.
func TestRecoveryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPendingFake(1, func(context.Context, string) error { return errStuck })
		stop := start(t, f.recovery(slog.New(slog.DiscardHandler)))
		time.Sleep(time.Hour)
		stop()
		tries := f.tried("00001")
		if len(tries) < 30 {
			t.Fatalf("%d attempts in an hour, want at least 30", len(tries))
		}
		delay := recoverEvery
		for i := range tries[1:] {
			if got := tries[i+1].Sub(tries[i]); got < delay/2 || got > delay+recoverEvery {
				t.Errorf("wait %d is %v, want %v to %v", i, got, delay/2, delay+recoverEvery)
			}
			delay = min(2*delay, maxRecoverBackoff)
		}
	})
}

// Attempts that hang until their timeout leave the other workers to the merges
// after them, and a new merge gets its turn in the next round.
func TestRecoveryProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const merges = 40
		hung := map[string]bool{"00040": true, "00039": true, "00020": true}
		f := newPendingFake(merges, func(ctx context.Context, id string) error {
			if hung[id] {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		})
		began := time.Now()
		stop := start(t, f.recovery(slog.New(slog.DiscardHandler)))
		defer stop()
		time.Sleep(recoverEvery)
		synctest.Wait()
		for i := 1; i <= merges; i++ {
			if id := fmt.Sprintf("%05d", i); len(f.tried(id)) != 1 {
				t.Errorf("%s was tried %d times in the first round, want 1", id, len(f.tried(id)))
			}
		}

		f.mu.Lock()
		f.ids = append([]string{"00099"}, f.ids...)
		f.mu.Unlock()
		time.Sleep(recoverEvery)
		synctest.Wait()
		if n := len(f.tried("00099")); n != 1 {
			t.Errorf("the new merge was tried %d times, want 1", n)
		}
		if n := len(f.tried("00040")); n != 1 {
			t.Errorf("a merge was tried %d times during its attempt, want 1", n)
		}

		time.Sleep(recoverTimeout + 3*recoverEvery)
		tries := f.tried("00040")
		if len(tries) < 2 || tries[1].Sub(began) < recoverTimeout {
			t.Errorf("attempts at %v, want a second one after the timeout", tries)
		}
	})
}

func TestRecoveryBounds(t *testing.T) {
	t.Run("workers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newPendingFake(5*recoverWorkers, func(context.Context, string) error {
				time.Sleep(time.Second)
				return errStuck
			})
			stop := start(t, f.recovery(slog.New(slog.DiscardHandler)))
			time.Sleep(time.Minute)
			stop()
			if f.peak != recoverWorkers {
				t.Errorf("%d attempts at once, want %d", f.peak, recoverWorkers)
			}
		})
	})

	// Merges without a remembered backoff still get their turn.
	t.Run("memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const over = 50
			f := newPendingFake(maxRecoverRetries+over, func(context.Context, string) error { return errStuck })
			f.pageSize = recoverPageSize
			r := f.recovery(slog.New(slog.DiscardHandler))
			stop := start(t, r)
			time.Sleep(3 * recoverEvery)
			synctest.Wait()
			if n := len(r.remembered()); n > maxRecoverRetries {
				t.Errorf("%d backoffs remembered, want at most %d", n, maxRecoverRetries)
			}
			stop()
			if n := len(f.tries); n != maxRecoverRetries+over {
				t.Errorf("%d merges tried, want %d", n, maxRecoverRetries+over)
			}
		})
	})
}

// A merge that finds the memory full never costs a remembered one its backoff,
// whichever of the two attempts fails first.
func TestRecoveryOverflow(t *testing.T) {
	for name, newFirst := range map[string]bool{"remembered merge first": false, "new merge first": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newPendingFake(0, nil).recovery(slog.New(slog.DiscardHandler))
				op := func(id int) MergeOperation {
					return MergeOperation{Binding: storageapiv1.MergeBinding{OperationId: fmt.Sprint(id)}}
				}
				claim := func(id int) {
					t.Helper()
					if !r.claim(op(id), 0) {
						t.Fatalf("merge %d isn't due", id)
					}
				}
				for id := range maxRecoverRetries {
					claim(id)
					r.done(op(id), errStuck)
				}
				const known, added = 0, maxRecoverRetries
				for range 5 {
					time.Sleep(maxRecoverBackoff)
					claim(known)
					r.done(op(known), errStuck)
				}
				time.Sleep(maxRecoverBackoff)

				claim(known)
				claim(added)
				if r.claim(op(added), 0) {
					t.Error("the new merge was claimed twice at once")
				}
				order := []int{known, added}
				if newFirst {
					order = []int{added, known}
				}
				for _, id := range order {
					r.done(op(id), errStuck)
				}
				got := r.remembered()
				if rt := got[op(known).key()]; rt.delay != maxRecoverBackoff || rt.running {
					t.Errorf("got %+v for the remembered merge, want the longest backoff", rt)
				}
				if _, ok := got[op(added).key()]; ok || len(got) != maxRecoverRetries {
					t.Errorf("%d backoffs remembered, the new one %t, want %d without it", len(got), ok, maxRecoverRetries)
				}

				// A settled merge makes room.
				time.Sleep(maxRecoverBackoff)
				claim(known)
				r.done(op(known), nil)
				claim(added)
				r.done(op(added), errStuck)
				if rt := r.remembered()[op(added).key()]; rt.delay != recoverEvery {
					t.Errorf("got %+v for the new merge, want the first backoff", rt)
				}
			})
		})
	}
}

// The backoff of a merge that another pod settled is dropped, and that of one that
// is still pending stays.
func TestRecoveryForgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newPendingFake(7, func(context.Context, string) error { return errStuck })
		r := f.recovery(slog.New(slog.DiscardHandler))
		defer start(t, r)()
		time.Sleep(recoverEvery)
		synctest.Wait()
		if n := len(r.remembered()); n != 7 {
			t.Fatalf("%d backoffs remembered, want 7", n)
		}
		for _, id := range []string{"00007", "00004", "00001"} {
			f.remove(id)
		}
		time.Sleep(2 * recoverEvery)
		synctest.Wait()
		got := slices.Sorted(func(yield func(string) bool) {
			for k := range r.remembered() {
				if !yield(k.operationID) {
					return
				}
			}
		})
		if want := []string{"00002", "00003", "00005", "00006"}; !slices.Equal(got, want) {
			t.Errorf("remembered %v, want %v", got, want)
		}
	})
}

// A page that fails is read again, and the round goes on after it.
func TestRecoveryListFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		f := newPendingFake(5, func(context.Context, string) error { return nil })
		f.failAfter, f.failures = "00003", 2
		stop := start(t, f.recovery(slog.New(slog.NewTextHandler(&log, nil))))
		time.Sleep(5 * recoverEvery)
		stop()
		if len(f.ids) != 0 {
			t.Errorf("%v still pending", f.ids)
		}
		if want := []string{"", "00003", "00003", "00003", ""}; len(f.cursors) < len(want) || !slices.Equal(f.cursors[:len(want)], want) {
			t.Errorf("pages read after %q, want %q first", f.cursors, want)
		}
		if got := log.String(); !strings.Contains(got, "the database failed") || strings.Contains(got, "sentinel") {
			t.Errorf("got the log %q, want the failed page without the text of its error", got)
		}
	})
}

func TestRecoveryStops(t *testing.T) {
	t.Run("before the first round", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newPendingFake(1, func(context.Context, string) error { return nil })
			start(t, f.recovery(slog.New(slog.DiscardHandler)))()
			if len(f.tries) != 0 {
				t.Errorf("tried %v after the end", f.tries)
			}
		})
	})

	// All workers are busy, so Run also waits for a free one when ctx ends.
	t.Run("during attempts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var log bytes.Buffer
			f := newPendingFake(2*recoverWorkers, func(ctx context.Context, _ string) error {
				<-ctx.Done()
				time.Sleep(time.Second) // An attempt can take a moment to end.
				return ctx.Err()
			})
			stop := start(t, f.recovery(slog.New(slog.NewTextHandler(&log, nil))))
			time.Sleep(recoverEvery)
			synctest.Wait()
			began := time.Now()
			stop()
			if got := time.Since(began); got != time.Second {
				t.Errorf("Run returned after %v, want 1s", got)
			}
			if f.active != 0 || len(f.tries) != recoverWorkers {
				t.Errorf("%d attempts still run and %d merges were tried, want 0 and %d", f.active, len(f.tries), recoverWorkers)
			}
			if log.Len() != 0 {
				t.Errorf("the end was logged as a failure: %s", log.String())
			}
		})
	})
}

// Pods that start together, or lose storage together, don't stay in step.
func TestRecoveryPodsSpread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pods = 20
		fakes := make([]*pendingFake, pods)
		for i := range fakes {
			fakes[i] = newPendingFake(1, func(context.Context, string) error { return errStuck })
			defer start(t, fakes[i].recovery(slog.New(slog.DiscardHandler)))()
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		for _, attempt := range []int{0, 4} {
			times := map[time.Time]bool{}
			for _, f := range fakes {
				times[f.tried("00001")[attempt].Truncate(time.Millisecond)] = true
			}
			if len(times) < pods/2 {
				t.Errorf("attempt %d came at only %d different times on %d pods", attempt, len(times), pods)
			}
		}
	})
}

func TestRecoveryLog(t *testing.T) {
	for name, tt := range map[string]struct {
		outcome func(context.Context, string) error
		want    []string // nothing is logged if it is empty
	}{
		"not merged yet": {outcome: func(context.Context, string) error {
			return fmt.Errorf("wrapped: %w", &client.Error{StatusCode: http.StatusNotFound, Code: client.CodeReceiptNotFound})
		}},
		"refused": {
			outcome: func(context.Context, string) error {
				return &client.Error{StatusCode: http.StatusConflict, Message: "sentinel", RequestID: "sentinel", Code: client.CodeMergeRefused}
			},
			want: []string{"recover merge", "status 409", client.CodeMergeRefused, "retry_in="},
		},
		"storage unreachable": {
			outcome: func(context.Context, string) error {
				return fmt.Errorf("%w: %w", errNoReceipt, errors.New("sentinel"))
			},
			want: []string{"recover merge", "no valid answer from storage", "retry_in="},
		},
		"storage slow": {
			outcome: func(context.Context, string) error {
				return fmt.Errorf("%w: sentinel: %w", errNoReceipt, context.DeadlineExceeded)
			},
			want: []string{"recover merge", "storage took too long", "retry_in="},
		},
		"another receipt": {
			outcome: func(context.Context, string) error {
				return fmt.Errorf("%w: sentinel: %w", errNoReceipt, client.ErrReceiptMismatch)
			},
			want: []string{"recover merge", client.ErrReceiptMismatch.Error(), "retry_in="},
		},
		"database": {
			outcome: func(context.Context, string) error { return errors.New("connect to user=sentinel") },
			want:    []string{"recover merge", "the database failed", "retry_in="},
		},
		"schema": {
			outcome: func(context.Context, string) error {
				return fmt.Errorf("%w: sentinel", collabdb.ErrIncompatible)
			},
			want: []string{"recover merge", collabdb.ErrIncompatible.Error(), "retry_in="},
		},
		"panic": {
			outcome: func(context.Context, string) error { panic("sentinel") },
			want:    []string{"merge recovery panicked", "stack=", "retry_in="},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				f := newPendingFake(1, tt.outcome)
				f.repo, f.ids = "01JM0000000000000000000001", []string{"01JM0000000000000000000002"}
				stop := start(t, f.recovery(slog.New(slog.NewTextHandler(&log, nil))))
				time.Sleep(5 * recoverEvery)
				stop()
				if n := len(f.tried(f.ids[0])); n < 2 {
					t.Errorf("tried %d times, want a retry", n)
				}
				if len(tt.want) == 0 && log.Len() != 0 {
					t.Errorf("logged %s", log.String())
				}
				for _, want := range tt.want {
					if !strings.Contains(log.String(), want) {
						t.Errorf("no %q in the log %s", want, log.String())
					}
				}
				for _, secret := range []string{"sentinel", "01JM0000000000000000000001", "01JM0000000000000000000002"} {
					if strings.Contains(log.String(), secret) {
						t.Errorf("%q in the log %s", secret, log.String())
					}
				}
			})
		})
	}
}
