package register_test

import (
	"errors"
	"testing"

	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
)

// Real pushes and registrations decide which source move an automatic version can name.
// The manifest is one that no automatic version has raised to version 5, as for the first
// request in every repository.
func TestCheckAutomatic(t *testing.T) {
	e, c := newEnv(t)
	enabled := e.snapshot().Manifest.GetSeq()
	e.open(alice, c)

	// The Registrar has no Git and no Cache, so using either panics.
	reader := register.Registrar{WAL: e.w}
	check := func(name, version, previous string, sourceSeq uint64, want register.Comparison, wantErr error) {
		t.Helper()
		e.unchanged(name, func() {
			got, err := reader.CheckAutomatic(t.Context(), repoID, e.snapshot().Manifest, register.AutomaticRequest{
				ClientID: "forge", ID: id(pr1, version), PreviousVersionID: previous, SourceSeq: sourceSeq,
			})
			if !errors.Is(err, wantErr) || got != (register.AutomaticDecision{Comparison: want}) {
				t.Errorf("%s: CheckAutomatic = %+v, %v, want tips %+v, %v", name, got, err, want, wantErr)
			}
		})
	}
	none := register.Comparison{}
	seq := func() uint64 { return e.snapshot().Manifest.GetSeq() }

	check("no move since the version", v2, v1, enabled, none, register.ErrSuperseded)
	e.move(bob, nil, mainRef, c.TargetOID, c.MergeBase)
	check("only the target moved", v2, v1, enabled, none, register.ErrSuperseded)
	check("the target's move", v2, v1, seq(), none, register.ErrSourceSeqAhead)

	e.move(bob, nil, devRef, c.SourceOID, c.MergeBase)
	away := seq()
	check("source moved", v2, v1, away, register.Comparison{SourceOID: c.MergeBase, TargetOID: c.MergeBase}, nil)
	e.move(bob, nil, devRef, c.MergeBase, c.SourceOID)
	back := seq()
	tips := register.Comparison{SourceOID: c.SourceOID, TargetOID: c.MergeBase}
	check("source back", v2, v1, back, tips, nil)
	check("earlier move of the burst", v2, v1, away, none, register.ErrSuperseded)
	check("later than the last move", v2, v1, back+1, none, register.ErrSourceSeqAhead)

	// These come before the comparison of the sequences, whatever it would say.
	check("ID of a person's version", v1, v2, back+1, none, register.ErrMismatch)
	check("unregistered previous version", v2, "01ARYZ6S41TSV4RRFFQ69G5FV3", back+1, none, register.ErrNotRegistered)

	// A person's refresh answers the move for whoever follows it.
	refreshed := register.Comparison{SourceOID: c.SourceOID, TargetOID: c.MergeBase, MergeBase: c.MergeBase}
	if _, err := e.pod(marker, nil).Version(t.Context(), caller(bob), repoID, id(pr1, v2), refreshed); err != nil {
		t.Fatal(err)
	}
	const v3 = "01ARYZ6S41TSV4RRFFQ69G5FV3"
	check("ID that a person took", v2, v1, back, none, register.ErrMismatch)
	check("move before the previous version", v3, v2, back, none, register.ErrSuperseded)

	e.move(bob, nil, devRef, c.SourceOID, "")
	check("source gone, earlier move", v3, v2, back, none, register.ErrSuperseded)
	check("source gone", v3, v2, seq(), none, register.ErrRefused)
	e.move(bob, nil, devRef, "", c.SourceOID)
	e.move(bob, nil, mainRef, c.MergeBase, "")
	check("target gone", v3, v2, seq()-1, none, register.ErrRefused)
}

// A request that names nothing to decide on gets no answer.
func TestCheckAutomaticRefused(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	e.move(bob, nil, devRef, c.SourceOID, c.MergeBase)
	good := register.AutomaticRequest{ClientID: "forge", ID: id(pr1, v2), PreviousVersionID: v1, SourceSeq: e.snapshot().Manifest.GetSeq()}
	refused := func(name string, w *wal.Writer, edit func(*register.AutomaticRequest), want error) {
		t.Helper()
		req := good
		edit(&req)
		got, err := register.Registrar{WAL: w}.CheckAutomatic(t.Context(), repoID, e.snapshot().Manifest, req)
		if !errors.Is(err, want) || got != (register.AutomaticDecision{}) {
			t.Errorf("%s: CheckAutomatic = %+v, %v, want only %v", name, got, err, want)
		}
	}
	keep := func(*register.AutomaticRequest) {}
	refused("unknown pull request", e.w, func(q *register.AutomaticRequest) { q.PullRequestID = pr2 }, register.ErrNotRegistered)
	refused("another repository", e.w, func(q *register.AutomaticRequest) { q.RepositoryID = "01JF0000000000000000000001" }, register.ErrRefused)
	refused("another marker", e.w, func(q *register.AutomaticRequest) { q.Marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FA0" }, wal.ErrReviewUnavailable)
	for name, edit := range map[string]func(*register.AutomaticRequest){
		"no client":                  func(q *register.AutomaticRequest) { q.ClientID = "" },
		"malformed client":           func(q *register.AutomaticRequest) { q.ClientID = "Forge" },
		"malformed pull request":     func(q *register.AutomaticRequest) { q.PullRequestID = "1" },
		"malformed version":          func(q *register.AutomaticRequest) { q.VersionID = "1" },
		"malformed previous version": func(q *register.AutomaticRequest) { q.PreviousVersionID = "1" },
		"version follows itself":     func(q *register.AutomaticRequest) { q.PreviousVersionID = q.VersionID },
		"no sequence":                func(q *register.AutomaticRequest) { q.SourceSeq = 0 },
		"sequence of the creation":   func(q *register.AutomaticRequest) { q.SourceSeq = 1 },
	} {
		refused(name, e.w, edit, register.ErrInvalid)
	}

	refused("restored", e.w.WithReviewMarkers(map[string]string{repoID: "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"}), keep, wal.ErrReviewUnavailable)
	e.leaveGap()
	refused("incomplete index", e.w, keep, wal.ErrReviewUnavailable)
}
