package fake_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

var errInjected = errors.New("injected")

func putFault(ctx context.Context, s *fake.Store, key, body string, cond objectstore.Condition) error {
	_, err := s.Put(ctx, key, strings.NewReader(body), int64(len(body)), cond)
	return err
}

// stored returns the body at key, or "" when there is none.
func stored(t *testing.T, s *fake.Store, key string) string {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPutFaults(t *testing.T) {
	cases := []struct {
		name    string
		fault   fake.Fault
		timeout time.Duration
		want    error
		applied bool
	}{
		{"DropResponse", fake.DropResponse(), 0, objectstore.ErrUnknownOutcome, true},
		{"DelayReply timeout", fake.DelayReply(time.Minute), 50 * time.Millisecond, objectstore.ErrUnknownOutcome, true},
		{"DelayReply short", fake.DelayReply(time.Millisecond), 0, nil, true},
		{"FailAfter", fake.FailAfter(errInjected), 0, errInjected, true},
		{"Fail", fake.Fail(errInjected), 0, errInjected, false},
		{"Delay timeout", fake.Delay(time.Minute), 50 * time.Millisecond, objectstore.ErrUnknownOutcome, false},
		{"Delay short", fake.Delay(time.Millisecond), 0, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := fake.New(nil)
			s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: c.fault})
			ctx := t.Context()
			if c.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.timeout)
				defer cancel()
			}
			err := putFault(ctx, s, "k", "v", objectstore.CreateOnly())
			if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("Put: got %v, want %v", err, c.want)
			}
			if got := stored(t, s, "k") == "v"; got != c.applied {
				t.Errorf("applied = %v, want %v", got, c.applied)
			}
		})
	}
}

func TestOtherOpFaults(t *testing.T) {
	errGet, errList, errDelete := errors.New("get"), errors.New("list"), errors.New("delete")
	s := fake.New(nil)
	mustPutFake(t, s, "k", "v")
	s.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errGet)})
	s.Add(fake.Rule{Op: fake.OpList, Times: 1, Fault: fake.Fail(errList)})
	s.Add(fake.Rule{Op: fake.OpDelete, Times: 1, Fault: fake.Fail(errDelete)})

	// Calls run in the reverse order of the rules, so each must find its own.
	if err := s.Delete(t.Context(), "k"); !errors.Is(err, errDelete) {
		t.Errorf("Delete: got %v, want the Delete rule's error", err)
	}
	var listErr error
	for _, err := range s.List(t.Context(), "", "") {
		listErr = err
	}
	if !errors.Is(listErr, errList) {
		t.Errorf("List: got %v, want the List rule's error", listErr)
	}
	if _, err := s.Get(t.Context(), "k", ""); !errors.Is(err, errGet) {
		t.Errorf("Get: got %v, want the Get rule's error", err)
	}
}

func TestDropResponseOnDelete(t *testing.T) {
	s := fake.New(nil)
	mustPutFake(t, s, "k", "v")
	s.Add(fake.Rule{Op: fake.OpDelete, Times: 1, Fault: fake.DropResponse()})
	if err := s.Delete(t.Context(), "k"); err == nil || errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Errorf("Delete with a dropped reply: got %v, want a plain error", err)
	}
	if got := stored(t, s, "k"); got != "" {
		t.Errorf("Delete with a dropped reply wasn't applied, body %q", got)
	}
}

