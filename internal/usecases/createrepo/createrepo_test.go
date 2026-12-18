package createrepo_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var errCrash = errors.New("crash")

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
}

func writer(t *testing.T, s store) *wal.Writer {
	t.Helper()
	return wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
}

// withOrg returns a fake store that holds the organization acme.
func withOrg(t *testing.T) *fake.Store {
	t.Helper()
	s := fake.New(nil)
	if _, err := createorg.Create(t.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	return s
}

// keys lists every key under prefix.
func keys(t *testing.T, s store, prefix string) []string {
	t.Helper()
	var ks []string
	for e, err := range s.List(t.Context(), prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		ks = append(ks, e.Key)
	}
	return ks
}

// lookup resolves acme/app as a reader would. It returns nil when the name
// isn't claimed, and fails the test unless a claimed name resolves to a
// manifest whose entries verify.
func lookup(t *testing.T, s store) *margitv1.Manifest {
	t.Helper()
	c, err := names.Read(t.Context(), s, "acme", "app")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("names.Read: %v", err)
	}
	snap, err := manifest.Read(t.Context(), s, c.GetRepoId())
	if err != nil {
		t.Fatalf("name resolves to no manifest: %v", err)
	}
	for _, ref := range snap.Manifest.GetEntries() {
		if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(nil)), c.GetRepoId(), ref); err != nil {
			t.Fatalf("wal.Read: %v", err)
		}
	}
	return snap.Manifest
}

func TestCreate(t *testing.T) {
	s := withOrg(t)
	id, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	c, err := names.Read(t.Context(), s, "acme", "app")
	if err != nil || c.GetRepoId() != id {
		t.Fatalf("claim = %v (%v), want repository %s", c, err, id)
	}
	m := lookup(t, s)
	if string(m.GetDefaultBranch()) != "refs/heads/main" {
		t.Fatalf("default branch = %q", m.GetDefaultBranch())
	}
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(nil)), id, m.GetEntries()[0])
	if err != nil {
		t.Fatal(err)
	}
	want := &margitv1.CreateRepository{Org: "acme", Name: "app", DefaultBranch: []byte("refs/heads/main")}
	if !proto.Equal(e.GetCreateRepository(), want) {
		t.Fatalf("entry = %v", e)
	}
}

func TestCreateBranch(t *testing.T) {
	s := withOrg(t)
	if _, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", []byte("refs/heads/trunk")); err != nil {
		t.Fatal(err)
	}
	if b := lookup(t, s).GetDefaultBranch(); string(b) != "refs/heads/trunk" {
		t.Fatalf("default branch = %q", b)
	}
}

func TestCreateRefused(t *testing.T) {
	tests := map[string]struct {
		org, repo string
		branch    []byte
		want      error
	}{
		"organization name": {"Acme", "app", nil, names.ErrName},
		// The organization is missing too, so these fail before any read.
		"repository name": {"other", "app.git", nil, names.ErrName},
		"branch":          {"other", "app", []byte("refs/tags/v1"), refname.ErrInvalid},
		"no organization": {"other", "app", nil, createrepo.ErrNoOrg},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := withOrg(t)
			if _, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, tt.org, tt.repo, tt.branch); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if ks := append(keys(t, s, "repos/"), keys(t, s, "names/")...); len(ks) != 0 {
				t.Fatalf("Create wrote %v", ks)
			}
		})
	}
}

func TestCreateExists(t *testing.T) {
	s := withOrg(t)
	id, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatal(err)
	}
	before := keys(t, s, "")
	if _, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil); !errors.Is(err, createrepo.ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
	if after := keys(t, s, ""); !slices.Equal(before, after) {
		t.Fatalf("second Create wrote %v", after)
	}
	if c, err := names.Read(t.Context(), s, "acme", "app"); err != nil || c.GetRepoId() != id {
		t.Fatalf("claim = %v (%v), want repository %s", c, err, id)
	}
}

