package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var _ token.AccountChecker = (*accounts.CredentialChecker)(nil)

// maxAge is the bound of ADR 0083 on the age of a read.
const maxAge = 10 * time.Second

// liveV2 stands in for the live directory that the pods of a test share.
type liveV2 struct {
	d     *margitv1.AccountDirectory
	err   error
	delay time.Duration
	loads atomic.Int32
}

func (l *liveV2) load() (*margitv1.AccountDirectory, error) {
	l.loads.Add(1)
	time.Sleep(l.delay)
	return l.d, l.err
}

// suspensions returns generation gen of a verified version 2 directory in which
// alice is suspended or not, bob has a cutoff at 100 s and carol has no record.
func suspensions(t *testing.T, gen uint64, aliceSuspended bool) *margitv1.AccountDirectory {
	t.Helper()
	d := directoryV2(resign)
	d.Generation = gen
	d.Bindings = append(d.GetBindings(), &margitv1.AccountBinding{Subject: "carol", AccountId: id(12), EventId: id(22)})
	if !aliceSuspended {
		d.States = d.GetStates()[1:]
	}
	b, err := accounts.EncodeV2(signingtest.Signer(), config(d), d)
	if err != nil {
		t.Fatal(err)
	}
	got, err := accounts.DecodeV2(t.Context(), signingtest.Verifier(t, fake.New(now)), config(d), b)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// wantAccepts fails t unless c decides want for alice.
func wantAccepts(t *testing.T, name string, c *accounts.CredentialChecker, want bool) {
	t.Helper()
	if _, got, err := c.Accepts(t.Context(), authn.HumanSubject(issuer, "alice"), now()); err != nil || got != want {
		t.Errorf("%s: got %t, %v, want %t", name, got, err, want)
	}
}

// wantUndecided fails t unless c fails with want.
func wantUndecided(t *testing.T, name string, c *accounts.CredentialChecker, want error) {
	t.Helper()
	if account, got, err := c.Accepts(t.Context(), authn.HumanSubject(issuer, "alice"), now()); account != "" || got || !errors.Is(err, want) {
		t.Errorf("%s: got %q, %t, %v, want %v", name, account, got, err, want)
	}
}

func TestCredentialCheckerAccepts(t *testing.T) {
	live := &liveV2{d: suspensions(t, 5, true)}
	before := proto.CloneOf(live.d)
	c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)
	cutoff := time.Unix(100, 0)

	for name, subject := range map[string]string{
		"service account": "serviceaccount:alice",
		"legacy subject":  "oidc:alice",
		"bare sub":        "alice",
		"no sub":          authn.HumanSubject(issuer, ""),
		"anonymous":       "",
	} {
		if _, got, err := c.Accepts(t.Context(), subject, now()); got || !errors.Is(err, accounts.ErrMismatch) {
			t.Errorf("%s: got %t, %v, want ErrMismatch", name, got, err)
		}
	}
	if n := live.loads.Load(); n != 0 {
		t.Errorf("%d reads for subjects that aren't human, want 0", n)
	}

	for name, tt := range map[string]struct {
		subject string
		issued  time.Time
		want    bool
		account string
	}{
		"suspended":                {authn.HumanSubject(issuer, "alice"), now(), false, ""},
		"issued at the cutoff":     {authn.HumanSubject(issuer, "bob"), cutoff, true, id(11)},
		"issued before the cutoff": {authn.HumanSubject(issuer, "bob"), cutoff.Add(-time.Millisecond), false, ""},
		"no state record":          {authn.HumanSubject(issuer, "carol"), now(), true, id(12)},
		"unbound":                  {authn.HumanSubject(issuer, "dave"), now(), true, ""},
		"other case":               {authn.HumanSubject(issuer, "Alice"), now(), true, ""},
		"other issuer's carol":     {authn.HumanSubject("https://other.example", "carol"), now(), false, ""},
		"other issuer, unbound":    {authn.HumanSubject("https://other.example", "dave"), now(), false, ""},
		"other spelling of issuer": {authn.HumanSubject(issuer+"/", "carol"), now(), false, ""},
	} {
		if account, got, err := c.Accepts(t.Context(), tt.subject, tt.issued); err != nil || got != tt.want || account != tt.account {
			t.Errorf("%s: got %q, %t, %v, want %q, %t", name, account, got, err, tt.account, tt.want)
		}
	}
	if n := live.loads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
	if !proto.Equal(live.d, before) {
		t.Error("changed the directory")
	}
}

