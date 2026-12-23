package accounts_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

// errStore stands for a store error whose text must not reach the log.
var errStore = errors.New("GET https://user:hunter2@bucket.example")

// warmUp runs WarmUp and returns what it logged.
func warmUp(ctx context.Context, r *accounts.Repository) (string, error) {
	var log strings.Builder
	err := r.WarmUp(ctx, slog.New(slog.NewTextHandler(&log, nil)))
	return log.String(), err
}

func TestWarmUp(t *testing.T) {
	b, chain := stateBuckets(t)
	r := b.pod(t)
	if log, err := warmUp(t.Context(), r); err != nil || strings.Contains(log, "level=WARN") {
		t.Fatalf("got %v, log %q", err, log)
	}

	// Only a pod that already confirmed the generation can load it now.
	b.arch.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errStore)})
	if got := load(t, r); !proto.Equal(got, chain[2].gen.Directory) {
		t.Errorf("got %v, want the last generation", got)
	}
	wantLoadError(t, "cold pod", b.pod(t), accounts.ErrArchiveUnavailable)
}

func TestWarmUpOutage(t *testing.T) {
	const failures = 10
	for name, tt := range map[string]struct {
		store  func(b *bucketsV2) *fake.Store
		key    string
		reason string
	}{
		"live bucket": {func(b *bucketsV2) *fake.Store { return b.live }, accounts.Key, "read failed"},
		"archive":     {func(b *bucketsV2) *fake.Store { return b.arch }, "", accounts.ErrArchiveUnavailable.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, _ := stateBuckets(t)
				tt.store(b).Add(fake.Rule{Op: fake.OpGet, Key: tt.key, Times: failures, Fault: fake.Fail(errStore)})
				start := time.Now()
				log, err := warmUp(t.Context(), b.pod(t))
				if err != nil {
					t.Fatal(err)
				}
				if n := strings.Count(log, "level=WARN"); n != failures || strings.Count(log, tt.reason) != failures {
					t.Errorf("%d warnings, want %d with reason %q: %s", n, failures, tt.reason, log)
				}
				if strings.Contains(log, "hunter2") {
					t.Errorf("logged the store's error: %s", log)
				}

				// The waits double from 250-500 ms to 16-32 s and stay there.
				if d := time.Since(start); d < 79*time.Second || d > 160*time.Second {
					t.Errorf("%d retries took %v", failures, d)
				}
			})
		})
	}
}

// While the warm-up confirms the second generation, another call finds the third
// in the archive and then fails. Load still succeeds, but the pod holds no
// confirmation.
func TestWarmUpOvertaken(t *testing.T) {
	const cancelAfter = 100 * time.Millisecond // Shorter than the first wait.
	for name, canceled := range map[string]bool{"retried": false, "canceled": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, chain := stateBuckets(t)
				setRecord(t, b.arch, chain[2].gen.Directory.GetGeneration(), nil)
				b.setLive(t, chain[1])
				s, err := b.pod(t).Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				// Load reads the intent after it looked for the successor.
				st := &overtaken{Store: b.live, key: audit.Prefix + chain[1].gen.Directory.GetEventId()}
				b.opts.Store = st
				r := b.pod(t)
				st.after = func() {
					b.commit(t, chain[2])
					b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(errStore)})
					if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, errStore) {
						t.Errorf("Replace: got %v, want %v", err, errStore)
					}
					if canceled {
						time.AfterFunc(cancelAfter, cancel)
					}
				}

				start := time.Now()
				log, err := warmUp(ctx, r)
				d := time.Since(start)
				if st.after != nil {
					t.Fatal("WarmUp didn't read the intent")
				}
				if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, accounts.ErrArchive.Error()) {
					t.Errorf("log %q, want one warning with reason %q", log, accounts.ErrArchive)
				}
				if canceled {
					if !errors.Is(err, context.Canceled) || d != cancelAfter {
						t.Errorf("got %v after %v, want Canceled after %v", err, d, cancelAfter)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if d < 250*time.Millisecond || d > 500*time.Millisecond {
					t.Errorf("retried after %v, want 250-500 ms", d)
				}

				// Only a pod that holds the confirmation can load without the archive.
				b.arch.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errStore)})
				if got := load(t, r); !proto.Equal(got, chain[2].gen.Directory) {
					t.Errorf("got %v, want the last generation", got)
				}
			})
		})
	}
}

// An operator can repair a rolled-back directory while the pod keeps running.
func TestWarmUpRepairedDirectory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, chain := stateBuckets(t)
		b.setLive(t, chain[1])
		r := b.pod(t)
		done := make(chan error, 1)
		go func() {
			_, err := warmUp(t.Context(), r)
			done <- err
		}()
		time.Sleep(time.Minute)
		select {
		case err := <-done:
			t.Fatalf("ended with %v before the repair", err)
		default:
		}
		b.setLive(t, chain[2])
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestWarmUpCanceled(t *testing.T) {
	for name, fault := range map[string]fake.Fault{
		"between attempts": fake.Fail(errStore),
		"hung request":     fake.Delay(time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, _ := stateBuckets(t)
				b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fault})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				time.AfterFunc(5*time.Second, cancel)
				_, err := warmUp(ctx, b.pod(t))
				if d := time.Since(start); !errors.Is(err, context.Canceled) || d != 5*time.Second {
					t.Errorf("got %v after %v, want Canceled after 5s", err, d)
				}
			})
		})
	}
}

// A lost record ends the warm-up at once, and its repair doesn't lift the refusal.
func TestWarmUpRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, chain := stateBuckets(t)
		lost := chain[1]
		gen := lost.gen.Directory.GetGeneration()
		setRecord(t, b.arch, gen, nil)
		r := b.pod(t)
		start := time.Now()
		log, err := warmUp(t.Context(), r)
		checkRejected(t, "WarmUp", err, objectstore.ErrNotFound)
		if d := time.Since(start); d != 0 {
			t.Errorf("returned after %v, want no retry", d)
		}
		if strings.Count(log, "level=ERROR") != 1 || strings.Contains(log, "level=WARN") || strings.Contains(log, b.opts.Config.DirectoryID) {
			t.Errorf("log %q, want one error without the archive key", log)
		}

		setRecord(t, b.arch, gen, lost.record)
		_, err = warmUp(t.Context(), r)
		checkRejected(t, "WarmUp after repair", err, objectstore.ErrNotFound)
		_, err = r.Load(t.Context())
		checkRejected(t, "Load after repair", err, objectstore.ErrNotFound)
	})
}

func TestWarmUpVersion1(t *testing.T) {
	r, _ := newBucket(t).initialized(t)
	if _, err := warmUp(t.Context(), r); !errors.Is(err, accounts.ErrConfig) {
		t.Errorf("got %v, want ErrConfig", err)
	}
}
