package accounts_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The accounts in the directories that suspensions returns.
var (
	aliceAccount = id(10)
	bobAccount   = id(11)
	carolAccount = id(12)
)

// wantActive fails t unless c finds exactly want active among ids.
func wantActive(t *testing.T, name string, c *accounts.CredentialChecker, ids, want []string) {
	t.Helper()
	if got, err := c.Active(t.Context(), ids); err != nil || !slices.Equal(got, want) {
		t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
	}
}

// wantNoState fails t unless c fails with want and returns no accounts.
func wantNoState(t *testing.T, name string, c *accounts.CredentialChecker, want error) {
	t.Helper()
	if got, err := c.Active(t.Context(), []string{aliceAccount, carolAccount}); got != nil || !errors.Is(err, want) {
		t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
	}
}

func TestActive(t *testing.T) {
	live := &liveV2{d: suspensions(t, 5, true)}
	before := proto.CloneOf(live.d)
	c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)

	// The largest batch, with the accounts at its end.
	batch := make([]string, 0, 101)
	for i := range 97 {
		batch = append(batch, id(1000+i))
	}
	batch = append(batch, carolAccount, aliceAccount, bobAccount)

	if got, err := c.Active(t.Context(), append(slices.Clone(batch), id(2000))); got != nil || !errors.Is(err, accounts.ErrTooManyIDs) {
		t.Errorf("101 IDs: got %v, %v, want ErrTooManyIDs", got, err)
	}
	if n := live.loads.Load(); n != 0 {
		t.Errorf("%d reads for a refused batch, want 0", n)
	}

	// Bob was reactivated, and carol was never suspended.
	for name, tt := range map[string]struct{ ids, want []string }{
		"none":              {nil, nil},
		"never suspended":   {[]string{carolAccount}, []string{carolAccount}},
		"reactivated":       {[]string{bobAccount}, []string{bobAccount}},
		"suspended":         {[]string{aliceAccount}, nil},
		"unknown":           {[]string{id(99)}, nil},
		"subject, not ID":   {[]string{"carol", ""}, nil},
		"event, not ID":     {[]string{id(22)}, nil},
		"order of the call": {[]string{carolAccount, id(99), aliceAccount, bobAccount}, []string{carolAccount, bobAccount}},
		"100 IDs":           {batch, []string{carolAccount, bobAccount}},
	} {
		ids := slices.Clone(tt.ids)
		wantActive(t, name, c, ids, tt.want)
		if !slices.Equal(ids, tt.ids) {
			t.Errorf("%s: changed the caller's IDs to %v", name, ids)
		}
	}

	// Credential checks and account states share the copy.
	wantAccepts(t, "credential check", c, false)
	if n := live.loads.Load(); n != 1 {
		t.Errorf("%d reads, want 1", n)
	}
	if !proto.Equal(live.d, before) {
		t.Error("changed the directory")
	}
}

// A suspension counts once the copy is 10 seconds old, on either clock.
func TestActiveExpiry(t *testing.T) {
	start := time.Now()
	ids := []string{aliceAccount, carolAccount}
	for name, at := range map[string]func(age time.Duration) time.Time{
		"monotonic clock only": func(age time.Duration) time.Time { return clocktest.Suspend(start.Add(age), -age) },
		"wall clock only":      func(age time.Duration) time.Time { return clocktest.Suspend(start, age) },
	} {
		var age time.Duration
		live := &liveV2{d: suspensions(t, 5, false)}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at(age) })
		wantActive(t, name+", first read", c, ids, ids)

		live.d = suspensions(t, 6, true)
		age = maxAge - time.Second
		wantActive(t, name+", within the bound", c, ids, ids)
		age = maxAge
		wantActive(t, name+", at the bound", c, ids, []string{carolAccount})
		if n := live.loads.Load(); n != 2 {
			t.Errorf("%s: %d reads, want 2", name, n)
		}
	}
}

// Once the copy is too old, a failed read gives an error and never a shorter
// list or the old answer.
func TestActiveFailedRead(t *testing.T) {
	errRead := errors.New("read failed")
	v1 := directory(resign)
	v1.Generation = 7
	for name, tt := range map[string]struct {
		d         *margitv1.AccountDirectory
		err, want error
	}{
		"read fails":   {nil, errRead, errRead},
		"no directory": {nil, nil, accounts.ErrSchemaVersion},
		"version 1":    {v1, nil, accounts.ErrSchemaVersion},
	} {
		start := time.Now()
		at := start
		live := &liveV2{d: suspensions(t, 6, false)}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, func() time.Time { return at })
		wantActive(t, name+", before", c, []string{aliceAccount}, []string{aliceAccount})

		live.d, live.err = tt.d, tt.err
		at = start.Add(maxAge)
		wantNoState(t, name, c, tt.want)

		live.d, live.err = suspensions(t, 7, true), nil
		wantActive(t, name+", next read", c, []string{aliceAccount, bobAccount}, []string{bobAccount})
	}
}

func TestActiveSlowRead(t *testing.T) {
	d := suspensions(t, 5, false)
	synctest.Test(t, func(t *testing.T) {
		live := &liveV2{d: d, delay: maxAge + time.Second}
		c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)

		request, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if got, err := c.Active(request, []string{carolAccount}); got != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("request that gives up: got %v, %v, want DeadlineExceeded", got, err)
		}
		wantNoState(t, "read over the bound", c, accounts.ErrStale)
		if n := live.loads.Load(); n != 1 {
			t.Errorf("%d reads, want 1", n)
		}

		// Let the slow read end inside the bubble.
		time.Sleep(maxAge)
	})
}

// The archive's permanent refusal ends the use of a copy that is still recent.
func TestActiveRefusedArchive(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	live := &liveV2{d: suspensions(t, 5, false)}
	c := accounts.NewTestCredentialChecker(r, live.load, time.Now)
	wantActive(t, "before", c, []string{carolAccount}, []string{carolAccount})

	deleteRecord(t, b, 1)
	_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
	checkRejected(t, "Replace", err, objectstore.ErrNotFound)
	wantNoState(t, "cached copy", c, accounts.ErrArchive)
}

func TestAllActive(t *testing.T) {
	b, _ := stateBuckets(t)
	s, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !s.AllActive([]string{bobAccount, bobAccount}) {
		t.Error("two keys of the same active account")
	}
	for _, ids := range [][]string{nil, {bobAccount, aliceAccount}, {id(99)}, slices.Repeat([]string{bobAccount}, 101)} {
		if s.AllActive(ids) {
			t.Errorf("accepted %v", ids)
		}
	}
	r, start := newBucket(t).initialized(t)
	old, err := r.Replace(t.Context(), operator, start, bindTo("bob"))
	if err != nil {
		t.Fatal(err)
	}
	if old.AllActive([]string{old.Directory().GetBindings()[0].GetAccountId()}) {
		t.Error("accepted a directory without suspension state")
	}
}