// Once any call on a pod finds a later generation in the archive, the checker
// stops using its recent copy, even if the live directory can't be read then.
func TestCredentialCheckerSuccessorV2(t *testing.T) {
	b, chain := stateBuckets(t)
	last := chain[2]
	setRecord(t, b.arch, last.gen.Directory.GetGeneration(), nil)
	b.setLive(t, chain[1])
	r := b.pod(t)
	c := accounts.NewCredentialChecker(t.Context(), r)

	// The last generation suspends alina.
	wantAlina := func(name string, want bool) {
		t.Helper()
		if _, got, err := c.Accepts(t.Context(), authn.HumanSubject(issuer, "alina"), now()); err != nil || got != want {
			t.Errorf("%s: got %t, %v, want %t", name, got, err, want)
		}
	}
	wantAlina("active", true)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	b.commit(t, last)
	b.setLive(t, chain[1])
	check := b.unchanged(t)
	wantAlina("before the successor is found", true)
	wantUndecided(t, "cold pod", accounts.NewCredentialChecker(t.Context(), b.pod(t)), accounts.ErrRollback)

	// Both the reread of Replace and the next read of the checker fail.
	errLiveDown := errors.New("live bucket down")
	b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 2, Fault: fake.Fail(errLiveDown)})
	if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, errLiveDown) {
		t.Errorf("Replace: got %v, want %v", err, errLiveDown)
	}
	wantUndecided(t, "live bucket down", c, errLiveDown)
	wantUndecided(t, "rolled back", c, accounts.ErrRollback)
	check("rolled back")

	b.setLive(t, last)
	wantAlina("last generation live again", false)
}

// With a version 1 Repository no check accepts anyone, whatever is live.
func TestCredentialCheckerRepository(t *testing.T) {
	b := newBucket(t)
	wantUndecided(t, "no directory", accounts.NewCredentialChecker(t.Context(), b.pod(t)), accounts.ErrMissing)

	r, _ := b.initialized(t)
	getOrBind(t, r, "alice")
	live, n := read(t, b.st, accounts.Key), events(t, b.st)
	wantUndecided(t, "version 1", accounts.NewCredentialChecker(t.Context(), r), accounts.ErrSchemaVersion)

	b.arch.down = true
	wantUndecided(t, "archive down", accounts.NewCredentialChecker(t.Context(), b.pod(t)), accounts.ErrArchiveUnavailable)
	b.arch.down = false
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != n {
		t.Error("a check wrote to the bucket")
	}

	env, err := accounts.EncodeV2(b.opts.Signer, b.opts.Config, directoryV2(resign))
	if err != nil {
		t.Fatal(err)
	}
	overwrite(t, b.st, accounts.Key, env)
	wantUndecided(t, "version 2", accounts.NewCredentialChecker(t.Context(), b.pod(t)), accounts.ErrSchemaVersion)
}

// A cold pod's replay takes longer than any check waits. It outlives the request
// that started it, and ends with the process.
func TestCredentialCheckerColdReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		r, s := b.initialized(t)
		grow(t, r, s)

		// Each archive read is within its own limit, and together they take over
		// 10 seconds.
		b.arch.st.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Delay(4 * time.Second)})
		process, stop := context.WithCancel(t.Context())
		defer stop()
		c := accounts.NewCredentialChecker(process, b.pod(t))

		request, cancel := context.WithCancel(t.Context())
		cancel()
		if _, got, err := c.Accepts(request, authn.HumanSubject(issuer, "alice"), now()); got || !errors.Is(err, context.Canceled) {
			t.Errorf("canceled request: got %t, %v, want Canceled", got, err)
		}
		wantUndecided(t, "during the replay", c, accounts.ErrStale)
		time.Sleep(time.Minute)
		synctest.Wait()

		// Only a pod that kept the result of the replay gets past the archive.
		b.arch.down = true
		wantUndecided(t, "after the replay", c, accounts.ErrSchemaVersion)

		stop()
		wantUndecided(t, "stopped process", c, context.Canceled)
	})
}

// The archive's permanent refusal, found by any user of the shared Repository,
// ends the use of a copy that is still recent.
func TestCredentialCheckerRefusedArchive(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	live := &liveV2{d: suspensions(t, 5, false)}
	c := accounts.NewTestCredentialChecker(r, live.load, time.Now)
	wantAccepts(t, "before", c, true)

	record := read(t, b.arch.st, archiveKey(1))
	deleteRecord(t, b, 1)
	_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
	checkRejected(t, "Replace", err, objectstore.ErrNotFound)
	wantUndecided(t, "cached copy", c, accounts.ErrArchive)

	overwrite(t, b.arch.st, archiveKey(1), record)
	wantUndecided(t, "after repair", c, objectstore.ErrNotFound)
	if n := live.loads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
}

