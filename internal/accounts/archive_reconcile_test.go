package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// exportStore is a retainedStore that takes writes and counts them. before and
// after run around each one. The next read of the record at key cut finds it and
// then fails.
type exportStore struct {
	*retainedStore
	puts          int
	before, after func()
	cut           string
}

func (s *exportStore) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	o, err := s.retainedStore.Get(ctx, key, version)
	if err != nil || key != s.cut {
		return o, err
	}
	s.cut = ""
	_ = o.Body.Close()
	accounts.RecordFound(ctx)
	return nil, errArchiveDown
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
	a, r := f.open(t)
	return a.ReconcileFenced(t.Context(), r)
}

// open returns the archive and a repository with nothing cached.
func (f *fencedBuckets) open(t *testing.T) (*accounts.ArchiveStore, *accounts.Repository) {
	t.Helper()
	a := newArchive(t, f.o)
	r, err := accounts.New(accounts.Options{
		Store: f.live, Signer: signingtest.Signer(), Verifier: f.o.Verifier, Archive: a, Config: f.config, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, r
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

// The largest generation is a client change. Nothing can follow it, so a listed
// change there doesn't look like one after the end of the archive.
func TestReconcileFencedLargestGeneration(t *testing.T) {
	d := directory(recovery)
	d.Generation, d.Parent.Generation = math.MaxUint64-1, math.MaxUint64-2
	v, chain := archiveChain(t, d, setClients)
	last := chain[1]
	st, o := epochArchive(t, chain)
	setRecords(t, st, chain[0])

	// The first run exports the change, and the second one finds it.
	for _, changes := range [][]accounts.ClientChange{nil, {{Generation: math.MaxUint64, Clients: last.gen.Directory.GetClients()}}} {
		o.ClientChanges = changes
		got, err := reconcileLive(t, newArchive(t, o), v, last)
		if err != nil {
			t.Fatal(err)
		}
		checkGeneration(t, got, last.gen)
	}
	if st.puts != 1 {
		t.Errorf("%d archive writes, want 1", st.puts)
	}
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
		"another live before the last generation": {3, func(t *testing.T, f *fencedBuckets) {
			t.Helper()
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), f.chain[2].Directory))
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

// The checks before the export look at generations 6 and 7. A record at either
// proves a gap, because the one before it is absent. That rejects the archive for
// good, even if the rest of the read fails and the record disappears.
func TestReconcileFencedFound(t *testing.T) {
	for _, gen := range []uint64{6, 7} {
		for name, tt := range map[string]struct {
			do   func(f *fencedBuckets)
			want error
		}{
			"read":              {func(*fencedBuckets) {}, objectstore.ErrNotFound},
			"failed after find": {func(f *fencedBuckets) { f.arch.cut = archiveKey(gen) }, objectstore.ErrNotFound},
			"not retained": {func(f *fencedBuckets) {
				f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(accounts.ErrRetention)})
			}, accounts.ErrRetention},
		} {
			t.Run(archiveKey(gen)+" "+name, func(t *testing.T) {
				f := newFencedBuckets(t, 5)
				setRecord(t, f.arch.Store, gen, archiveRecord(t, f.chain[4]))
				tt.do(f)
				a, r := f.open(t)
				_, err := a.ReconcileFenced(t.Context(), r)
				checkRejected(t, "first run", err, tt.want)

				setRecord(t, f.arch.Store, gen, nil)
				_, err = a.ReconcileFenced(t.Context(), r)
				checkRejected(t, "retry", err, tt.want)
				_, err = r.Load(t.Context())
				checkRejected(t, "Load after the record disappeared", err, tt.want)
				f.checkPuts(t, 0)

				// Without that memory the same buckets are fine.
				_, fresh := f.open(t)
				load(t, fresh)
			})
		}
	}
}

func wantReconcileError(t *testing.T, name string, a *accounts.ArchiveStore, r *accounts.Repository, want error) {
	t.Helper()
	if g, err := a.ReconcileFenced(t.Context(), r); !errors.Is(err, want) || g.Directory != nil {
		t.Errorf("%s: ReconcileFenced: got %v, %v, want only %v", name, g.Directory, err, want)
	}
}

// A repository that confirmed generation 4 refuses whatever contradicts it, for
// good and without a write, even if the two buckets agree with each other.
func TestReconcileFencedConfirmed(t *testing.T) {
	for name, tt := range map[string]struct {
		do   func(t *testing.T, f *fencedBuckets, other accounts.Generation)
		want error
	}{
		"another record": {func(t *testing.T, f *fencedBuckets, other accounts.Generation) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, archiveRecord(t, other))
		}, accounts.ErrArchiveConflict},
		"another live": {func(t *testing.T, f *fencedBuckets, other accounts.Generation) {
			t.Helper()
			f.setLive(t, other)
		}, accounts.ErrArchiveConflict},
		"both replaced": {func(t *testing.T, f *fencedBuckets, other accounts.Generation) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, archiveRecord(t, other))
			f.setLive(t, other)
		}, accounts.ErrArchiveConflict},
		"record lost": {func(t *testing.T, f *fencedBuckets, _ accounts.Generation) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, nil)
		}, objectstore.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, 4)
			a, r := f.open(t)
			load(t, r)
			f.arch.puts = 0
			good := f.chain[3]
			tt.do(t, f, archiveGeneration(t, signingtest.Signer(), good.Directory))
			wantReconcileError(t, "first run", a, r, tt.want)
			f.checkPuts(t, 0)

			setRecord(t, f.arch.Store, 4, archiveRecord(t, good))
			f.setLive(t, good)
			wantLoadError(t, "after repair", r, tt.want)
			wantReconcileError(t, "after repair", a, r, tt.want)
			f.checkPuts(t, 0)

			// A new process has nothing against the repaired buckets.
			f.accept(t, good)
		})
	}
}

