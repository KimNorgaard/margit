package setdefaultbranch_test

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
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/usecases/setdefaultbranch"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const oid = "1111111111111111111111111111111111111111"

// newRepo creates acme/app with the branches main and trunk, and returns the
// store, a writer and the repository ID.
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
	snap, err := manifest.Read(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Push(t.Context(), wal.Actor{}, id, snap, []*margitv1.RefUpdate{
		{Ref: []byte("refs/heads/main"), NewOid: oid},
		{Ref: []byte("refs/heads/trunk"), NewOid: oid},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	return s, w, id
}

// keys lists every key in the store.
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
	got, err := setdefaultbranch.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", []byte("refs/heads/trunk"))
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	snap, err := manifest.Read(t.Context(), s, id)
	if err != nil {
		t.Fatal(err)
	}
	if b := got.Manifest.GetDefaultBranch(); got.Version != snap.Version || string(b) != "refs/heads/trunk" {
		t.Errorf("Set returned version %v, branch %q, want %v, refs/heads/trunk", got.Version, b, snap.Version)
	}
	if b := snap.Manifest.GetDefaultBranch(); string(b) != "refs/heads/trunk" {
		t.Fatalf("default branch = %q", b)
	}
	es := snap.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(nil)), id, es[len(es)-1])
	if err != nil {
		t.Fatal(err)
	}
	if sb := e.GetSetDefaultBranch(); string(sb.GetOld()) != "refs/heads/main" || string(sb.GetNew()) != "refs/heads/trunk" {
		t.Fatalf("entry = %v", e)
	}
}

func TestSetRefused(t *testing.T) {
	tests := map[string]struct {
		org, repo string
		branch    string
		want      error
	}{
		// The repository is missing too, so this fails before any read.
		"invalid branch": {"acme", "other", "refs/tags/v1", refname.ErrInvalid},
		"missing branch": {"acme", "app", "refs/heads/dev", wal.ErrStale},
		"no repository":  {"acme", "other", "refs/heads/trunk", objectstore.ErrNotFound},
		"no org":         {"other", "app", "refs/heads/trunk", objectstore.ErrNotFound},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, w, _ := newRepo(t)
			before := keys(t, s)
			if _, err := setdefaultbranch.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, tt.org, tt.repo, []byte(tt.branch)); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if after := keys(t, s); !slices.Equal(before, after) {
				t.Fatalf("Set wrote %v", after)
			}
		})
	}
}

func TestSetClaimUnreadable(t *testing.T) {
	s, w, _ := newRepo(t)
	errRead := errors.New("read failed")
	s.Add(fake.Rule{Op: fake.OpGet, Key: "names/*/*", Fault: fake.Fail(errRead)})
	if _, err := setdefaultbranch.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", []byte("refs/heads/trunk")); !errors.Is(err, errRead) {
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
	if _, err := setdefaultbranch.Set(t.Context(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), w, wal.Actor{}, "acme", "app", []byte("refs/heads/evil")); !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("got %v, want ErrStateRefused", err)
	}
	if after := keys(t, s); !slices.Equal(after, before) {
		t.Fatalf("keys %q, want %q", after, before)
	}
}
