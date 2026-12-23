package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
)

const issuer = "https://idp.example"

// getOrBind binds sub on r and fails t on an error.
func getOrBind(t *testing.T, r *accounts.Repository, sub string) string {
	t.Helper()
	got, err := r.GetOrBind(t.Context(), operator, issuer, sub)
	if err != nil {
		t.Fatalf("GetOrBind %s: %v", sub, err)
	}
	return got
}

// boundTo returns the account that a pod with nothing cached finds for sub.
func (b *bucket) boundTo(t *testing.T, sub string) string {
	t.Helper()
	got, err := b.pod(t).Lookup(t.Context(), issuer, sub)
	if err != nil {
		t.Fatalf("Lookup %s: %v", sub, err)
	}
	return got
}

// checkRefused fails t unless a call returned want and no account.
func checkRefused(t *testing.T, name, got string, err, want error) {
	t.Helper()
	if got != "" || !errors.Is(err, want) {
		t.Errorf("%s: got %q, %v, want no account and %v", name, got, err, want)
	}
}

func TestLookup(t *testing.T) {
	b := newBucket(t)
	got, err := b.pod(t).Lookup(t.Context(), issuer, "alice")
	checkRefused(t, "no directory", got, err, accounts.ErrMissing)

	r, _ := b.initialized(t)
	alice := getOrBind(t, r, "alice")
	if got := b.boundTo(t, "alice"); got != alice {
		t.Errorf("got %q, want %q", got, alice)
	}
	before := events(t, b.st)
	for _, sub := range []string{"", "Alice", "alice ", "alic", "bob", "\xff", strings.Repeat("a", accounts.MaxSubjectSize+1)} {
		got, err := r.Lookup(t.Context(), issuer, sub)
		checkRefused(t, fmt.Sprintf("subject %q", sub), got, err, accounts.ErrUnbound)
	}
	if n := events(t, b.st); n != before {
		t.Errorf("%d events, want %d", n, before)
	}
}

func TestLookupHuman(t *testing.T) {
	const otherIssuer = "https://other.example"
	b := newBucket(t)
	for _, iss := range []string{issuer, otherIssuer} {
		got, err := b.pod(t).LookupHuman(t.Context(), authn.HumanSubject(iss, "alice"))
		checkRefused(t, "no directory, "+iss, got, err, accounts.ErrMissing)
	}

	r, _ := b.initialized(t)
	alice := getOrBind(t, r, "alice")
	live, before := read(t, b.st, accounts.Key), events(t, b.st)
	if got, err := b.pod(t).LookupHuman(t.Context(), authn.HumanSubject(issuer, "alice")); err != nil || got != alice {
		t.Errorf("alice: got %q, %v, want %q", got, err, alice)
	}
	for name, tt := range map[string]struct {
		principal string
		want      error
	}{
		"unbound":                  {authn.HumanSubject(issuer, "bob"), accounts.ErrUnbound},
		"other case":               {authn.HumanSubject(issuer, "Alice"), accounts.ErrUnbound},
		"other issuer's alice":     {authn.HumanSubject(otherIssuer, "alice"), accounts.ErrUnbound},
		"other spelling of issuer": {authn.HumanSubject(issuer+"/", "alice"), accounts.ErrUnbound},
		"no sub":                   {authn.HumanSubject(issuer, ""), accounts.ErrMismatch},
		"bare sub":                 {"alice", accounts.ErrMismatch},
		"legacy subject":           {"oidc:alice", accounts.ErrMismatch},
		"service account":          {"serviceaccount:alice", accounts.ErrMismatch},
		"anonymous":                {"", accounts.ErrMismatch},
	} {
		got, err := r.LookupHuman(t.Context(), tt.principal)
		checkRefused(t, name, got, err, tt.want)
	}

	// A later binding changes the answer.
	bob := getOrBind(t, b.pod(t), "bob")
	if got, err := r.LookupHuman(t.Context(), authn.HumanSubject(issuer, "bob")); err != nil || got != bob {
		t.Errorf("bob after binding: got %q, %v, want %q", got, err, bob)
	}
	if bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before+1 {
		t.Error("want one write, the binding of bob")
	}

	// Neither an unconfirmed directory nor one of another issuer is "unbound".
	b.arch.down = true
	for _, iss := range []string{issuer, otherIssuer} {
		got, err := b.pod(t).LookupHuman(t.Context(), authn.HumanSubject(iss, "carol"))
		checkRefused(t, "archive down, "+iss, got, err, accounts.ErrArchiveUnavailable)
	}
	b.arch.down = false
	b.opts.Config.Issuer = otherIssuer
	for _, iss := range []string{issuer, otherIssuer} {
		got, err := b.pod(t).LookupHuman(t.Context(), authn.HumanSubject(iss, "alice"))
		checkRefused(t, "pod of another issuer, "+iss, got, err, accounts.ErrMismatch)
	}
}

