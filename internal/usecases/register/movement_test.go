package register_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Pushes move only the branches they name, a branch that comes back stays moved, and a
// later version starts again from its own registration. Nothing runs git.
func TestMovements(t *testing.T) {
	e, c := newEnv(t)
	enabled := e.snapshot().Manifest.GetSeq()
	e.open(alice, c)

	// The Registrar has no Git and no Cache, so using either panics.
	reader := register.Registrar{WAL: e.w}
	check := func(name string, m manifest.Snapshot, version string, source, target register.RefMovement) {
		t.Helper()
		got, err := reader.Movements(t.Context(), repoID, m.Manifest, []register.ID{id(pr1, version)})
		want := []register.Movement{{PullRequestID: pr1, VersionID: version, Source: source, Target: target}}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: Movements = %+v, %v, want %+v", name, got, err, want)
		}
	}
	still := register.RefMovement{Seq: enabled}
	moved := func() register.RefMovement {
		return register.RefMovement{Moved: true, Seq: e.snapshot().Manifest.GetSeq()}
	}

	check("registered", e.snapshot(), v1, still, still)
	e.move(bob, nil, sideRef, c.MergeBase, c.TargetOID)
	unmoved := e.snapshot()
	check("another branch", unmoved, v1, still, still)

	e.move(bob, nil, mainRef, c.TargetOID, c.MergeBase)
	target := moved()
	check("target only", e.snapshot(), v1, still, target)

	e.move(bob, nil, devRef, c.SourceOID, c.MergeBase)
	check("both", e.snapshot(), v1, moved(), target)
	e.move(bob, nil, devRef, c.MergeBase, c.SourceOID)
	source := moved()
	e.move(bob, nil, mainRef, c.MergeBase, c.TargetOID)
	target = moved()
	check("away and back", e.snapshot(), v1, source, target)

	if _, err := e.pod(marker, nil).Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); err != nil {
		t.Fatal(err)
	}
	check("later version", e.snapshot(), v2, register.RefMovement{Seq: source.Seq}, register.RefMovement{Seq: target.Seq})
	check("version before it", e.snapshot(), v1, source, target)

	e.move(bob, nil, devRef, c.SourceOID, "")
	check("source deleted", e.snapshot(), v2, moved(), register.RefMovement{Seq: target.Seq})

	// The answer is that of the given manifest, however old.
	check("older manifest", unmoved, v1, still, still)
}

// One version without an answer leaves none for the others.
func TestMovementsRefused(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	wrongMarker, wrongRepository := id(pr1, v1), id(pr1, v1)
	wrongMarker.Marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FA0"
	wrongRepository.RepositoryID = "01JF0000000000000000000001"
	r := register.Registrar{WAL: e.w}
	refused := func(name string, r register.Registrar, bad register.ID, want error) {
		t.Helper()
		got, err := r.Movements(t.Context(), repoID, e.snapshot().Manifest, []register.ID{id(pr1, v1), bad})
		if !errors.Is(err, want) || got != nil {
			t.Errorf("%s: Movements = %+v, %v, want only %v", name, got, err, want)
		}
	}
	refused("unknown pull request", r, id(pr2, v1), register.ErrNotRegistered)
	refused("unknown version", r, id(pr1, v2), register.ErrNotRegistered)
	refused("malformed ID", r, id(pr1, "v1"), reviewindex.ErrKey)
	refused("another marker", r, wrongMarker, wal.ErrReviewUnavailable)
	refused("another repository", r, wrongRepository, register.ErrRefused)

	for name, ids := range map[string][]register.ID{"nil": nil, "empty": {}} {
		if got, err := r.Movements(t.Context(), repoID, e.snapshot().Manifest, ids); !errors.Is(err, register.ErrInvalid) || got != nil {
			t.Errorf("%s request: Movements = %+v, %v, want only ErrInvalid", name, got, err)
		}
	}

	restored := e.w.WithReviewMarkers(map[string]string{repoID: "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"})
	refused("restored", register.Registrar{WAL: restored}, id(pr1, v1), wal.ErrReviewUnavailable)
	e.leaveGap()
	refused("incomplete index", r, id(pr1, v1), wal.ErrReviewUnavailable)
}

// The versions of one request share the nodes they read, and the next request reads
// them again.
func TestMovementsReadNodesOnce(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	if _, err := e.pod(marker, nil).Version(t.Context(), caller(bob), repoID, id(pr1, v2), c); err != nil {
		t.Fatal(err)
	}

	// Enough ref records to split the root, so that a lookup reads more than one node.
	updates := make([]*margitv1.RefUpdate, 1000)
	for i := range updates {
		updates[i] = &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/heads/many/%d", i), NewOid: c.SourceOID}
	}
	e.push(updates)
	m := e.snapshot().Manifest

	gets := &countedGets{Getter: e.s, gets: map[string]int{}}
	guard := wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	r := register.Registrar{WAL: wal.NewWriter(e.s, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})}
	for request := 1; request <= 2; request++ {
		if got, err := r.Movements(t.Context(), repoID, m, []register.ID{id(pr1, v1), id(pr1, v2)}); err != nil || len(got) != 2 {
			t.Fatalf("Movements = %+v, %v, want two", got, err)
		}
		if len(gets.gets) < 2 {
			t.Errorf("read %d review nodes, want the root and at least one leaf", len(gets.gets))
		}
		for key, n := range gets.gets {
			if n != request {
				t.Errorf("request %d: read %s %d times in all, want once for each request", request, key, n)
			}
		}
	}
}
