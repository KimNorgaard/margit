package wal_test

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var mainBranch = []byte("refs/heads/main")

// entryAt reads the manifest and its newest entry.
func entryAt(t *testing.T, s objectstore.Getter) (*margitv1.Manifest, *margitv1.Entry) {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	es := snap.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, es[len(es)-1])
	if err != nil {
		t.Fatalf("wal.Read: %v", err)
	}
	return snap.Manifest, e
}

func TestCreate(t *testing.T) {
	s := fake.New(nil)
	got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	m, e := entryAt(t, s)
	if !proto.Equal(got.Manifest, m) {
		t.Fatalf("returned %v, stored %v", got.Manifest, m)
	}
	if m.GetSeq() != 1 || string(m.GetDefaultBranch()) != "refs/heads/main" || len(m.GetRefs()) != 0 || len(m.GetEntries()) != 1 || len(m.GetWriterToken()) != 16 {
		t.Fatalf("manifest = %v", m)
	}
	if key := m.GetEntries()[0].GetKey(); !regexp.MustCompile(`^repos/` + repo + `/wal/00000000000000000001-[0-9A-Z]{26}$`).MatchString(key) {
		t.Errorf("entry key = %s", key)
	}
	want := &margitv1.CreateRepository{Org: "acme", Name: "app", DefaultBranch: mainBranch}
	if e.GetSeq() != 1 || e.GetRepoId() != repo || !proto.Equal(e.GetCreateRepository(), want) {
		t.Errorf("entry = %v", e)
	}
}

func TestCreateInvalidBranch(t *testing.T) {
	s := fake.New(nil)
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", []byte("refs/tags/v1"))
	if !errors.Is(err, refname.ErrInvalid) {
		t.Fatalf("got %v, want refname.ErrInvalid", err)
	}
	if got := keys(t, s); len(got) != 0 {
		t.Fatalf("Create wrote %v", got)
	}
}

// A 412 or a lost reply on a manifest write that landed resolves to success.
func TestCreateLanded(t *testing.T) {
	for name, f := range map[string]fake.Fault{
		"lost reply":          fake.DropResponse(),
		"412 after the write": fake.FailAfter(objectstore.ErrPreconditionFailed),
		"5xx after the write": fake.FailAfter(objectstore.ErrUnknownOutcome),
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: f})
			got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if m, _ := entryAt(t, s); !proto.Equal(got.Manifest, m) {
				t.Fatalf("returned %v, stored %v", got.Manifest, m)
			}
		})
	}
}

// A 5xx before the write leaves no manifest, so Create sends the write again.
func TestCreateResends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 3, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if m, _ := entryAt(t, s); m.GetSeq() != 1 {
			t.Fatalf("manifest = %v", m)
		}
	})
}

func TestCreateResendsExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
		if !errors.Is(err, wal.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		if _, err := manifest.Read(t.Context(), s, repo); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("manifest after exhausted resends: %v, want none", err)
		}
	})
}

// Another create with the same ID can't happen with fresh ULIDs, but if it
// did, the second one must not claim the first one's manifest.
func TestCreateConflict(t *testing.T) {
	s := fake.New(nil)
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch); err != nil {
		t.Fatal(err)
	}
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "other", mainBranch)
	if !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if _, e := entryAt(t, s); e.GetCreateRepository().GetName() != "app" {
		t.Fatalf("entry = %v, want the first create", e)
	}
}

// TestCreateRefused checks that a create which finds a forged manifest naming
// a missing entry stops at once, rather than taking it for no manifest.
func TestCreateRefused(t *testing.T) {
	s := fake.New(nil)
	put(t, s, &margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion, WriterToken: []byte("forged"), Seq: 1, DefaultBranch: mainBranch,
		Entries: []*margitv1.ObjectRef{{Key: "repos/" + repo + "/wal/00000000000000000001-01JF0000000000000000000000"}},
	}, objectstore.CreateOnly())
	g, refusals := newGuard(t, s)
	_, err := wal.NewWriter(s, g, signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
	if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, wal.ErrStateRefused) || refusals.Value() != 1 {
		t.Fatalf("got %v with %v refusals, want one refusal and ErrUnknownOutcome", err, refusals.Value())
	}
}