func TestGetOrBind(t *testing.T) {
	b := newBucket(t)
	got, err := b.pod(t).GetOrBind(t.Context(), operator, issuer, "alice")
	checkRefused(t, "no directory", got, err, accounts.ErrMissing)
	if read(t, b.st, accounts.Key) != nil {
		t.Error("created a directory")
	}

	r, _ := b.initialized(t)
	alice, bob := getOrBind(t, r, "alice"), getOrBind(t, r, "bob")
	if alice == bob {
		t.Errorf("alice and bob share account %s", alice)
	}

	// An existing binding is returned without a write.
	live, before := read(t, b.st, accounts.Key), events(t, b.st)
	if got := getOrBind(t, b.pod(t), "alice"); got != alice {
		t.Errorf("second call: got %q, want %q", got, alice)
	}
	for name, sub := range map[string]string{"no subject": "", "not UTF-8": "\xff", "long": strings.Repeat("a", accounts.MaxSubjectSize+1)} {
		got, err := r.GetOrBind(t.Context(), operator, issuer, sub)
		checkRefused(t, name, got, err, accounts.ErrIntent)
	}
	got, err = r.GetOrBind(t.Context(), wal.Actor{}, issuer, "carol")
	checkRefused(t, "no actor", got, err, accounts.ErrIntent)
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
		t.Error("wrote something")
	}
}

// Neither another issuer nor another spelling of the configured one reaches a
// binding, and neither does a pod configured for another issuer.
func TestBindingIssuerMismatch(t *testing.T) {
	b := newBucket(t)
	r, _ := b.initialized(t)
	getOrBind(t, r, "alice")
	live, before := read(t, b.st, accounts.Key), events(t, b.st)

	check := func(r *accounts.Repository, iss string) {
		for _, sub := range []string{"alice", "bob"} {
			got, err := r.Lookup(t.Context(), iss, sub)
			checkRefused(t, "Lookup "+iss, got, err, accounts.ErrMismatch)
			got, err = r.GetOrBind(t.Context(), operator, iss, sub)
			checkRefused(t, "GetOrBind "+iss, got, err, accounts.ErrMismatch)
		}
	}
	for _, iss := range []string{"", issuer + "/", "https://IDP.example", "idp.example", "https://other.example"} {
		check(r, iss)
	}
	b.opts.Config.Issuer = "https://other.example"
	check(b.pod(t), "https://other.example")
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
		t.Error("wrote something")
	}
}

// Pods race to bind a few subjects, several pods for each one.
func TestGetOrBindConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pods, subs = 9, 3
		b := newBucket(t)
		b.initialized(t)
		var (
			wg   sync.WaitGroup
			got  [pods]string
			errs [pods]error
		)
		sub := func(pod int) string { return fmt.Sprintf("user%d", pod%subs) }
		for i := range pods {
			r := b.pod(t)
			wg.Go(func() { got[i], errs[i] = r.GetOrBind(t.Context(), operator, issuer, sub(i)) })
		}
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Errorf("pod %d: %v", i, err)
				continue
			}
			if want := b.boundTo(t, sub(i)); got[i] != want {
				t.Errorf("pod %d got %q for %s, want %q", i, got[i], sub(i), want)
			}
		}
		d := load(t, b.pod(t))
		if d.GetGeneration() != subs+1 || subjects(d) != "user0 user1 user2 " {
			t.Errorf("got %v", d)
		}
	})
}