// A successful run confirms the generation for a cold repository, which then
// refuses another valid one with its own intent, even if both buckets hold it.
func TestReconcileFencedRemembers(t *testing.T) {
	for name, live := range map[string]int{"match": 4, "successor": 5} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, live)
			a, r := f.open(t)
			if _, err := a.ReconcileFenced(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			good := f.chain[live-1]
			other := archiveGeneration(t, signingtest.Signer(), good.Directory)
			setRecord(t, f.arch.Store, uint64(live), archiveRecord(t, other))
			f.setLive(t, other)
			_, err := r.Load(t.Context())
			checkRejected(t, "Load", err, accounts.ErrArchiveConflict)

			setRecord(t, f.arch.Store, uint64(live), archiveRecord(t, good))
			f.setLive(t, good)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
			f.accept(t, good)
		})
	}
}

// What the replies so far prove is refused for good, even if the next read would
// fail.
func TestReconcileFencedProofBeforeOutage(t *testing.T) {
	down := func(f *fencedBuckets, gen uint64) {
		f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(errArchiveDown)})
	}
	for name, tt := range map[string]struct {
		live int
		do   func(t *testing.T, f *fencedBuckets, a *accounts.ArchiveStore, r *accounts.Repository)
		want error
	}{
		"confirmed record lost": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			setRecord(t, f.arch.Store, 4, nil)
			down(f, 5)
		}, objectstore.ErrNotFound},
		"confirmed record replaced": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			setRecord(t, f.arch.Store, 4, archiveRecord(t, archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory)))
			down(f, 5)
		}, accounts.ErrArchiveConflict},

		// The first run exports the record and fails, so it is only found.
		"found record lost": {5, func(t *testing.T, f *fencedBuckets, a *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			f.arch.after = func() { down(f, 1) }
			wantReconcileError(t, "export", a, r, errArchiveDown)
			f.arch.after = nil
			setRecord(t, f.arch.Store, 5, nil)
			down(f, 6)
		}, objectstore.ErrNotFound},
		"exported record lost": {5, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, _ *accounts.Repository) {
			t.Helper()
			f.arch.after = func() {
				setRecord(t, f.arch.Store, 5, nil)
				down(f, 6)
			}
		}, objectstore.ErrNotFound},
		"live two ahead": {5, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, _ *accounts.Repository) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, nil)
			down(f, 5)
		}, objectstore.ErrNotFound},
		"live differs from the archive": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, _ *accounts.Repository) {
			t.Helper()
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory))
			down(f, 5)
		}, accounts.ErrArchiveConflict},
		"old live differs from the archive": {3, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, _ *accounts.Repository) {
			t.Helper()
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), f.chain[2].Directory))
			down(f, 4)
		}, accounts.ErrArchiveConflict},
		"live follows another record": {5, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, _ *accounts.Repository) {
			t.Helper()
			setRecord(t, f.arch.Store, 4, archiveRecord(t, archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory)))
			down(f, 5)
		}, accounts.ErrSuccessor},
		"live differs from the confirmed one": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			d := f.chain[3].Directory
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), d))
			f.live.Add(fake.Rule{Op: fake.OpGet, Key: audit.Prefix + d.GetEventId(), Times: 1, Fault: fake.Fail(errArchiveDown)})
		}, accounts.ErrArchiveConflict},

		// The envelope is the confirmed one, and it doesn't name the administrator.
		"live intent differs from the confirmed one": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			g := f.chain[3]
			g.Intent = editIntent(t, g, func(e *margitv1.AuditEvent) { e.Actor = "mallory" })
			f.setLive(t, g)
			down(f, 1)
		}, accounts.ErrArchiveConflict},

		// The archive still holds the confirmed generation 4.
		"live follows another than the confirmed one": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			other := archiveGeneration(t, signingtest.Signer(), f.chain[3].Directory)
			d := successor(other.Directory, other.Envelope, resign)
			d.EventId = id(40)
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), d))
			down(f, 1)
		}, accounts.ErrSuccessor},
		"confirmed one follows another than live": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			f.setLive(t, archiveGeneration(t, signingtest.Signer(), f.chain[2].Directory))
			down(f, 1)
		}, accounts.ErrSuccessor},

		// Generation 3 isn't next to the live one. The first read of 4 confirms
		// it again, and the second is the one in the replay.
		"record before the confirmed one replaced": {4, func(t *testing.T, f *fencedBuckets, _ *accounts.ArchiveStore, r *accounts.Repository) {
			t.Helper()
			load(t, r)
			setRecord(t, f.arch.Store, 3, archiveRecord(t, archiveGeneration(t, signingtest.Signer(), f.chain[2].Directory)))
			f.setLive(t, f.chain[4])
			f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(4), Skip: 1, Times: 1, Fault: fake.Fail(errArchiveDown)})
		}, accounts.ErrSuccessor},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, tt.live)
			a, r := f.open(t)
			tt.do(t, f, a, r)
			_, err := a.ReconcileFenced(t.Context(), r)
			checkRejected(t, "ReconcileFenced", err, tt.want)

			for gen := 4; gen <= tt.live; gen++ {
				setRecord(t, f.arch.Store, uint64(gen), archiveRecord(t, f.chain[gen-1]))
			}
			overwrite(t, f.live.Store, accounts.Key, f.chain[tt.live-1].Envelope)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, tt.want)
		})
	}
}