// The claim landed but its reply was lost, and the first read-back fails, so
// the next read-back finds this create's own ID.
func TestCreateLostReply(t *testing.T) {
	s := withOrg(t)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "names/*/*", Times: 1, Fault: fake.DropResponse()})
	// Skip the existence check before the writes.
	s.Add(fake.Rule{Op: fake.OpGet, Key: "names/*/*", Skip: 1, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	id, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if c, err := names.Read(t.Context(), s, "acme", "app"); err != nil || c.GetRepoId() != id {
		t.Fatalf("claim = %v (%v), want repository %s", c, err, id)
	}
}

func TestCreateUnknownOutcome(t *testing.T) {
	s := withOrg(t)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "names/*/*", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if _, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil); !errors.Is(err, createrepo.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}

// TestCreateDeadline checks, on fake time, that the claim and its read-backs
// give up one minute after they start, though the caller allows an hour.
func TestCreateDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := withOrg(t)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "names/*/*", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		// Skip the existence check before the writes.
		s.Add(fake.Rule{Op: fake.OpGet, Key: "names/*/*", Skip: 1, Fault: fake.Delay(time.Hour)})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		start := time.Now()
		if _, err := createrepo.Create(ctx, s, writer(t, s), wal.Actor{}, "acme", "app", nil); !errors.Is(err, createrepo.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		if d := time.Since(start); d != time.Minute {
			t.Fatalf("took %v, want 1m", d)
		}
	})
}

// Failures before the claim mean the name was never claimed, even when the
// manifest's own outcome is unknown.
func TestCreateFailsBeforeClaim(t *testing.T) {
	for name, r := range map[string]fake.Rule{
		"organization":    {Op: fake.OpGet, Key: "orgs/*/org", Fault: fake.Fail(errCrash)},
		"existence check": {Op: fake.OpGet, Key: "names/*/*", Fault: fake.Fail(errCrash)},
		"entry":           {Op: fake.OpPut, Key: "repos/*/wal/*", Fault: fake.Fail(errCrash)},
		"entry outcome":   {Op: fake.OpPut, Key: "repos/*/wal/*", Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
		"manifest":        {Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
	} {
		t.Run(name, func(t *testing.T) {
			s := withOrg(t)
			s.Add(r)
			_, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil)
			if err == nil || errors.Is(err, createrepo.ErrUnknownOutcome) || errors.Is(err, wal.ErrUnknownOutcome) || errors.Is(err, objectstore.ErrUnknownOutcome) {
				t.Fatalf("got %v, want a definite error", err)
			}
			if errors.Is(err, createrepo.ErrNoOrg) || errors.Is(err, createrepo.ErrExists) {
				t.Fatalf("a store error reads as an answer: %v", err)
			}
			if ks := keys(t, s, "names/"); len(ks) != 0 {
				t.Fatalf("Create claimed %v", ks)
			}
		})
	}
}

// A crash at any point leaves either no repository or one that resolves to a
// manifest whose entry verifies.
func TestCreateCrash(t *testing.T) {
	tests := map[string]struct {
		rule   fake.Rule
		exists bool
	}{
		"after the entry":    {fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(errCrash)}, false},
		"after the manifest": {fake.Rule{Op: fake.OpPut, Key: "names/*/*", Fault: fake.Fail(errCrash)}, false},
		"after the claim":    {fake.Rule{Op: fake.OpPut, Key: "names/*/*", Fault: fake.FailAfter(errCrash)}, true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := withOrg(t)
			s.Add(tt.rule)
			if _, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil); !errors.Is(err, errCrash) {
				t.Fatalf("got %v, want the crash", err)
			}
			if got := lookup(t, s) != nil; got != tt.exists {
				t.Fatalf("repository exists = %v, want %v", got, tt.exists)
			}
			if !tt.exists && len(keys(t, s, "repos/")) == 0 {
				t.Fatal("no unnamed repos/<id>/ left behind, so the crash came too early")
			}
		})
	}
}

// Concurrent creates of one name, some with lost claim replies, produce one
// success, and the claim names the winner.
func TestCreateConcurrent(t *testing.T) {
	s := withOrg(t)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "names/*/*", Times: 3, Fault: fake.DropResponse()})
	ids := concurrentCreates(t, s, 8)
	if len(ids) != 1 {
		t.Fatalf("%d creates succeeded, want 1", len(ids))
	}
	if lookup(t, s) == nil {
		t.Fatal("no repository")
	}
	if c, err := names.Read(t.Context(), s, "acme", "app"); err != nil || c.GetRepoId() != ids[0] {
		t.Fatalf("claim = %v (%v), want winner %s", c, err, ids[0])
	}
}