// Another pod wins between the read and the write.
func TestGetOrBindLoses(t *testing.T) {
	for name, tt := range map[string]struct {
		rival, subjects string
	}{
		"same subject":  {"alice", "alice "},
		"other subject": {"bob", "alice bob "},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBucket(t)
			other, _ := b.initialized(t)
			var (
				once sync.Once
				won  string
			)
			b.opts.Store = &interrupted{Store: b.st, before: func() {
				once.Do(func() { won = getOrBind(t, other, tt.rival) })
			}}
			alice := getOrBind(t, b.pod(t), "alice")
			if (alice == won) != (tt.rival == "alice") {
				t.Errorf("got %q, the winner bound %q", alice, won)
			}
			if got := b.boundTo(t, tt.rival); got != won {
				t.Errorf("%s is bound to %q, want %q", tt.rival, got, won)
			}
			if got := b.boundTo(t, "alice"); got != alice {
				t.Errorf("alice is bound to %q, want %q", got, alice)
			}
			if got := subjects(load(t, other)); got != tt.subjects {
				t.Errorf("subjects %q, want %q", got, tt.subjects)
			}
		})
	}
}

func TestGetOrBindReadsSecondWinnerBeforeBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		other, _ := b.initialized(t)
		var winner string
		writes := 0
		b.opts.Store = &interrupted{Store: b.st, before: func() {
			writes++
			switch writes {
			case 1:
				getOrBind(t, other, "bob")
			case 2:
				winner = getOrBind(t, other, "alice")
			default:
				t.Fatal("retried a bound subject")
			}
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		got, err := b.pod(t).GetOrBind(ctx, operator, issuer, "alice")
		if err != nil || got == "" || got != winner {
			t.Fatalf("got %q, %v, want winner %q", got, err, winner)
		}
	})
}

func TestGetOrBindWinnerDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		other, _ := b.initialized(t)
		writes := 0
		b.opts.Store = &interrupted{Store: b.st, before: func() {
			writes++
			if writes > 2 {
				t.Fatal("attempted a stale write after backoff")
			}
			getOrBind(t, other, fmt.Sprintf("rival%d", writes))
		}}
		done := make(chan string, 1)
		go func() {
			time.Sleep(100 * time.Millisecond)
			id, err := other.GetOrBind(t.Context(), operator, issuer, "alice")
			if err != nil {
				t.Errorf("rival: %v", err)
			}
			done <- id
		}()
		got := getOrBind(t, b.pod(t), "alice")
		if winner := <-done; got != winner {
			t.Fatalf("got %q, want %q", got, winner)
		}
	})
}

// A pod that loses every write gives up by itself.
func TestGetOrBindDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		other, _ := b.initialized(t)
		wins := 0
		b.opts.Store = &interrupted{Store: b.st, before: func() {
			wins++
			getOrBind(t, other, fmt.Sprintf("rival%d", wins))
		}}
		start := time.Now()
		got, err := b.pod(t).GetOrBind(t.Context(), operator, issuer, "alice")
		checkRefused(t, "deadline", got, err, context.DeadlineExceeded)
		checkRefused(t, "last write", got, err, accounts.ErrConflict)
		if d := time.Since(start); d > 30*time.Second || wins < 2 {
			t.Errorf("gave up after %v and %d attempts", d, wins)
		}
		got, err = b.pod(t).Lookup(t.Context(), issuer, "alice")
		checkRefused(t, "Lookup", got, err, accounts.ErrUnbound)
	})
}

// failReread makes the next read of the directory fail.
func (b *bucket) failReread() {
	b.st.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(errors.New("reread failed"))})
}