func TestCreateUploadFails(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/wal/*", Fault: fake.DropResponse()})
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
	if err == nil || errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("got %v, want a definite error", err)
	}
	if _, err := manifest.Read(t.Context(), s, repo); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("manifest after a failed upload: %v, want none", err)
	}
}

// setupDev is setup with refs/heads/dev added at seq 2.
func setupDev(t *testing.T, s *fake.Store) manifest.Snapshot {
	t.Helper()
	snap, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, setup(t, s),
		[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), NewOid: oidB}, {Ref: []byte("refs/tags/v1"), NewOid: oidC}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestSetDefaultBranch(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
	if err != nil {
		t.Fatalf("SetDefaultBranch: %v", err)
	}
	m, e := entryAt(t, s)
	if !proto.Equal(got.Manifest, m) {
		t.Fatalf("returned %v, stored %v", got.Manifest, m)
	}
	if m.GetSeq() != 3 || string(m.GetDefaultBranch()) != "refs/heads/dev" {
		t.Fatalf("manifest = %v, want seq 3 and default dev", m)
	}
	if len(m.GetRefs()) != len(snap.Manifest.GetRefs()) || len(m.GetEntries()) != len(snap.Manifest.GetEntries())+1 {
		t.Fatalf("refs or entries changed: %v", m)
	}
	want := &margitv1.SetDefaultBranch{Old: mainBranch, New: []byte("refs/heads/dev")}
	if e.GetSeq() != 3 || !proto.Equal(e.GetSetDefaultBranch(), want) {
		t.Errorf("entry = %v", e)
	}
}

func TestSetDefaultBranchRefused(t *testing.T) {
	tests := map[string]struct {
		branch string
		want   error
	}{
		"missing branch": {"refs/heads/gone", wal.ErrStale},
		"tag":            {"refs/tags/v1", refname.ErrInvalid},
		"invalid name":   {"refs/heads/a..b", refname.ErrInvalid},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setupDev(t, s)
			before := keys(t, s)
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte(tt.branch))
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if after := keys(t, s); len(after) != len(before) {
				t.Fatalf("SetDefaultBranch wrote %v", after)
			}
		})
	}
}

func TestSetDefaultBranchUnchanged(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	before := keys(t, s)
	got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, mainBranch)
	if err != nil {
		t.Fatalf("SetDefaultBranch: %v", err)
	}
	if got.Version != snap.Version {
		t.Fatalf("returned version %q, want the snapshot's %q", got.Version, snap.Version)
	}
	if after := keys(t, s); len(after) != len(before) {
		t.Fatalf("SetDefaultBranch wrote %v", after)
	}
}

func TestSetDefaultBranchLanded(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev")); err != nil {
		t.Fatalf("SetDefaultBranch: %v", err)
	}
	if m, _ := entryAt(t, s); string(m.GetDefaultBranch()) != "refs/heads/dev" {
		t.Fatalf("manifest = %v", m)
	}
}

// The change is checked against the snapshot, so a push that lands first,
// such as one that deletes the branch, makes it fail.
func TestSetDefaultBranchConflict(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap,
		[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), OldOid: oidB}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
	if !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if m, _ := entryAt(t, s); string(m.GetDefaultBranch()) != "refs/heads/main" {
		t.Fatalf("default branch = %s", m.GetDefaultBranch())
	}
}

// A snapshot without a version would make the manifest write create-only, so
// only Create may pass one.
func TestSnapshotWithoutVersion(t *testing.T) {
	for name, call := range map[string]func(w *wal.Writer, snap manifest.Snapshot) error{
		"Push": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
			return err
		},
		"SetDefaultBranch": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
			return err
		},
		"SetVisibility": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, public)
			return err
		},
		"SetRefPolicy": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setupDev(t, s)
			snap.Version = ""
			before := keys(t, s)
			if err := call(wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock), snap); !errors.Is(err, objectstore.ErrInvalidCondition) {
				t.Fatalf("got %v, want ErrInvalidCondition", err)
			}
			if after := keys(t, s); len(after) != len(before) {
				t.Fatalf("wrote %v", after)
			}
		})
	}
}

// An invalid next manifest is refused before the entry upload, so it leaves no
// orphan entry.
func TestAdminInvalidManifest(t *testing.T) {
	for name, call := range map[string]func(w *wal.Writer, snap manifest.Snapshot) error{
		"SetDefaultBranch": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
			return err
		},
		"SetVisibility": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, public)
			return err
		},
		"SetRefPolicy": func(w *wal.Writer, snap manifest.Snapshot) error {
			_, err := w.SetRefPolicy(t.Context(), wal.Actor{}, repo, snap, "", nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setupDev(t, s)
			snap.Manifest.GetRefs()[2].Oid = "not an oid"
			before := keys(t, s)
			if err := call(wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock), snap); !errors.Is(err, manifest.ErrRefs) {
				t.Fatalf("got %v, want ErrRefs", err)
			}
			if after := keys(t, s); len(after) != len(before) {
				t.Fatalf("wrote %v", after)
			}
		})
	}
}

// Only a create treats a missing manifest as a write that didn't land. A push
// that finds none can't tell what happened.
func TestPushManifestMissing(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, "01JF0000000000000000000001", snap, move(oidA, oidB), nil, nil)
	if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("got %v, want ErrUnknownOutcome wrapping ErrNotFound", err)
	}
}

const (
	private = margitv1.Visibility_VISIBILITY_PRIVATE
	public  = margitv1.Visibility_VISIBILITY_PUBLIC
)

func TestSetVisibility(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	for i, tt := range []struct{ old, next margitv1.Visibility }{
		{private, public},
		{public, private},
	} {
		got, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, tt.next)
		if err != nil {
			t.Fatalf("SetVisibility(%v): %v", tt.next, err)
		}
		m, e := entryAt(t, s)
		if !proto.Equal(got.Manifest, m) {
			t.Fatalf("returned %v, stored %v", got.Manifest, m)
		}
		seq := snap.Manifest.GetSeq() + 1
		if m.GetSeq() != seq || m.GetVisibility() != tt.next || len(m.GetRefs()) != len(snap.Manifest.GetRefs()) {
			t.Fatalf("change %d: manifest = %v", i, m)
		}
		want := &margitv1.SetVisibility{Old: tt.old, New: tt.next}
		if e.GetSeq() != seq || !proto.Equal(e.GetSetVisibility(), want) {
			t.Errorf("change %d: entry = %v, want %v", i, e, want)
		}
		snap = got
	}
}

func TestSetVisibilityRefused(t *testing.T) {
	for _, v := range []margitv1.Visibility{margitv1.Visibility_VISIBILITY_UNSPECIFIED, 3} {
		s := fake.New(nil)
		snap := setupDev(t, s)
		before := keys(t, s)
		if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetVisibility(t.Context(), wal.Actor{}, repo, snap, v); !errors.Is(err, manifest.ErrVisibility) {
			t.Fatalf("SetVisibility(%d) = %v, want ErrVisibility", v, err)
		}
		if after := keys(t, s); len(after) != len(before) {
			t.Fatalf("SetVisibility(%d) wrote %v", v, after)
		}
	}
}

// An unset visibility is private, but one a later release wrote differs from
// both private and public.
func TestSetVisibilityUnchanged(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	before := keys(t, s)
	got, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, private)
	if err != nil {
		t.Fatalf("SetVisibility: %v", err)
	}
	if got.Version != snap.Version || len(keys(t, s)) != len(before) {
		t.Fatal("setting private on an unset visibility wrote")
	}

	unknown := manifest.Snapshot{Manifest: proto.CloneOf(snap.Manifest), Version: snap.Version}
	unknown.Manifest.Visibility = 3
	if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, unknown, private); err != nil {
		t.Fatalf("SetVisibility over an unknown value: %v", err)
	}
	m, e := entryAt(t, s)
	if m.GetVisibility() != private || e.GetSetVisibility().GetOld() != 3 {
		t.Errorf("manifest %v, entry %v", m, e)
	}
}

func TestSetVisibilityLanded(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetVisibility(t.Context(), wal.Actor{}, repo, snap, public); err != nil {
		t.Fatalf("SetVisibility: %v", err)
	}
	if m, _ := entryAt(t, s); m.GetVisibility() != public {
		t.Fatalf("manifest = %v", m)
	}
}

func TestSetVisibilityConflict(t *testing.T) {
	s := fake.New(nil)
	snap := setupDev(t, s)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	if _, err := w.SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, public); !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("got %v, want ErrConflict", err)
	}
	if m, _ := entryAt(t, s); m.GetVisibility() == public {
		t.Fatal("visibility changed")
	}
}

func TestActor(t *testing.T) {
	a := wal.Actor{Subject: "oidc-key:alice", TokenID: "01JF0000000000000000000002", RequestID: "01JF0000000000000000000003", AccountID: "01JF0000000000000000000004"}
	tests := map[string]func(*wal.Writer, *fake.Store) error{
		"create": func(w *wal.Writer, _ *fake.Store) error {
			_, err := w.Create(t.Context(), a, repo, "acme", "app", mainBranch)
			return err
		},
		"push": func(w *wal.Writer, s *fake.Store) error {
			_, err := w.Push(t.Context(), a, repo, setup(t, s), move(oidA, oidB), nil, nil)
			return err
		},
		"default branch": func(w *wal.Writer, s *fake.Store) error {
			_, err := w.SetDefaultBranch(t.Context(), a, repo, setupDev(t, s), []byte("refs/heads/dev"))
			return err
		},
		"visibility": func(w *wal.Writer, s *fake.Store) error {
			_, err := w.SetVisibility(t.Context(), a, repo, setup(t, s), public)
			return err
		},
		"ref policy": func(w *wal.Writer, s *fake.Store) error {
			_, err := w.SetRefPolicy(t.Context(), a, repo, setup(t, s), "", nil)
			return err
		},
	}
	for name, commit := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			if err := commit(wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock), s); err != nil {
				t.Fatal(err)
			}
			_, e := entryAt(t, s)
			if e.GetActor() != a.Subject || e.GetActorTokenId() != a.TokenID || e.GetRequestId() != a.RequestID || e.GetActorAccountId() != a.AccountID {
				t.Errorf("entry = %v, want the actor %+v", e, a)
			}
		})
	}
}
