package setvisibility_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/usecases/setvisibility"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const public = margitv1.Visibility_VISIBILITY_PUBLIC

// newRepo creates acme/app and returns the store, a writer and the repository
// ID.
func newRepo(t *testing.T) (*fake.Store, *wal.Writer, string) {
	t.Helper()
	s := fake.New(nil)
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	if _, err := createorg.Create(t.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	id, err := createrepo.Create(t.Context(), s, w, wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, w, id
}

func keys(t *testing.T, s *fake.Store) []string {
	t.Helper()
	var ks []string
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		ks = append(ks, e.Key)
	}
	return ks
}

func TestSet(t *testing.T) {
	s, w, id := newRepo(t)
	got, err := setvisibility.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", public)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	snap, err := manifest.Read(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != snap.Version || got.Manifest.GetVisibility() != public {
		t.Errorf("Set returned version %v, visibility %v, want %v, %v", got.Version, got.Manifest.GetVisibility(), snap.Version, public)
	}
	if v := snap.Manifest.GetVisibility(); v != public {
		t.Fatalf("visibility = %v", v)
	}
	es := snap.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(nil)), id, es[len(es)-1])
	if err != nil {
		t.Fatal(err)
	}
	if sv := e.GetSetVisibility(); sv.GetOld() != margitv1.Visibility_VISIBILITY_PRIVATE || sv.GetNew() != public {
		t.Fatalf("entry = %v", e)
	}
}

func TestSetRefused(t *testing.T) {
	tests := map[string]struct {
		org, repo string
		v         margitv1.Visibility
		want      error
	}{
		// The repository is missing too, so this fails before any read.
		"unspecified":   {"acme", "other", margitv1.Visibility_VISIBILITY_UNSPECIFIED, manifest.ErrVisibility},
		"unknown":       {"acme", "app", 3, manifest.ErrVisibility},
		"no repository": {"acme", "other", public, objectstore.ErrNotFound},
		"no org":        {"other", "app", public, objectstore.ErrNotFound},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, w, _ := newRepo(t)
			before := keys(t, s)
			if _, err := setvisibility.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, tt.org, tt.repo, tt.v); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if after := keys(t, s); !slices.Equal(before, after) {
				t.Fatalf("Set wrote %v", after)
			}
		})
	}
}

func TestSetUnchanged(t *testing.T) {
	s, w, id := newRepo(t)
	before := keys(t, s)
	got, err := setvisibility.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", margitv1.Visibility_VISIBILITY_PRIVATE)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if snap, err := manifest.Read(t.Context(), s, id); err != nil || got.Version != snap.Version {
		t.Errorf("Set returned version %v, stored %v, %v", got.Version, snap.Version, err)
	}
	if after := keys(t, s); !slices.Equal(before, after) {
		t.Fatalf("Set wrote %v", after)
	}
}

func TestSetManifestUnreadable(t *testing.T) {
	s, w, _ := newRepo(t)
	errRead := errors.New("read failed")
	s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errRead)})
	if _, err := setvisibility.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", public); !errors.Is(err, errRead) {
		t.Fatalf("got %v, want the read error", err)
	}
}

// TestForged checks that Set signs no entry on top of a manifest whose refs
// differ from the state its head entry signs.
func TestForged(t *testing.T) {
	s, w, id := newRepo(t)
	snap, err := manifest.Read(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	m := proto.CloneOf(snap.Manifest)
	m.WriterToken = []byte("forged")
	m.Refs = slices.Insert(m.GetRefs(), 0, &margitv1.Ref{Name: []byte("refs/heads/evil"), Oid: "2222222222222222222222222222222222222222"})
	b, err := manifest.Encode(id, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key(id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	before := keys(t, s)
	if _, err := setvisibility.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", public); !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("got %v, want ErrStateRefused", err)
	}
	if after := keys(t, s); !slices.Equal(after, before) {
		t.Fatalf("keys %q, want %q", after, before)
	}
}

// A caller that gets no error believes that the visibility changed.
func TestSetWriteFails(t *testing.T) {
	s, w, id := newRepo(t)
	g := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	errWrite := errors.New("write failed")
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/wal/*", Fault: fake.Fail(errWrite)})
	if _, err := setvisibility.Set(t.Context(), s, g, w, wal.Actor{}, "acme", "app", public); !errors.Is(err, errWrite) {
		t.Errorf("got %v, want the write error", err)
	}
	if snap, err := manifest.Read(t.Context(), s, id); err != nil || snap.Manifest.GetVisibility() == public {
		t.Errorf("visibility %v after a failed write, %v", snap.Manifest.GetVisibility(), err)
	}
}
