package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// exportStore is a retainedStore that takes writes and counts them. before and
// after run around each one.
type exportStore struct {
	*retainedStore
	puts          int
	before, after func()
}

func (s *exportStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.puts++
	if s.before != nil {
		s.before()
	}
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if s.after != nil {
		s.after()
	}
	return v, err
}

// fencedBuckets are a live bucket that fails the test on a write, and an archive
// that holds generations 1 to 4 of chain.
type fencedBuckets struct {
	live  *retainedStore
	arch  *exportStore
	chain []accounts.Generation
	o     accounts.ArchiveOptions

	// config is that of the live directory.
	config accounts.Config
}

// newFencedBuckets returns buckets whose live directory is at generation live.
func newFencedBuckets(t *testing.T, live int) *fencedBuckets {
	t.Helper()
	rs, chain, o := fencedArchive(t)
	f := &fencedBuckets{live: &retainedStore{Store: fake.New(now), t: t}, arch: &exportStore{retainedStore: rs}, chain: chain, o: o}
	f.o.Store = f.arch
	f.setLive(t, chain[live-1])
	return f
}

func (f *fencedBuckets) setLive(t *testing.T, g accounts.Generation) {
	t.Helper()
	overwrite(t, f.live.Store, accounts.Key, g.Envelope)
	overwrite(t, f.live.Store, audit.Prefix+g.Directory.GetEventId(), marshal(t, g.Intent))
	f.config = config(g.Directory)
}

func (f *fencedBuckets) reconcile(t *testing.T) (accounts.Generation, error) {
	t.Helper()
	a := newArchive(t, f.o)
	r, err := accounts.New(accounts.Options{
		Store: f.live, Signer: signingtest.Signer(), Verifier: f.o.Verifier, Archive: a, Config: f.config, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.ReconcileFenced(t.Context(), r)
}

// refuse checks that ReconcileFenced returns an error and no generation.
func (f *fencedBuckets) refuse(t *testing.T) error {
	t.Helper()
	g, err := f.reconcile(t)
	if err == nil {
		t.Error("ReconcileFenced accepted the buckets")
	}
	if g.Directory != nil || g.Envelope != nil || g.Intent != nil {
		t.Errorf("ReconcileFenced returned generation %d with an error", g.Directory.GetGeneration())
	}
	return err
}

// accept checks that ReconcileFenced returns want and that the archive holds its
// record.
func (f *fencedBuckets) accept(t *testing.T, want accounts.Generation) {
	t.Helper()
	got, err := f.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, want)
	if !bytes.Equal(getRecord(t, f.arch.Store, want.Directory.GetGeneration()), archiveRecord(t, want)) {
		t.Error("the archive holds another record")
	}
}

func (f *fencedBuckets) checkPuts(t *testing.T, want int) {
	t.Helper()
	if f.arch.puts != want {
		t.Errorf("%d archive writes, want %d", f.arch.puts, want)
	}
}

func TestReconcileFencedMatch(t *testing.T) {
	f := newFencedBuckets(t, 4)
	f.accept(t, f.chain[3])
	f.checkPuts(t, 0)
}

func TestReconcileFencedSuccessor(t *testing.T) {
	f := newFencedBuckets(t, 5)
	f.accept(t, f.chain[4])
	f.checkPuts(t, 1)

	// A second run has nothing to export.
	f.accept(t, f.chain[4])
	f.checkPuts(t, 1)
}

// The configuration of the live directory confirms a client change that the
// archive's list doesn't have yet.
func TestReconcileFencedClientChange(t *testing.T) {
	f := newFencedBuckets(t, 3)
	setRecord(t, f.arch.Store, 3, nil)
	setRecord(t, f.arch.Store, 4, nil)
	listed := f.o.ClientChanges

	wantRefused(t, "listed before its export", f.refuse(t), accounts.ErrMismatch)
	f.o.ClientChanges = nil
	good := f.config
	f.config = config(f.chain[0].Directory)
	wantRefused(t, "clients not confirmed", f.refuse(t), accounts.ErrMismatch)
	f.checkPuts(t, 0)

	f.config = good
	f.accept(t, f.chain[2])
	f.checkPuts(t, 1)

	f.o.ClientChanges = listed
	f.accept(t, f.chain[2])
	f.checkPuts(t, 1)
}

func TestReconcileFencedRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		live int
		do   func(t *testing.T, f *fencedBuckets)
		want error
	}{
		"no live directory": {4, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			if err := f.live.Delete(t.Context(), accounts.Key); err != nil {
				t.Fatal(err)
			}
		}, accounts.ErrMissing},
		"no live intent": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			if err := f.live.Delete(t.Context(), audit.Prefix+f.chain[4].Directory.GetEventId()); err != nil {
				t.Fatal(err)
			}
		}, objectstore.ErrNotFound},
		"live untrusted": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			f.setLive(t, archiveGeneration(t, signingtest.NewSigner(t), f.chain[4].Directory))
		}, signing.ErrSignature},

		// The Repository accepts this intent, and a replay would not.
		"live intent only endorsed": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			g := f.chain[4]
			g.Intent = archiveGeneration(t, signingtest.NewSigner(t), g.Directory).Intent
			f.setLive(t, g)
			f.o.Verifier = endorsing{signingtest.Verifier(t, fake.New(now))}
		}, signing.ErrSignature},
		"live one behind": {3, nil, accounts.ErrSuccessor},
		"live far behind": {1, nil, accounts.ErrSuccessor},
		"live two ahead": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, nil)
		}, accounts.ErrSuccessor},

		// Signatures are randomized, so signing a directory again gives another
		// valid envelope of the same generation.
		"another live at the last generation": {4, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory))
		}, accounts.ErrArchiveConflict},
		"live follows another record": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, archiveRecord(t, archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory)))
		}, accounts.ErrSuccessor},
		"gap in the archive": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, nil)
			setRecord(t, f.arch.Store, 5, archiveRecord(t, f.chain[4]))
		}, objectstore.ErrNotFound},

		// The first replay ends at 4 and sees 5 and 6 absent. Only the epoch with
		// 5 in it has a gap right before 7.
		"record two after the live generation": {5, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			setRecord(t, f.arch.Store, 7, archiveRecord(t, f.chain[4]))
		}, objectstore.ErrNotFound},
		"last record not retained": {5, func(_ *testing.T, f *fencedBuckets) { f.arch.expired = archiveKey(4) }, accounts.ErrRetention},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, tt.live)
			if tt.do != nil {
				tt.do(t, f)
			}
			wantRefused(t, name, f.refuse(t), tt.want)
			f.checkPuts(t, 0)
		})
	}
}

