package maintenance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
)

var errStore = errors.New("store down")

// A renew that waits RenewEvery leaves no time for another one when it hangs.
func TestRenewsEarly(t *testing.T) {
	if m := newEnv(t).maintainer(); m.renewEvery <= 0 || m.renewEvery > lease.RenewEvery/2 {
		t.Errorf("renewEvery = %v, want at most half of %v", m.renewEvery, lease.RenewEvery)
	}
}

// TestRunRetriesAcquire checks that Run logs a failed acquire, waits before
// it tries again, and then takes the lease without another warning.
func TestRunRetriesAcquire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		m := e.maintainer()
		m.cfg.Now = time.Now
		m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
		e.s.Add(fake.Rule{Op: fake.OpAny, Key: LeaseKey, Times: 1, Fault: fake.Fail(errStore)})
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			m.Run(ctx)
			close(done)
		}()
		time.Sleep(m.acquireEvery - time.Nanosecond)
		synctest.Wait()
		if n := strings.Count(e.log.String(), "take maintenance lease"); n != 1 || len(holder(t, e.s)) != 0 {
			t.Errorf("%d warnings before the next try, want 1 and a free lease", n)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if len(holder(t, e.s)) == 0 {
			t.Error("Run didn't take the lease on its second try")
		}
		stop()
		<-done
		if got := e.log.String(); strings.Count(got, "maintenance lease") != 1 {
			t.Errorf("log after one failed acquire:\n%s", got)
		}
	})
}

func TestRunLogsFailedRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		m := e.maintainer()
		m.cfg.Now = time.Now
		m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			m.Run(ctx)
			close(done)
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		e.s.Add(fake.Rule{Op: fake.OpPut, Key: LeaseKey, Fault: fake.Fail(errStore)})
		stop()
		<-done
		if !strings.Contains(e.log.String(), "release maintenance lease") {
			t.Errorf("no warning about the failed release in:\n%s", e.log)
		}
	})
}

// Work that fails is logged, and work that was canceled isn't.
func TestErrorsLogged(t *testing.T) {
	for name, c := range map[string]struct {
		rule fake.Rule
		run  func(context.Context, *Maintainer)
		want string
	}{
		"gc": {
			fake.Rule{Op: fake.OpList, Fault: fake.Fail(errStore)},
			func(ctx context.Context, m *Maintainer) { <-m.collect(ctx, nil) }, "msg=gc ",
		},
		"sweep": {
			fake.Rule{Op: fake.OpList, Key: "names/", Fault: fake.Fail(errStore)},
			func(ctx context.Context, m *Maintainer) { m.sweep(ctx) }, `msg="list repositories"`,
		},
		"claim": {
			fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errStore)},
			func(ctx context.Context, m *Maintainer) { m.sweep(ctx) }, `msg="read name claim"`,
		},
		"manifest": {
			fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errStore)},
			func(ctx context.Context, m *Maintainer) { m.sweep(ctx) }, `msg="read manifest"`,
		},
		"compaction": {
			fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errStore)},
			func(ctx context.Context, m *Maintainer) { m.compact(ctx, job{"acme/app", repoID}) }, "msg=compact ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			m := e.maintainer()
			e.s.Add(c.rule)
			c.run(t.Context(), m)
			got := e.log.String()
			if n := strings.Count(got, c.want); n != 1 || !strings.Contains(got, "level=ERROR") {
				t.Errorf("%d lines with %s, want 1 at ERROR:\n%s", n, c.want, got)
			}
			if len(m.queue) != 0 {
				t.Errorf("queued %v after an error", m.queue)
			}
		})
		t.Run(name+" canceled", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t)
				m := e.maintainer()
				c.rule.Fault = fake.Delay(time.Hour)
				e.s.Add(c.rule)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				c.run(ctx, m)
				if got := e.log.String(); got != "" {
					t.Errorf("canceled work logged:\n%s", got)
				}
			})
		})
	}
}

// One repository that can't be read doesn't stop the sweep.
func TestSweepSkipsBrokenRepository(t *testing.T) {
	e := newEnv(t)
	other := ulid.New(time.Now())
	e.addRepo(other, "zoo")
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: names.Key("acme", "app"), Fault: fake.Fail(errStore)})
	m := e.maintainer()
	m.sweep(t.Context())
	if len(m.seen[other]) != 1 || len(m.seen[repoID]) != 0 {
		t.Errorf("seen %v, want only %s", m.seen, other)
	}
}

// One wake may stand for several jobs, so a compactor that takes one wakes
// the next compactor while more are left.
func TestTakePassesWakeOn(t *testing.T) {
	m := newEnv(t).maintainer()
	m.enqueue(job{"acme/a", "a"})
	m.enqueue(job{"acme/b", "b"})
	<-m.wake
	for _, left := range []int{1, 0} {
		if _, ok := m.take(); !ok {
			t.Fatal("no job")
		}
		if len(m.wake) != left {
			t.Fatalf("%d wakes with %d jobs left, want %d", len(m.wake), left, left)
		}
		if left == 1 {
			<-m.wake
		}
	}
}