// Generations that other operations confirm count for the checker too.
func TestCredentialCheckerSharedGeneration(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	live := &liveV2{d: suspensions(t, 2, false)}
	c := accounts.NewTestCredentialChecker(r, live.load, time.Now)
	wantAccepts(t, "active", c, true)

	// The recent copy is of generation 2, and the pod now confirms 4.
	grow(t, r, s)
	live.d = suspensions(t, 4, true)
	wantAccepts(t, "after other writes", c, false)
	if n := live.loads.Load(); n != 2 {
		t.Errorf("%d reads, want 2", n)
	}

	getOrBind(t, r, "dave")
	wantUndecided(t, "older than the last write", c, accounts.ErrRollback)

	// A write that lands during a read makes its result old, which is no
	// rollback. The check reads again.
	older, newer := suspensions(t, 5, false), suspensions(t, 6, true)
	loads := 0
	c = accounts.NewTestCredentialChecker(r, func() (*margitv1.AccountDirectory, error) {
		loads++
		if loads > 1 {
			return newer, nil
		}
		_, err := r.GetOrBind(t.Context(), operator, issuer, "erin")
		return older, err
	}, time.Now)
	wantAccepts(t, "write during the read", c, false)
	if loads != 2 {
		t.Errorf("%d reads, want 2", loads)
	}
}

// A check that starts after the archive's permanent refusal fails at once,
// although a read that began before the refusal still runs.
func TestCredentialCheckerRefusedDuringRead(t *testing.T) {
	d := suspensions(t, 5, false)
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		r, s := b.initialized(t)
		release := make(chan struct{})
		defer close(release)
		c := accounts.NewTestCredentialChecker(r, func() (*margitv1.AccountDirectory, error) {
			<-release
			return d, nil
		}, time.Now)

		request, cancel := context.WithCancel(t.Context())
		cancel()
		if _, got, err := c.Accepts(request, authn.HumanSubject(issuer, "alice"), now()); got || !errors.Is(err, context.Canceled) {
			t.Errorf("request that starts the read: got %t, %v, want Canceled", got, err)
		}

		deleteRecord(t, b, 1)
		_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
		checkRejected(t, "Replace", err, objectstore.ErrNotFound)

		start := time.Now()
		wantUndecided(t, "read still running", c, accounts.ErrArchive)
		if waited := time.Since(start); waited != 0 {
			t.Errorf("waited %v, want 0", waited)
		}
	})
}

// A read that was once too old stays so, although the clock goes back before it
// ends. Requests that already wait for it fail as soon as another one finds it
// too old.
func TestCredentialCheckerExpiryLatch(t *testing.T) {
	d := suspensions(t, 5, false)
	start := time.Now()
	for name, tt := range map[string]struct {
		clock time.Time
		// check is whether a request looks at the clock during the read.
		check bool
	}{
		"monotonic clock":            {clocktest.Suspend(start.Add(maxAge), -maxAge), true},
		"wall clock":                 {clocktest.Suspend(start, maxAge), true},
		"wall clock, then a timeout": {clocktest.Suspend(start, maxAge/2), true},
		"seen only by the read":      {clocktest.Suspend(start, maxAge), false},
	} {
		synctest.Test(t, func(t *testing.T) {
			var (
				clock atomic.Pointer[time.Time]
				loads atomic.Int32
			)
			clock.Store(&start)
			release := make(chan struct{})
			c := accounts.NewTestCredentialChecker(&accounts.Repository{}, func() (*margitv1.AccountDirectory, error) {
				loads.Add(1)
				<-release
				return d, nil
			}, func() time.Time { return *clock.Load() })

			request, cancel := context.WithCancel(t.Context())
			defer cancel()
			const waiting = 3
			waiters := make(chan error, waiting)
			for range waiting {
				go func() {
					_, _, err := c.Accepts(request, authn.HumanSubject(issuer, "alice"), now())
					waiters <- err
				}()
			}
			synctest.Wait()

			want := accounts.ErrStale
			clock.Store(&tt.clock)
			if tt.check {
				wantUndecided(t, name+", too old", c, accounts.ErrStale)
				clock.Store(&start)
			} else {
				cancel()
				want = context.Canceled
			}
			synctest.Wait()

			// The read still runs, and the waiters' own timers have not fired.
			for range waiting {
				select {
				case err := <-waiters:
					if !errors.Is(err, want) {
						t.Errorf("%s, waiting request: got %v, want %v", name, err, want)
					}
				default:
					t.Errorf("%s: a request still waits", name)
				}
			}
			close(release)
			synctest.Wait()
			clock.Store(&start)
			wantAccepts(t, name+", next read", c, true)
			if n := loads.Load(); n != 2 {
				t.Errorf("%s: %d reads, want 2", name, n)
			}
		})
	}
}