// The Repository accepts these live directories under its own starting
// generation. The failing read shows that the refusal comes before the replay.
func TestReconcileFencedOtherStart(t *testing.T) {
	for _, live := range []int{4, 5} {
		f := newFencedBuckets(t, live)
		f.config.StartGeneration = 2
		f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(1), Times: 1, Fault: fake.Fail(errArchiveDown)})
		wantRefused(t, archiveKey(uint64(live)), f.refuse(t), accounts.ErrConfig)
		f.checkPuts(t, 0)
	}
}

// Reconciliation reads no key past the second absent generation, so only
// evidence from outside both buckets can show that a record exists there.
func TestReconcileFencedBeyondLookahead(t *testing.T) {
	f := newFencedBuckets(t, 5)
	setRecord(t, f.arch.Store, 8, archiveRecord(t, f.chain[4]))
	f.accept(t, f.chain[4])
	f.checkPuts(t, 1)
}

func TestReconcileFencedExportFaults(t *testing.T) {
	t.Run("reply lost", func(t *testing.T) {
		f := newFencedBuckets(t, 5)
		f.arch.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.DropResponse()})
		f.accept(t, f.chain[4])
	})
	t.Run("write lost", func(t *testing.T) {
		f := newFencedBuckets(t, 5)
		f.arch.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		wantUnavailable(t, "first run", f.refuse(t), objectstore.ErrUnknownOutcome)
		f.accept(t, f.chain[4])
	})

	// The rest needs a broken fence or a bucket without a default retention.
	t.Run("another record lands first", func(t *testing.T) {
		f := newFencedBuckets(t, 5)
		other := archiveRecord(t, archiveGeneration(t, signingtest.Signer(), f.chain[4].Directory))
		f.arch.before = func() { setRecord(t, f.arch.Store, 5, other) }
		wantRefused(t, "export", f.refuse(t), accounts.ErrArchiveConflict)
		if !bytes.Equal(getRecord(t, f.arch.Store, 5), other) {
			t.Error("overwrote the other record")
		}
	})
	t.Run("record disappears", func(t *testing.T) {
		f := newFencedBuckets(t, 5)
		f.arch.after = func() { setRecord(t, f.arch.Store, 5, nil) }
		wantRefused(t, "second replay", f.refuse(t), accounts.ErrSuccessor)
	})
	t.Run("record not retained", func(t *testing.T) {
		f := newFencedBuckets(t, 5)
		f.arch.expired = archiveKey(5)
		wantRefused(t, "second replay", f.refuse(t), accounts.ErrRetention)
	})
}

// An outage proves nothing, so the same buckets reconcile afterwards.
func TestReconcileFencedOutage(t *testing.T) {
	f := newFencedBuckets(t, 5)
	for _, key := range []string{accounts.Key, audit.Prefix + f.chain[4].Directory.GetEventId()} {
		f.live.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errArchiveDown)})
		if err := f.refuse(t); !errors.Is(err, errArchiveDown) {
			t.Errorf("%s: got %v, want the outage", key, err)
		}
	}
	for _, gen := range []uint64{4, 5, 6, 7} {
		f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(errArchiveDown)})
		wantUnavailable(t, archiveKey(gen), f.refuse(t), errArchiveDown)
	}
	f.checkPuts(t, 0)
	f.accept(t, f.chain[4])
}

// The archive refuses a live directory of another epoch, even when the
// Repository is configured for it.
func TestReconcileFencedOtherEpoch(t *testing.T) {
	f := newFencedBuckets(t, 5)
	for _, m := range []margitv1.AccountMutation{bind, resign} {
		d := directory(m)
		d.Epoch = id(90)
		f.setLive(t, archiveGeneration(t, signingtest.Signer(), d))
		wantRefused(t, m.String(), f.refuse(t), accounts.ErrMismatch)
	}
	f.checkPuts(t, 0)
}
