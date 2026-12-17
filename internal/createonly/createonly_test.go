package createonly_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

const key = "orgs/acme/org"

// mine recognizes body by its exact bytes, as callers do by an immutable ID.
func mine(body []byte) createonly.Mine {
	return func(stored []byte) (bool, error) { return bytes.Equal(stored, body), nil }
}

func stored(t *testing.T, s *fake.Store) string {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPut(t *testing.T) {
	s := fake.New(nil)
	if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := stored(t, s); got != "a" {
		t.Fatalf("stored %q", got)
	}
}

// A write that landed but whose reply was lost or turned into an error is
// recognized by the read-back.
func TestPutLanded(t *testing.T) {
	for name, f := range map[string]fake.Fault{
		"lost reply":          fake.DropResponse(),
		"412 after the write": fake.FailAfter(objectstore.ErrPreconditionFailed),
		"5xx after the write": fake.FailAfter(objectstore.ErrUnknownOutcome),
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: f})
			if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); err != nil {
				t.Fatalf("Put: %v", err)
			}
		})
	}
}

func TestPutExists(t *testing.T) {
	s := fake.New(nil)
	if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); err != nil {
		t.Fatal(err)
	}
	err := createonly.Put(t.Context(), s, key, []byte("b"), mine([]byte("b")))
	if !errors.Is(err, createonly.ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
	if got := stored(t, s); got != "a" {
		t.Fatalf("stored %q, want the first write", got)
	}
}

// A 5xx before the write leaves the object missing, so Put sends it again.
func TestPutResends(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 3, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if got := stored(t, s); got != "a" {
		t.Fatalf("stored %q", got)
	}
}

// TestPutResendWaits checks that resends are spread out, so a short burst of
// throttling doesn't fail them all, and that the context ends a wait.
func TestPutResendWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		start := time.Now()
		if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); !errors.Is(err, createonly.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		if d := time.Since(start); d < 1750*time.Millisecond || d > 3500*time.Millisecond {
			t.Errorf("gave up after %v, want 1.75 to 3.5 s", d)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		start = time.Now()
		if err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a"))); !errors.Is(err, createonly.ErrUnknownOutcome) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want ErrUnknownOutcome wrapping context.DeadlineExceeded", err)
		}
		if d := time.Since(start); d != 100*time.Millisecond {
			t.Errorf("returned after %v, want the deadline of 100 ms", d)
		}
	})
}

func TestPutResendsExhausted(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a")))
	if !errors.Is(err, createonly.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
	// The fifth write would have succeeded, so a fourth resend would show here.
	if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("object after exhausted resends: %v, want none", err)
	}
}

func TestPutReadBack(t *testing.T) {
	t.Run("retried", func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
		s.Add(fake.Rule{Op: fake.OpGet, Times: 2, Fault: fake.Fail(errors.New("store down"))})
		if err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a"))); err != nil {
			t.Fatalf("Put: %v", err)
		}
	})

	t.Run("until the deadline", func(t *testing.T) {
		s := fake.New(nil)
		errDown := errors.New("store down")
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
		s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errDown)})
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a")))
		if !errors.Is(err, createonly.ErrUnknownOutcome) || !errors.Is(err, errDown) {
			t.Fatalf("got %v, want ErrUnknownOutcome wrapping the read error", err)
		}
	})

	t.Run("body can't be judged", func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
		errSchema := errors.New("newer schema")
		err := createonly.Put(t.Context(), s, key, []byte("a"), func([]byte) (bool, error) { return false, errSchema })
		if !errors.Is(err, createonly.ErrUnknownOutcome) || !errors.Is(err, errSchema) {
			t.Fatalf("got %v, want ErrUnknownOutcome wrapping the decode error", err)
		}
	})
}

// A request the store never sent is a definite failure on the first write,
// and an unknown outcome on a resend, because the first write may still land.
func TestPutNotSent(t *testing.T) {
	t.Run("first write", func(t *testing.T) {
		err := createonly.Put(t.Context(), fake.New(nil), "", []byte("a"), mine([]byte("a")))
		if !errors.Is(err, objectstore.ErrInvalidKey) || errors.Is(err, createonly.ErrUnknownOutcome) {
			t.Fatalf("got %v, want a definite ErrInvalidKey", err)
		}
	})

	t.Run("resend", func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrInvalidCondition)})
		err := createonly.Put(t.Context(), s, key, []byte("a"), mine([]byte("a")))
		if !errors.Is(err, createonly.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
	})
}

func TestPutDoneContext(t *testing.T) {
	s := fake.New(nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a")))
	if !errors.Is(err, context.Canceled) || errors.Is(err, createonly.ErrUnknownOutcome) {
		t.Fatalf("got %v, want a definite context.Canceled", err)
	}
}

// suspendedCtx is a context whose deadline can pass on the wall clock alone, as
// it does while a VM is suspended and the context's timer stands still.
type suspendedCtx struct {
	context.Context
	deadline time.Time
}

func (c *suspendedCtx) Deadline() (time.Time, bool) { return c.deadline, true }

// suspendingStore suspends the VM for two hours after each Put, past the
// context's deadline.
type suspendingStore struct {
	*fake.Store
	ctx *suspendedCtx
}

func (s suspendingStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.Store.Put(ctx, key, body, size, cond)
	s.ctx.deadline = clocktest.Suspend(s.ctx.deadline, -2*time.Hour)
	return v, err
}

// A deadline that passed on the wall clock stops the first write and every
// resend, though the context's timer hasn't fired.
func TestPutWallClockDeadline(t *testing.T) {
	t.Run("first write", func(t *testing.T) {
		s := fake.New(nil)
		ctx := &suspendedCtx{Context: t.Context(), deadline: clocktest.Suspend(time.Now().Add(time.Hour), -2*time.Hour)}
		err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a")))
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, createonly.ErrUnknownOutcome) {
			t.Fatalf("got %v, want a definite context.DeadlineExceeded", err)
		}
		if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("Put wrote %s", key)
		}
	})

	t.Run("resend", func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		ctx := &suspendedCtx{Context: t.Context(), deadline: time.Now().Add(time.Hour)}
		err := createonly.Put(ctx, suspendingStore{Store: s, ctx: ctx}, key, []byte("a"), mine([]byte("a")))
		if !errors.Is(err, createonly.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("Put resent %s", key)
		}
	})
}

// A hung write times out on its own after 10 seconds, on fake time, leaving
// time for the read-back.
func TestPutHungWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DelayReply(time.Hour)})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		start := time.Now()
		if err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a"))); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if d := time.Since(start); d != 10*time.Second {
			t.Fatalf("Put took %v, want 10s", d)
		}
	})
}

// A hung read-back times out on its own, on fake time, and the next one finds
// the object missing, so Put resends.
func TestPutHungRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		s.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Delay(time.Hour)})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		start := time.Now()
		if err := createonly.Put(ctx, s, key, []byte("a"), mine([]byte("a"))); err != nil {
			t.Fatalf("Put: %v", err)
		}
		// The resend waits 250 to 500 ms.
		if d, read := time.Since(start), 10*time.Second+50*time.Millisecond; d < read+250*time.Millisecond || d > read+500*time.Millisecond {
			t.Fatalf("Put took %v, want %v and one resend wait", d, read)
		}
	})
}