// A record that contradicts a known generation is refused for good, even if the
// key that signed it can't be read.
func TestReconcileFencedConflictBeforeKeyOutage(t *testing.T) {
	for name, tt := range map[string]struct {
		live, replaced int

		// confirmed makes the repository load generation 4 first.
		confirmed bool
		want      error
	}{
		"record of the live generation":          {4, 4, false, accounts.ErrArchiveConflict},
		"record before the live generation":      {5, 4, false, accounts.ErrSuccessor},
		"record before the confirmed generation": {5, 3, true, accounts.ErrSuccessor},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, 4)
			v, signer := uncachedKey(t)
			f.o.Verifier = v
			a, r := f.open(t)
			if tt.confirmed {
				load(t, r)
				f.arch.puts = 0
			}
			f.setLive(t, f.chain[tt.live-1])
			good := f.chain[tt.replaced-1]
			setRecord(t, f.arch.Store, uint64(tt.replaced), archiveRecord(t, archiveGeneration(t, signer, good.Directory)))

			_, err := a.ReconcileFenced(t.Context(), r)
			checkRejected(t, "ReconcileFenced", err, tt.want)

			// Without a generation to compare, the replay needs the key.
			_, err = newArchive(t, f.o).ReplayFenced(t.Context())
			wantUnavailable(t, "ReplayFenced", err, errArchiveDown)

			setRecord(t, f.arch.Store, uint64(tt.replaced), archiveRecord(t, good))
			_, err = a.ReconcileFenced(t.Context(), r)
			checkRejected(t, "after repair", err, tt.want)
			f.checkPuts(t, 0)
		})
	}
}

