package register_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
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
			got, err := reader.CheckAutomatic(t.Context(), e.w.ReviewReads(), repoID, e.snapshot().Manifest, register.AutomaticRequest{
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
		got, err := register.Registrar{WAL: w}.CheckAutomatic(t.Context(), w.ReviewReads(), repoID, e.snapshot().Manifest, req)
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

// eligible asks for v2 after v1, for the last move of the source branch, at sourceSeq.
func eligible(ctx context.Context, r register.Registrar, snap manifest.Snapshot, sourceSeq uint64) (register.AutomaticDecision, error) {
	return r.CheckEligible(ctx, repoID, snap, register.AutomaticRequest{
		ClientID: "forge", ID: id(pr1, v2), PreviousVersionID: v1, SourceSeq: sourceSeq,
	})
}

// Git compares the tips of the snapshot that the index answered for, also if the cache
// has moved on.
func TestEligibleAutomatic(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	next := e.chain(c.SourceOID, 1)[0]
	e.move(bob, []string{next}, devRef, c.SourceOID, next)
	snap := e.snapshot()
	seq := snap.Manifest.GetSeq()
	r := e.pod(marker, nil)
	slots := 0
	r.Slot = func(_ context.Context, fn func() error) error { slots++; return fn() }

	want := register.AutomaticDecision{Comparison: register.Comparison{SourceOID: next, TargetOID: c.TargetOID, MergeBase: c.MergeBase}}
	check := func(name string) {
		t.Helper()
		e.unchanged(name, func() {
			if got, err := eligible(t.Context(), r, snap, seq); err != nil || got != want {
				t.Errorf("%s: eligibleAutomatic = %+v, %v, want %+v", name, got, err, want)
			}
		})
	}
	check("current snapshot")

	// The target now contains the source, so the newer tips have another merge base.
	e.move(bob, nil, mainRef, c.TargetOID, next)
	newer := e.snapshot()
	if err := r.Cache.Read(t.Context(), repoID, newer, func(context.Context, string, manifest.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check("cache with a newer manifest")
	want.Comparison.TargetOID, want.Comparison.MergeBase = next, next
	snap = newer
	check("target contains the source")
	if slots != 3 {
		t.Errorf("took %d slots, want 3", slots)
	}
}

func TestEligibleAutomaticNoMergeBase(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	unrelated := e.chain("", 1)[0]
	e.move(bob, []string{unrelated}, devRef, c.SourceOID, unrelated)
	snap := e.snapshot()
	got, err := eligible(t.Context(), e.pod(marker, nil), snap, snap.Manifest.GetSeq())
	if !errors.Is(err, register.ErrRefused) || !strings.Contains(err.Error(), "no merge base") || got != (register.AutomaticDecision{}) {
		t.Errorf("eligibleAutomatic = %+v, %v, want a refusal", got, err)
	}
}

// The limits are those of a person's version, and a node that the count can't read is no
// refusal.
func TestEligibleAutomaticLimits(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	commits := e.chain(c.MergeBase, 1001)
	thousand := commits[:1000]
	r := e.pod(marker, nil)
	check := func(name, refusal string, snap manifest.Snapshot, seq uint64) {
		t.Helper()
		e.unchanged(name, func() {
			got, err := eligible(t.Context(), r, snap, seq)
			switch {
			case refusal == "" && (err != nil || got.Comparison.MergeBase != c.MergeBase):
				t.Errorf("%s: eligibleAutomatic = %+v, %v, want merge base %s", name, got, err, c.MergeBase)
			case refusal != "" && (!errors.Is(err, register.ErrRefused) || !strings.Contains(err.Error(), refusal) || got != (register.AutomaticDecision{})):
				t.Errorf("%s: eligibleAutomatic = %+v, %v, want a refusal for %s", name, got, err, refusal)
			}
		})
	}
	e.move(alice, thousand, devRef, c.SourceOID, commits[1000])
	over := e.snapshot()
	check("1,001 commits", "1000 proposed commits", over, over.Manifest.GetSeq())
	e.move(bob, thousand, devRef, commits[1000], commits[999])
	full := e.snapshot()
	seq := full.Manifest.GetSeq()
	check("1,000 commits with 2,000 records", "", full, seq)

	// Every read after git is one of the count.
	broken := r
	broken.Slot = func(_ context.Context, fn func() error) error {
		err := fn()
		e.s.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
		return err
	}
	if got, err := eligible(t.Context(), broken, full, seq); !errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, register.ErrRefused) || got != (register.AutomaticDecision{}) {
		t.Errorf("unreadable node: eligibleAutomatic = %+v, %v, want only %v", got, err, objectstore.ErrNotFound)
	}

	e.move(carol, thousand[500:501], sideRef, c.MergeBase, commits[500])
	newer := e.snapshot()
	check("2,001 records", "2000 introducer records", newer, seq)

	// The cache now has the newer manifest, but the count is that of the snapshot.
	if err := r.Cache.Read(t.Context(), repoID, full, func(_ context.Context, _ string, cached manifest.Snapshot) error {
		if got, want := cached.Manifest.GetSeq(), newer.Manifest.GetSeq(); got != want {
			t.Errorf("the cache has seq %d, want %d", got, want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check("2,000 records and a cache with 2,001", "", full, seq)
}

// Without an answer from git there is no decision.
func TestEligibleAutomaticFails(t *testing.T) {
	e, c := newEnv(t)
	e.open(alice, c)
	e.move(bob, nil, devRef, c.SourceOID, c.MergeBase)
	snap := e.snapshot()
	errFull := errors.New("no slot")
	for name, tc := range map[string]struct {
		slot func(cancel func(), fn func() error) error
		want error
	}{
		"no slot":             {func(func(), func() error) error { return errFull }, errFull},
		"canceled before git": {func(cancel func(), fn func() error) error { cancel(); return fn() }, context.Canceled},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		r := e.pod(marker, nil)
		r.Slot = func(_ context.Context, fn func() error) error { return tc.slot(cancel, fn) }
		got, err := eligible(ctx, r, snap, snap.Manifest.GetSeq())
		cancel()
		if !errors.Is(err, tc.want) || errors.Is(err, register.ErrRefused) || got != (register.AutomaticDecision{}) {
			t.Errorf("%s: eligibleAutomatic = %+v, %v, want only %v", name, got, err, tc.want)
		}
	}

	// Git also exits with a status other than 0 if there is no merge base, which is a
	// refusal.
	// The wrapper keeps --git-dir, its first argument, and no ref can have ".." in its name.
	r := e.pod(marker, nil)
	r.Git = gitexectest.PassThrough(t)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*merge-base*) exec %[1]s "$1" merge-base invalid..ref invalid..ref ;;
esac
exec %[1]s "$@"
`, gitexectest.ShellQuote(realGit))
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- The test runs it.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := eligible(t.Context(), r, snap, snap.Manifest.GetSeq())
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 128 || errors.Is(err, register.ErrRefused) || got != (register.AutomaticDecision{}) {
		t.Errorf("eligibleAutomatic = %+v, %v, want only git's status 128", got, err)
	}
}