// concurrentCreates runs n creates of acme/app with their own writers and
// returns the IDs of those that succeeded. Every other create must return
// ErrExists or ErrUnknownOutcome.
func concurrentCreates(t *testing.T, s store, n int) []string {
	t.Helper()
	var (
		mu  sync.Mutex
		ids []string
		wg  sync.WaitGroup
	)
	for range n {
		wg.Go(func() {
			id, err := createrepo.Create(t.Context(), s, writer(t, s), wal.Actor{}, "acme", "app", nil)
			switch {
			case err == nil:
				mu.Lock()
				ids = append(ids, id)
				mu.Unlock()
			case errors.Is(err, createrepo.ErrExists), errors.Is(err, createrepo.ErrUnknownOutcome):
			default:
				t.Errorf("Create: %v", err)
			}
		})
	}
	wg.Wait()
	return ids
}

// TestCreateCommitDelay checks that Create sends no name claim once
// MaxCommitDelay has passed since it started. The clock moves step on each
// reading, and Create, the writer's start and the writer's check read it
// before the claim.
func TestCreateCommitDelay(t *testing.T) {
	for _, tc := range []struct {
		step     time.Duration
		manifest bool
		claim    bool
	}{
		{wal.MaxCommitDelay / 4, true, true},
		{wal.MaxCommitDelay / 2, true, false},
		{wal.MaxCommitDelay, false, false},
	} {
		s := withOrg(t)
		now := time.Now()
		w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), func() time.Time {
			t := now
			now = now.Add(tc.step)
			return t
		})
		_, err := createrepo.Create(t.Context(), s, w, wal.Actor{}, "acme", "app", nil)
		if tc.claim != (err == nil) || !tc.claim && !errors.Is(err, wal.ErrCommitDelay) {
			t.Fatalf("step %v: Create = %v", tc.step, err)
		}
		if got := len(keys(t, s, "names/")) == 1; got != tc.claim {
			t.Fatalf("step %v: claim written %v, want %v", tc.step, got, tc.claim)
		}
		if got := slices.ContainsFunc(keys(t, s, "repos/"), func(k string) bool { return strings.HasSuffix(k, "/manifest") }); got != tc.manifest {
			t.Fatalf("step %v: manifest written %v, want %v", tc.step, got, tc.manifest)
		}
	}
}

// TestCreateClaimBound checks that the claim's deadline ends at
// MaxCommitDelay, so a claim send or resend that stalls past it doesn't land.
// The clock jumps to 300ms before the bound once the manifest exists.
func TestCreateClaimBound(t *testing.T) {
	for name, rules := range map[string][]fake.Rule{
		"send": {{Op: fake.OpPut, Key: "names/*/*", Fault: fake.Delay(2 * time.Second)}},
		"resend": {
			{Op: fake.OpPut, Key: "names/*/*", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
			// Skip the existence check, and stall the read-back before the resend.
			{Op: fake.OpGet, Key: "names/*/*", Skip: 1, Times: 1, Fault: fake.Delay(2 * time.Second)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := withOrg(t)
			for _, r := range rules {
				s.Add(r)
			}
			start := time.Now()
			w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), func() time.Time {
				if slices.ContainsFunc(keys(t, s, "repos/"), func(k string) bool { return strings.HasSuffix(k, "/manifest") }) {
					return start.Add(wal.MaxCommitDelay - 300*time.Millisecond)
				}
				return start
			})
			if _, err := createrepo.Create(t.Context(), s, w, wal.Actor{}, "acme", "app", nil); !errors.Is(err, createrepo.ErrUnknownOutcome) {
				t.Fatalf("got %v, want ErrUnknownOutcome", err)
			}
			if ks := keys(t, s, "names/"); len(ks) != 0 {
				t.Fatalf("claim landed after the bound: %v", ks)
			}
		})
	}
}

// TestCreateCommitDelayWallClock checks that Create sends no name claim once
// MaxCommitDelay has passed on the wall clock while the monotonic clock stood
// still, as it does while a VM is suspended.
func TestCreateCommitDelayWallClock(t *testing.T) {
	s := withOrg(t)
	start := time.Now()
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), func() time.Time {
		if slices.ContainsFunc(keys(t, s, "repos/"), func(k string) bool { return strings.HasSuffix(k, "/manifest") }) {
			return clocktest.Suspend(start, wal.MaxCommitDelay)
		}
		return start
	})
	if _, err := createrepo.Create(t.Context(), s, w, wal.Actor{}, "acme", "app", nil); !errors.Is(err, wal.ErrCommitDelay) {
		t.Fatalf("got %v, want ErrCommitDelay", err)
	}
	if ks := keys(t, s, "names/"); len(ks) != 0 {
		t.Fatalf("Create claimed %v", ks)
	}
}