// Every write of the directory below has an unknown outcome at first.
func TestGetOrBindAmbiguous(t *testing.T) {
	t.Run("landed", func(t *testing.T) {
		b := newBucket(t)
		b.initialized(t)
		b.opts.Store = &interrupted{Store: b.st, after: b.failReread}
		if got, want := getOrBind(t, b.pod(t), "alice"), b.boundTo(t, "alice"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if n := events(t, b.st); n != 2 {
			t.Errorf("%d events, want 2", n)
		}
	})

	t.Run("landed and replaced", func(t *testing.T) {
		b := newBucket(t)
		other, _ := b.initialized(t)
		b.opts.Store = &interrupted{Store: b.st, after: func() { getOrBind(t, other, "bob") }}
		if got, want := getOrBind(t, b.pod(t), "alice"), b.boundTo(t, "alice"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if got := subjects(load(t, other)); got != "alice bob " {
			t.Errorf("subjects %q", got)
		}
	})

	// Another write is live, so the lost one can't land and a retry is safe.
	t.Run("lost to another write", func(t *testing.T) {
		b := newBucket(t)
		other, _ := b.initialized(t)
		var once sync.Once
		b.opts.Store = &interrupted{Store: b.st, before: func() {
			once.Do(func() {
				getOrBind(t, other, "bob")
				b.failReread()
			})
		}}
		if got, want := getOrBind(t, b.pod(t), "alice"), b.boundTo(t, "alice"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	// The write may still land, so there is neither an account nor a retry.
	t.Run("not landed", func(t *testing.T) {
		b := newBucket(t)
		r, _ := b.initialized(t)
		b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		got, err := r.GetOrBind(t.Context(), operator, issuer, "alice")
		checkRefused(t, "GetOrBind", got, err, accounts.ErrUnknownOutcome)
		if n := events(t, b.st); n != 2 {
			t.Errorf("%d events, want 2", n)
		}
		getOrBind(t, r, "alice")
	})

	t.Run("landed, then an outage", func(t *testing.T) {
		boom := errors.New("boom")
		b := newBucket(t)
		b.initialized(t)
		b.opts.Store = &interrupted{Store: b.st, after: func() {
			b.st.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 2, Fault: fake.Fail(boom)})
		}}
		r := b.pod(t)
		got, err := r.GetOrBind(t.Context(), operator, issuer, "alice")
		checkRefused(t, "GetOrBind", got, err, accounts.ErrUnknownOutcome)
		checkRefused(t, "outage", got, err, boom)

		// The next call finds the binding and writes nothing.
		if got, want := getOrBind(t, r, "alice"), b.boundTo(t, "alice"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if n := events(t, b.st); n != 2 {
			t.Errorf("%d events, want 2", n)
		}
	})
}

func TestBindingStoreOutage(t *testing.T) {
	boom := errors.New("boom")
	b := newBucket(t)
	r, _ := b.initialized(t)
	getOrBind(t, r, "alice")
	before := events(t, b.st)

	// Not even a binding this pod has seen survives a failed read.
	b.st.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(boom)})
	got, err := r.Lookup(t.Context(), issuer, "alice")
	checkRefused(t, "Lookup", got, err, boom)
	for _, sub := range []string{"alice", "bob"} {
		got, err := r.GetOrBind(t.Context(), operator, issuer, sub)
		checkRefused(t, "GetOrBind "+sub, got, err, boom)
	}
	if n := events(t, b.st); n != before {
		t.Errorf("%d events, want %d", n, before)
	}
}

func TestBindingArchiveOutage(t *testing.T) {
	b := newBucket(t)
	warm, _ := b.initialized(t)
	alice := getOrBind(t, warm, "alice")
	before := events(t, b.st)

	// A pod that confirmed the generation still finds its bindings.
	b.arch.down = true
	if got := getOrBind(t, warm, "alice"); got != alice {
		t.Errorf("warm pod: got %q, want %q", got, alice)
	}
	got, err := warm.GetOrBind(t.Context(), operator, issuer, "bob")
	checkRefused(t, "warm pod, new subject", got, err, accounts.ErrArchiveUnavailable)
	got, err = b.pod(t).GetOrBind(t.Context(), operator, issuer, "alice")
	checkRefused(t, "cold pod", got, err, accounts.ErrArchiveUnavailable)
	if n := events(t, b.st); n != before {
		t.Errorf("%d events, want %d", n, before)
	}

	// The archive fails after the preflight, so the binding lands unconfirmed.
	b.arch.down = false
	b.opts.Store = &interrupted{Store: b.st, before: func() { b.arch.down = true }}
	r := b.pod(t)
	got, err = r.GetOrBind(t.Context(), operator, issuer, "bob")
	checkRefused(t, "unconfirmed", got, err, accounts.ErrArchiveUnavailable)
	b.arch.down = false
	if got, want := getOrBind(t, r, "bob"), b.boundTo(t, "bob"); got != want {
		t.Errorf("after the outage: got %q, want %q", got, want)
	}
	if n := events(t, b.st); n != before+1 {
		t.Errorf("%d events, want %d", n, before+1)
	}
}

// A full directory still serves the subjects it has.
func TestGetOrBindFull(t *testing.T) {
	b := newFullBucket(t)
	r := b.pod(t)
	bindings := load(t, r).GetBindings()
	last := bindings[len(bindings)-1]
	if got := getOrBind(t, r, last.GetSubject()); got != last.GetAccountId() {
		t.Errorf("got %q, want %q", got, last.GetAccountId())
	}
	got, err := r.GetOrBind(t.Context(), operator, issuer, "alice")
	checkRefused(t, "new subject", got, err, accounts.ErrFull)
	if n := events(t, b.st); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}
