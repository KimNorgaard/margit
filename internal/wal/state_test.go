package wal_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The vectors were computed outside Go from the byte layout in
// docs/adr/0052-signed-state-hash.md.
const (
	emptyPrivate = "a501a9985dde9dadd620f9bfbd91be4deaf4bf02716274c6f20948b9d68ec8d427a87bbf87683486282603404740e7c4"
	twoRefs      = "e5f61cde0a6b09c8d8f9b34baf8097a38014b0fa51c04eff155eab6a515b33a2846ec1c511835c4e3b614a15a45bdbc3"
)

func stateHash(t *testing.T, m *margitv1.Manifest) []byte {
	t.Helper()
	h, err := wal.StateHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestStateHash(t *testing.T) {
	// refs/heads/a-1 sorts before refs/heads/a/b, because '-' is below '/'.
	aSlashB := &margitv1.Ref{Name: []byte("refs/heads/a/b"), Oid: oidA}
	aDash1 := &margitv1.Ref{Name: []byte("refs/heads/a-1"), Oid: oidB}
	for name, tc := range map[string]struct {
		m    *margitv1.Manifest
		want string
	}{
		"unset visibility":   {&margitv1.Manifest{DefaultBranch: mainBranch}, emptyPrivate},
		"private":            {&margitv1.Manifest{DefaultBranch: mainBranch, Visibility: margitv1.Visibility_VISIBILITY_PRIVATE}, emptyPrivate},
		"unknown visibility": {&margitv1.Manifest{DefaultBranch: mainBranch, Visibility: 3}, emptyPrivate},
		"ignores the rest": {&margitv1.Manifest{
			DefaultBranch: mainBranch, Seq: 7, WriterToken: []byte("token"),
			Entries: []*margitv1.ObjectRef{{Key: "k"}}, Packs: []*margitv1.Pack{{}}, Checkpoint: &margitv1.ObjectRef{Key: "c"},
		}, emptyPrivate},
		"refs in byte order": {&margitv1.Manifest{
			DefaultBranch: mainBranch, Visibility: margitv1.Visibility_VISIBILITY_PUBLIC, Refs: []*margitv1.Ref{aDash1, aSlashB},
		}, twoRefs},
		"refs out of order": {&margitv1.Manifest{
			DefaultBranch: mainBranch, Visibility: margitv1.Visibility_VISIBILITY_PUBLIC, Refs: []*margitv1.Ref{aSlashB, aDash1},
		}, twoRefs},
	} {
		t.Run(name, func(t *testing.T) {
			if got := hex.EncodeToString(stateHash(t, tc.m)); got != tc.want {
				t.Errorf("StateHash = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestEntryStateHash checks that every writer signs the state of the manifest
// its entry commits.
func TestEntryStateHash(t *testing.T) {
	s := fake.New(nil)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	check := func(op string) {
		t.Helper()
		m, e := entryAt(t, s)
		if want := stateHash(t, m); !bytes.Equal(e.GetStateSha384(), want) {
			t.Fatalf("%s: entry state hash %x, manifest state hash %x", op, e.GetStateSha384(), want)
		}
	}

	if _, err := w.Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch); err != nil {
		t.Fatal(err)
	}
	check("create")
	if _, err := w.Push(t.Context(), wal.Actor{}, repo, read(t, s), []*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), NewOid: oidA}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	check("push")
	if _, err := w.SetDefaultBranch(t.Context(), wal.Actor{}, repo, read(t, s), []byte("refs/heads/dev")); err != nil {
		t.Fatal(err)
	}
	check("set default branch")
	if _, err := w.SetVisibility(t.Context(), wal.Actor{}, repo, read(t, s), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	check("set visibility")
}