// Two warm pods refuse a suspended account once their copy is 10 seconds old,
// although on each of them one of the clocks stands still.
func TestCredentialCheckerBound(t *testing.T) {
	start := time.Now()
	live := &liveV2{d: suspensions(t, 5, false)}
	type pod struct {
		name string
		c    *accounts.CredentialChecker
		age  time.Duration
	}
	newPod := func(name string, at func(age time.Duration) time.Time) *pod {
		p := &pod{name: name}
		p.c = accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at(p.age) })
		return p
	}
	pods := []*pod{
		newPod("monotonic clock only", func(age time.Duration) time.Time { return clocktest.Suspend(start.Add(age), -age) }),
		newPod("wall clock only", func(age time.Duration) time.Time { return clocktest.Suspend(start, age) }),
	}
	for _, p := range pods {
		wantAccepts(t, p.name+", active", p.c, true)
	}

	live.d = suspensions(t, 6, true)
	for _, p := range pods {
		p.age = maxAge - time.Second
		wantAccepts(t, p.name+", within the bound", p.c, true)
		p.age = maxAge
		wantAccepts(t, p.name+", at the bound", p.c, false)
	}
	if n := live.loads.Load(); n != 4 {
		t.Errorf("%d reads, want 2 per pod", n)
	}
}

// The age counts from the start of a read, not from its end.
func TestCredentialCheckerSlowRead(t *testing.T) {
	d := suspensions(t, 5, false)
	synctest.Test(t, func(t *testing.T) {
		live := &liveV2{d: d, delay: 4 * time.Second}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)
		wantAccepts(t, "first read", c, true)
		time.Sleep(5 * time.Second)
		wantAccepts(t, "9 s after its start", c, true)
		if n := live.loads.Load(); n != 1 {
			t.Errorf("%d reads after 9 s, want 1", n)
		}
		time.Sleep(time.Second)
		wantAccepts(t, "10 s after its start", c, true)
		if n := live.loads.Load(); n != 2 {
			t.Errorf("%d reads after 10 s, want 2", n)
		}

		// A read that takes as long as the bound decides nothing.
		time.Sleep(maxAge)
		live.delay = maxAge
		wantUndecided(t, "10 s read", c, accounts.ErrStale)
		synctest.Wait()
		live.delay = 0
		wantAccepts(t, "next read", c, true)
	})
}

// Requests share one read, which neither ends with the request that started it
// nor holds any of them longer than its result could be used.
func TestCredentialCheckerSharedRead(t *testing.T) {
	d := suspensions(t, 5, false)
	synctest.Test(t, func(t *testing.T) {
		var loads atomic.Int32
		release := make(chan struct{})
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, func() (*margitv1.AccountDirectory, error) {
			loads.Add(1)
			<-release
			return d, nil
		}, time.Now)

		start := time.Now()
		first, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, got, err := c.Accepts(first, authn.HumanSubject(issuer, "alice"), now()); got || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("first request: got %t, %v after %v, want its own deadline", got, err, time.Since(start))
		}

		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { wantUndecided(t, "waiting request", c, accounts.ErrStale) })
		}
		wg.Wait()
		if waited := time.Since(start); waited != maxAge {
			t.Errorf("waited until %v after the read began, want %v", waited, maxAge)
		}
		time.Sleep(time.Minute)
		wantUndecided(t, "late request", c, accounts.ErrStale)
		if n := loads.Load(); n != 1 {
			t.Errorf("%d reads, want 1", n)
		}

		// The slow read ends, and its result is too old to use.
		close(release)
		synctest.Wait()
		for range 20 {
			wg.Go(func() { wantAccepts(t, "after the slow read", c, true) })
		}
		wg.Wait()
		if n := loads.Load(); n != 2 {
			t.Errorf("%d reads, want 2", n)
		}
	})
}

// Once a copy is too old, only a good new read decides again.
func TestCredentialCheckerFailedRead(t *testing.T) {
	errRead := errors.New("read failed")
	v1 := directory(resign)
	v1.Generation = 7
	for name, tt := range map[string]struct {
		d         *margitv1.AccountDirectory
		err, want error
	}{
		"read fails":   {suspensions(t, 7, false), errRead, errRead},
		"no directory": {nil, nil, accounts.ErrSchemaVersion},
		"version 1":    {v1, nil, accounts.ErrSchemaVersion},
	} {
		start := time.Now()
		at := start
		live := &liveV2{d: suspensions(t, 6, false)}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at })
		wantAccepts(t, name+", before", c, true)

		live.d, live.err = tt.d, tt.err
		at = clocktest.Suspend(start, maxAge)
		wantUndecided(t, name, c, tt.want)

		// The wall clock steps back to when the old copy was recent.
		at = start
		wantUndecided(t, name+", clock stepped back", c, tt.want)

		live.d, live.err = suspensions(t, 6, false), nil
		wantAccepts(t, name+", same generation again", c, true)
	}
}