// The list proves generation 5 was exported. Its absence is a loss even if
// the archive cannot look up the key that signed the live copy.
func TestReconcileFencedListedLossBeforeKeyOutage(t *testing.T) {
	f := newFencedBuckets(t, 5)
	v, signer := uncachedKey(t)
	d := proto.CloneOf(f.chain[4].Directory)
	d.Mutation = setClients
	d.Clients = &margitv1.AccountClients{Browser: "web3", Cli: "cli"}
	g := archiveGeneration(t, signer, d)
	f.setLive(t, g)
	f.o.ClientChanges = append(f.o.ClientChanges, accounts.ClientChange{Generation: 5, Clients: d.GetClients()})
	ks := fake.New(now)
	f.o.Verifier = signing.NewVerifier(ks, publishKeys(t, ks, signer), nil)
	_, r := f.open(t)
	f.o.Verifier = v
	a := newArchive(t, f.o)

	_, err := a.ReconcileFenced(t.Context(), r)
	checkRejected(t, "listed record missing", err, accounts.ErrRecordLost)
	setRecord(t, f.arch.Store, 5, archiveRecord(t, g))
	_, err = a.ReplayFenced(t.Context())
	wantUnavailable(t, "key lookup after repair", err, errArchiveDown)
	_, err = a.ReconcileFenced(t.Context(), r)
	checkRejected(t, "after repair", err, accounts.ErrRecordLost)
	f.accept(t, g)
	f.checkPuts(t, 0)
}

// A live generation that no replay would accept is refused for good before the
// lookup of a later record, which would fail here.
func TestReconcileFencedInvalidBeforeOutage(t *testing.T) {
	f := newFencedBuckets(t, 5)
	g := f.chain[4]
	g.Intent = archiveGeneration(t, signingtest.NewSigner(t), g.Directory).Intent
	f.setLive(t, g)
	f.o.Verifier = endorsing{signingtest.Verifier(t, fake.New(now))}
	f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(6), Times: 1, Fault: fake.Fail(errArchiveDown)})
	a, r := f.open(t)
	_, err := a.ReconcileFenced(t.Context(), r)
	checkRejected(t, "ReconcileFenced", err, signing.ErrSignature)
	f.checkPuts(t, 0)
}

// The first run exports generation 5 and then fails. If that record disappears,
// the next run must not write it again.
func TestReconcileFencedExportLost(t *testing.T) {
	f := newFencedBuckets(t, 5)
	a, r := f.open(t)
	f.arch.after = func() {
		f.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(1), Times: 1, Fault: fake.Fail(errArchiveDown)})
	}
	wantReconcileError(t, "second replay", a, r, errArchiveDown)
	f.checkPuts(t, 1)

	setRecord(t, f.arch.Store, 5, nil)
	wantReconcileError(t, "record lost", a, r, objectstore.ErrNotFound)
	wantLoadError(t, "record lost", r, objectstore.ErrNotFound)
	f.checkPuts(t, 1)
}

// A live directory that is only old doesn't reject the archive, so the
// repository can use the last generation once it is live again.
func TestReconcileFencedOldLive(t *testing.T) {
	f := newFencedBuckets(t, 3)
	a, r := f.open(t)
	wantReconcileError(t, "first run", a, r, accounts.ErrSuccessor)
	wantReconcileError(t, "retry", a, r, accounts.ErrRollback)
	f.setLive(t, f.chain[3])
	load(t, r)
	f.checkPuts(t, 0)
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
		wantRefused(t, "second replay", f.refuse(t), objectstore.ErrNotFound)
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