func TestGetOnlyFaults(t *testing.T) {
	s := fake.New(nil)
	mustPutFake(t, s, "k", "abcdef")
	// A Corrupt rule must not use up its Skip on a List or shadow a Put rule.
	s.Add(fake.Rule{Key: "k", Skip: 1, Times: 1, Fault: fake.Corrupt()})
	s.Add(fake.Rule{Op: fake.OpPut, Key: "k", Times: 1, Fault: fake.Fail(errInjected)})
	for _, err := range s.List(t.Context(), "k", "") {
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := putFault(t.Context(), s, "k", "x", objectstore.CreateOnly()); !errors.Is(err, errInjected) {
		t.Errorf("Put: got %v, want the Put rule's error", err)
	}
	if got := stored(t, s, "k"); got != "abcdef" {
		t.Errorf("first Get: got %q, want it skipped", got)
	}
	if got := stored(t, s, "k"); got == "abcdef" {
		t.Error("second Get wasn't corrupted")
	}
}

func TestTruncateAndCorrupt(t *testing.T) {
	s := fake.New(nil)
	mustPutFake(t, s, "t", "abcdef")
	mustPutFake(t, s, "c", "abcdef")
	// A rule that matches List as well as Get must leave List alone and stay
	// available for the Get.
	s.Add(fake.Rule{Key: "c", Times: 1, Fault: fake.Corrupt()})
	s.Add(fake.Rule{Key: "t", Times: 1, Fault: fake.Truncate(3)})
	for _, err := range s.List(t.Context(), "c", "") {
		if err != nil {
			t.Fatal(err)
		}
	}
	o, err := s.Get(t.Context(), "t", "")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(o.Body); string(b) != "abc" || o.Size != 3 {
		t.Errorf("Truncate: got %q with size %d, want abc with size 3", b, o.Size)
	}
	if got := stored(t, s, "c"); len(got) != 6 || got == "abcdef" {
		t.Errorf("Corrupt: got %q, want 6 different bytes", got)
	}
	if got := stored(t, s, "c"); got != "abcdef" {
		t.Errorf("Corrupt changed the stored object: %q", got)
	}
}

func TestMatching(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Cond: fake.CondIfMatch, Skip: 1, Times: 1, Fault: fake.Fail(errInjected)})
	v := mustPutFake(t, s, "repos/x/manifest", "v0")
	mustPutFake(t, s, "repos/x/y/manifest", "y0")
	update := func(key string) error {
		var err error
		if vv, perr := s.Put(t.Context(), key, strings.NewReader("v1"), 2, objectstore.IfMatch(v)); perr == nil {
			v = vv
		} else {
			err = perr
		}
		return err
	}
	cases := []struct {
		name string
		got  error
		want error
	}{
		{"* doesn't cross /", putFault(t.Context(), s, "repos/x/y/manifest", "v1", objectstore.IfMatch(v)), objectstore.ErrPreconditionFailed},
		{"skipped", update("repos/x/manifest"), nil},
		{"fires", putFault(t.Context(), s, "repos/x/manifest", "v2", objectstore.IfMatch(v)), errInjected},
		{"used up", putFault(t.Context(), s, "repos/x/manifest", "v2", objectstore.IfMatch(v)), nil},
	}
	for _, c := range cases {
		if c.want == nil && c.got != nil || c.want != nil && !errors.Is(c.got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestAfterApplyNeedsSuccess(t *testing.T) {
	s := fake.New(nil)
	mustPutFake(t, s, "k", "v")
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
	if err := putFault(t.Context(), s, "k", "w", objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrPreconditionFailed) {
		t.Errorf("failed Put: got %v, want ErrPreconditionFailed", err)
	}
	if err := putFault(t.Context(), s, "k2", "w", objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Errorf("second Put: got %v, want ErrUnknownOutcome, because the failed Put didn't use up the rule", err)
	}
}

func TestTimesUnderConcurrency(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.FailAfter(errInjected)})
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := range 16 {
		wg.Go(func() {
			if errors.Is(putFault(t.Context(), s, string(rune('a'+i)), "v", objectstore.CreateOnly()), errInjected) {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := failed.Load(); n != 1 {
		t.Errorf("rule fired %d times, want 1", n)
	}
}

func TestAddPanics(t *testing.T) {
	for _, r := range []fake.Rule{{Key: "repos/[a"}, {Fault: fake.Truncate(-1)}, {Op: fake.OpPut, Fault: fake.Corrupt()}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Add(%+v) didn't panic", r)
				}
			}()
			fake.New(nil).Add(r)
		}()
	}
}

func mustPutFake(t *testing.T, s *fake.Store, key, body string) objectstore.Version {
	t.Helper()
	v, err := s.Put(t.Context(), key, strings.NewReader(body), int64(len(body)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	return v
}
