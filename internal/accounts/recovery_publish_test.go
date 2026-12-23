package accounts_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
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
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// recoveryBuckets are a live bucket at the last generation of chain, an archive
// that holds all of chain, and what a Recovery from there to epoch 6 needs. A
// test changes the fields before it calls publish.
type recoveryBuckets struct {
	live  *fake.Store
	arch  *exportStore
	chain []archivedGen

	openFrom, openTo newStore
	repo             accounts.Options
	from, to         accounts.ArchiveOptions
	parent           *margitv1.AccountEpochParent
}

func newRecoveryBuckets(t *testing.T, open newStore, chain []archivedGen) *recoveryBuckets {
	t.Helper()
	b := &recoveryBuckets{live: fake.New(now), chain: chain, openFrom: open, openTo: accounts.NewArchiveStoreV2}
	b.arch, b.from = epochArchive(t, chain)
	setRecords(t, b.arch, chain...)
	for _, g := range chain {
		if d := g.gen.Directory; d.GetMutation() == setClients {
			b.from.ClientChanges = append(b.from.ClientChanges, accounts.ClientChange{Generation: d.GetGeneration(), Clients: d.GetClients()})
		}
	}
	last := b.last()
	overwrite(t, b.live, accounts.Key, last.gen.Envelope)
	overwrite(t, b.live, audit.Prefix+last.gen.Directory.GetEventId(), marshal(t, last.gen.Intent))
	b.parent = evidence(last.gen)

	// The recovery uses the live side of the Repository only, so its archive is
	// one that panics.
	b.repo = accounts.Options{
		Store: b.live, Signer: signingtest.Signer(), Verifier: signingtest.Verifier(t, fake.New(now)),
		Archive: &archive{}, Config: last.c, Now: now,
	}
	b.to = accounts.ArchiveOptions{Store: b.arch, Verifier: b.from.Verifier, Config: last.c}
	b.to.Config.Epoch = id(6)
	b.to.Config.StartGeneration = b.start()
	return b
}

// fromV1 and fromV2 return buckets whose epoch changed the clients in the
// middle. That of fromV2 also has state records.
func fromV1(t *testing.T) *recoveryBuckets {
	t.Helper()
	_, chain := archiveChain(t, directory(recovery), bind, setClients, resign)
	return newRecoveryBuckets(t, accounts.NewArchiveStore, chain)
}

func fromV2(t *testing.T) *recoveryBuckets {
	t.Helper()
	return newRecoveryBuckets(t, accounts.NewArchiveStoreV2, stateChain(t))
}

func evidence(g accounts.Generation) *margitv1.AccountEpochParent {
	sum := sha512.Sum384(g.Envelope)
	return &margitv1.AccountEpochParent{Epoch: g.Directory.GetEpoch(), Generation: g.Directory.GetGeneration(), Sha384: sum[:]}
}

func (b *recoveryBuckets) last() archivedGen { return b.chain[len(b.chain)-1] }

// start returns the first generation of the new epoch.
func (b *recoveryBuckets) start() uint64 { return b.last().gen.Directory.GetGeneration() + 1 }

// newKey returns the archive key of generation gen in the new epoch.
func newKey(gen uint64) string { return fmt.Sprintf("accounts/%s/%s/%020d", id(1), id(6), gen) }

// prepare returns a Recovery whose Repository knows nothing yet.
func (b *recoveryBuckets) prepare(t *testing.T) accounts.Recovery {
	t.Helper()
	repo, err := accounts.New(b.repo)
	if err != nil {
		t.Fatal(err)
	}
	return accounts.Recovery{
		Repo: repo, From: openArchive(t, b.openFrom, b.from), To: openArchive(t, b.openTo, b.to), Parent: b.parent,
	}
}

func (b *recoveryBuckets) publishAs(ctx context.Context, t *testing.T, a wal.Actor) (accounts.Generation, error) {
	t.Helper()
	return b.prepare(t).Publish(ctx, a)
}

func (b *recoveryBuckets) publish(t *testing.T) (accounts.Generation, error) {
	t.Helper()
	return b.publishAs(t.Context(), t, operator)
}

// accept checks that Publish succeeds, that the result continues the last
// generation of chain, and that both buckets hold exactly that result.
func (b *recoveryBuckets) accept(t *testing.T) accounts.Generation {
	t.Helper()
	g, err := b.publish(t)
	if err != nil {
		t.Fatal(err)
	}
	want := proto.CloneOf(b.last().gen.Directory)
	want.SchemaVersion = accounts.SchemaVersion2
	want.Epoch, want.Generation = id(6), b.start()
	want.Mutation, want.PreviousSha384, want.Parent = recovery, nil, evidence(b.last().gen)
	want.WriterToken, want.EventId = g.Directory.GetWriterToken(), g.Directory.GetEventId()
	if !proto.Equal(g.Directory, want) {
		t.Errorf("got %v, want %v", g.Directory, want)
	}
	if !bytes.Equal(read(t, b.live, accounts.Key), g.Envelope) {
		t.Error("another directory is live")
	}
	record, err := accounts.EncodeRecordV2(g)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(t, b.arch.Store, newKey(b.start())), record) {
		t.Error("the archive holds another record")
	}
	got, err := openArchive(t, b.openTo, b.to).ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, g)
	return g
}

// refuse checks that Publish returns no generation, and leaves the live
// directory and the first record of the new epoch as they were.
func (b *recoveryBuckets) refuse(t *testing.T) error {
	t.Helper()
	live, record := read(t, b.live, accounts.Key), read(t, b.arch.Store, newKey(b.start()))
	g, err := b.publish(t)
	if err == nil {
		t.Error("Publish accepted the buckets")
	}
	if g.Directory != nil || g.Envelope != nil || g.Intent != nil {
		t.Errorf("Publish returned generation %d with an error", g.Directory.GetGeneration())
	}
	if !bytes.Equal(read(t, b.live, accounts.Key), live) {
		t.Error("the live directory changed")
	}
	if !bytes.Equal(read(t, b.arch.Store, newKey(b.start())), record) {
		t.Error("the first record of the new epoch changed")
	}
	return err
}

func TestPublishRecovery(t *testing.T) {
	for name, open := range map[string]func(*testing.T) *recoveryBuckets{"version 1": fromV1, "version 2": fromV2} {
		for _, exported := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, parent exported %t", name, exported), func(t *testing.T) {
				b := open(t)
				last := b.last()
				if !exported {
					setRecord(t, b.arch.Store, last.gen.Directory.GetGeneration(), nil)
				}
				g := b.accept(t)
				if !bytes.Equal(getRecord(t, b.arch.Store, last.gen.Directory.GetGeneration()), last.record) {
					t.Error("the archive doesn't hold the parent")
				}
				if n := events(t, b.live); n != 2 {
					t.Errorf("%d events, want those of the parent and the recovery", n)
				}

				// Another run finds the same generation and proposes nothing.
				checkGeneration(t, b.accept(t), g)
				if n := events(t, b.live); n != 2 {
					t.Errorf("%d events after the second run, want 2", n)
				}
			})
		}
	}
}

// No lookahead wraps around at the largest generations. Generation 0 counts as
// known to every Repository, so its absence would pass for a lost record.
func TestPublishRecoveryLargestGeneration(t *testing.T) {
	for _, start := range []uint64{math.MaxUint64 - 1, math.MaxUint64} {
		for _, exported := range []bool{true, false} {
			t.Run(fmt.Sprintf("start %d, parent exported %t", start, exported), func(t *testing.T) {
				d := directory(recovery)
				d.Generation, d.Parent.Generation = start-2, start-3
				_, chain := archiveChain(t, d, bind)
				b := newRecoveryBuckets(t, accounts.NewArchiveStore, chain)
				if !exported {
					setRecord(t, b.arch.Store, start-1, nil)
				}
				for gen := range 2 {
					b.arch.Add(fake.Rule{Op: fake.OpGet, Key: fmt.Sprintf("accounts/*/*/%020d", gen), Fault: fake.Fail(errArchiveDown)})
				}
				b.accept(t)
				b.finish(t)

				// A pod with the new pin can use the result.
				o := b.repo
				o.Archive, o.Config = openArchive(t, b.openTo, b.to), b.to.Config
				pod, err := accounts.NewV2(o)
				if err != nil {
					t.Fatal(err)
				}
				if got := load(t, pod).GetGeneration(); got != start {
					t.Errorf("loaded generation %d, want %d", got, start)
				}
			})
		}
	}
}

// setParent makes g the live directory and record the archived one at its
// generation.
func (b *recoveryBuckets) setParent(t *testing.T, g accounts.Generation, record []byte) {
	t.Helper()
	overwrite(t, b.live, accounts.Key, g.Envelope)
	overwrite(t, b.live, audit.Prefix+g.Directory.GetEventId(), marshal(t, g.Intent))
	setRecord(t, b.arch.Store, g.Directory.GetGeneration(), record)
}

// What the Repository knows about the parent epoch counts, even if the buckets
// and the evidence agree without it.
func TestPublishRecoveryKnownParent(t *testing.T) {
	t.Run("later generation", func(t *testing.T) {
		b := fromV1(t)
		known := b.prepare(t)
		if _, err := known.From.ReconcileFenced(t.Context(), known.Repo); err != nil {
			t.Fatal(err)
		}
		old := b.chain[len(b.chain)-2]
		setRecord(t, b.arch.Store, b.last().gen.Directory.GetGeneration(), nil)
		b.setParent(t, old.gen, old.record)
		b.parent = evidence(old.gen)
		b.to.Config.StartGeneration--

		r := b.prepare(t)
		r.Repo = known.Repo
		n := events(t, b.live)
		_, err := r.Publish(t.Context(), operator)
		wantRefused(t, "Publish", err, accounts.ErrRollback)
		if !bytes.Equal(read(t, b.live, accounts.Key), old.gen.Envelope) || events(t, b.live) != n || b.arch.puts != 0 {
			t.Error("a refused call wrote something")
		}
		if _, err := b.publish(t); err != nil {
			t.Errorf("Repository without that knowledge: %v", err)
		}
	})

	// The audit read would fail, which must not hide the conflict.
	t.Run("another envelope", func(t *testing.T) {
		b := fromV1(t)
		last := b.last()
		other := archiveGeneration(t, signingtest.Signer(), last.gen.Directory)
		b.setParent(t, other, archiveRecord(t, other))
		r := b.prepare(t)
		if _, err := r.From.ReconcileFenced(t.Context(), r.Repo); err != nil {
			t.Fatal(err)
		}
		b.setParent(t, last.gen, last.record)
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: "audit/*", Times: 1, Fault: fake.Fail(errors.New("live bucket down"))})
		_, err := r.Publish(t.Context(), operator)
		checkRejected(t, "Publish", err, accounts.ErrArchiveConflict)
		if !bytes.Equal(read(t, b.live, accounts.Key), last.gen.Envelope) || b.arch.puts != 0 {
			t.Error("a refused call wrote something")
		}
	})

	// The independent digest would also reject the replacement. That alone
	// wouldn't stop a retry after the original parent was put back.
	t.Run("replacement differs from the evidence", func(t *testing.T) {
		b := fromV1(t)
		r := b.prepare(t)
		if _, err := r.From.ReconcileFenced(t.Context(), r.Repo); err != nil {
			t.Fatal(err)
		}
		last := b.last().gen
		other := archiveGeneration(t, signingtest.Signer(), last.Directory)
		overwrite(t, b.live, accounts.Key, other.Envelope)
		_, err := r.Publish(t.Context(), operator)
		checkRejected(t, "replaced", err, accounts.ErrArchiveConflict)

		overwrite(t, b.live, accounts.Key, last.Envelope)
		_, err = r.Publish(t.Context(), operator)
		checkRejected(t, "repaired", err, accounts.ErrArchiveConflict)
		if b.arch.puts != 0 || events(t, b.live) != 1 {
			t.Error("a refused call wrote something")
		}
	})

	t.Run("record lost before a second run", func(t *testing.T) {
		b := fromV1(t)
		last, r := b.last(), b.prepare(t)
		if _, err := r.Publish(t.Context(), operator); err != nil {
			t.Fatal(err)
		}
		gen := last.gen.Directory.GetGeneration()
		setRecord(t, b.arch.Store, gen, nil)
		_, err := r.Publish(t.Context(), operator)
		checkRejected(t, "record lost", err, objectstore.ErrNotFound)
		setRecord(t, b.arch.Store, gen, last.record)
		_, err = r.Publish(t.Context(), operator)
		checkRejected(t, "after repair", err, objectstore.ErrNotFound)
		b.finish(t)
	})
}

// Nothing is signed or written unless the live directory, the archive, the pins
// and the evidence agree.
func TestPublishRecoveryRefuses(t *testing.T) {
	type buckets = recoveryBuckets
	for name, tt := range map[string]struct {
		do   func(t *testing.T, b *buckets)
		want error
	}{
		"no evidence":           {func(_ *testing.T, b *buckets) { b.parent = nil }, accounts.ErrConfig},
		"evidence, other epoch": {func(_ *testing.T, b *buckets) { b.parent.Epoch = id(90) }, accounts.ErrConfig},
		"evidence, other bytes": {func(_ *testing.T, b *buckets) { b.parent.Sha384 = make([]byte, 48) }, accounts.ErrParent},
		"evidence, no digest":   {func(_ *testing.T, b *buckets) { b.parent.Sha384 = nil }, accounts.ErrParent},
		"evidence, earlier generation": {func(_ *testing.T, b *buckets) {
			b.parent = evidence(b.chain[len(b.chain)-2].gen)
			b.to.Config.StartGeneration--
		}, accounts.ErrParent},
		"evidence, other generation": {func(_ *testing.T, b *buckets) {
			b.parent.Generation++
			b.to.Config.StartGeneration++
		}, accounts.ErrParent},

		"live pin, other start":    {func(_ *testing.T, b *buckets) { b.repo.Config.StartGeneration++ }, accounts.ErrConfig},
		"archive pin, other start": {func(_ *testing.T, b *buckets) { b.from.Config.StartGeneration++ }, accounts.ErrConfig},
		"new pin, same epoch":      {func(_ *testing.T, b *buckets) { b.to.Config.Epoch = id(2) }, accounts.ErrConfig},
		"new pin, other start":     {func(_ *testing.T, b *buckets) { b.to.Config.StartGeneration++ }, accounts.ErrConfig},
		"new pin, other directory": {func(_ *testing.T, b *buckets) { b.to.Config.DirectoryID = id(90) }, accounts.ErrConfig},
		"new pin, other issuer":    {func(_ *testing.T, b *buckets) { b.to.Config.Issuer += "/" }, accounts.ErrConfig},
		"new pin, other clients":   {func(_ *testing.T, b *buckets) { b.to.Config.CLIClientID = "cli2" }, accounts.ErrConfig},
		"new epoch of version 1":   {func(_ *testing.T, b *buckets) { b.openTo = accounts.NewArchiveStore }, accounts.ErrConfig},
		"new epoch with a client change": {func(_ *testing.T, b *buckets) {
			b.to.ClientChanges = []accounts.ClientChange{{Generation: b.start() + 1, Clients: b.last().gen.Directory.GetClients()}}
		}, accounts.ErrConfig},

		"no live directory": {func(t *testing.T, b *buckets) {
			t.Helper()
			if err := b.live.Delete(t.Context(), accounts.Key); err != nil {
				t.Fatal(err)
			}
		}, accounts.ErrMissing},
		"live restored from an old copy": {func(t *testing.T, b *buckets) {
			t.Helper()
			overwrite(t, b.live, accounts.Key, b.chain[len(b.chain)-2].gen.Envelope)
		}, accounts.ErrParent},
		"gap in the parent epoch": {func(t *testing.T, b *buckets) {
			t.Helper()
			setRecord(t, b.arch.Store, b.start()-2, nil)
		}, objectstore.ErrNotFound},

		// Only a change by the parent itself can be left out.
		"earlier client change not listed": {func(_ *testing.T, b *buckets) { b.from.ClientChanges = nil }, accounts.ErrMismatch},
		"parent not retained":              {func(_ *testing.T, b *buckets) { b.arch.expired = archiveKey(b.start() - 1) }, accounts.ErrRetention},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV2(t)
			tt.do(t, b)
			wantRefused(t, name, b.refuse(t), tt.want)
			if n := events(t, b.live); n != 1 || b.arch.puts != 0 {
				t.Errorf("%d events and %d archive writes, want only the parent's event", n, b.arch.puts)
			}
		})
	}
}

// The evidence has the digest of the live generation 2, which has no record yet,
// but names generation 3. Reconciliation would export generation 2.
func TestPublishRecoveryUnexportedOtherGeneration(t *testing.T) {
	_, chain := archiveChain(t, directory(initialize), bind)
	b := newRecoveryBuckets(t, accounts.NewArchiveStore, chain)
	setRecord(t, b.arch.Store, 2, nil)
	b.parent.Generation = 3
	b.to.Config.StartGeneration = 4

	wantRefused(t, "Publish", b.refuse(t), accounts.ErrParent)
	if read(t, b.arch.Store, archiveKey(2)) != nil {
		t.Error("exported the live generation")
	}
	if n := events(t, b.live); n != 1 || b.arch.puts != 0 {
		t.Errorf("%d events and %d archive writes, want only the parent's event", n, b.arch.puts)
	}
}

// The parent started its own epoch by a recovery from epoch 5, whose records are
// still in the archive.
func TestPublishRecoveryReusedEpoch(t *testing.T) {
	b := newRecoveryBuckets(t, accounts.NewArchiveStoreV2, stateChain(t)[:1])
	b.to.Config.Epoch = id(5)
	wantRefused(t, "grandparent epoch", b.refuse(t), accounts.ErrRecovery)
	if n := events(t, b.live); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}

// The new epoch is checked before the live write, because a directory that can't
// be exported blocks every account.
func TestPublishRecoveryUsedEpoch(t *testing.T) {
	for i := range uint64(3) {
		b := fromV1(t)
		key := newKey(b.start() + i)
		b.arch.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errArchiveDown)})
		_, err := b.publish(t)
		wantUnavailable(t, key, err, errArchiveDown)
		if !bytes.Equal(read(t, b.live, accounts.Key), b.last().gen.Envelope) {
			t.Errorf("%s: the live directory changed in an outage", key)
		}

		b.arch.hidden = key
		wantRefused(t, key+" behind a delete marker", b.refuse(t), accounts.ErrRetention)
		b.arch.hidden = ""

		overwrite(t, b.arch.Store, key, []byte("other"))
		wantRefused(t, key, b.refuse(t), accounts.ErrArchiveConflict)
		if n := events(t, b.live); n != 1 || b.arch.puts != 0 {
			t.Errorf("%s: %d events and %d archive writes, want only the parent's event", key, n, b.arch.puts)
		}
	}
}

// Version 2 reserves room for state records, and a recovery never drops a
// binding to make some.
func TestPublishRecoveryFull(t *testing.T) {
	full, states := fullV2(t)
	d := directory(recovery)
	d.Bindings = full[:len(states)+1]
	_, chain := archiveChain(t, d)
	b := newRecoveryBuckets(t, accounts.NewArchiveStore, chain)
	wantRefused(t, "one binding over", b.refuse(t), accounts.ErrFull)
	if n := events(t, b.live); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}

// Without a confirmed intent or a trusted signature, the live write isn't sent.
func TestPublishRecoveryBeforeWrite(t *testing.T) {
	boom := errors.New("boom")
	other := signingtest.NewSigner(t)
	ks := fake.New(now)
	onlyOther := signing.NewVerifier(ks, publishKeys(t, ks, other), nil)
	for name, tt := range map[string]struct {
		do   func(b *recoveryBuckets)
		want error
	}{
		"audit write fails": {func(b *recoveryBuckets) {
			b.live.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)})
		}, boom},

		// The first read is that of the parent's intent.
		"audit read fails": {func(b *recoveryBuckets) {
			b.live.Add(fake.Rule{Op: fake.OpGet, Key: "audit/*", Skip: 1, Fault: fake.Fail(boom)})
		}, boom},
		"signer not trusted":            {func(b *recoveryBuckets) { b.repo.Signer = other }, signing.ErrSignature},
		"signer unknown to the archive": {func(b *recoveryBuckets) { b.to.Verifier = onlyOther }, signing.ErrSignature},
	} {
		b := fromV1(t)
		tt.do(b)
		wantRefused(t, name, b.refuse(t), tt.want)
	}

	b := fromV1(t)
	live := read(t, b.live, accounts.Key)
	if _, err := b.publishAs(t.Context(), t, wal.Actor{}); !errors.Is(err, accounts.ErrIntent) {
		t.Errorf("no actor: got %v, want ErrIntent", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.publishAs(ctx, t, operator); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %v, want Canceled", err)
	}
	if !bytes.Equal(read(t, b.live, accounts.Key), live) || events(t, b.live) != 1 {
		t.Error("a refused call wrote something")
	}
}

func TestPublishRecoveryLostReply(t *testing.T) {
	t.Run("landed", func(t *testing.T) {
		b := fromV1(t)
		b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
		b.accept(t)
	})
	t.Run("not landed", func(t *testing.T) {
		b := fromV1(t)
		b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		wantRefused(t, "first run", b.refuse(t), accounts.ErrUnknownOutcome)
		b.accept(t)
	})
	t.Run("landed, and the reread fails", func(t *testing.T) {
		boom := errors.New("boom")
		b := fromV1(t)
		b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})

		// Publish reads the directory once before the write.
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(boom)})
		_, err := b.publish(t)
		if !errors.Is(err, accounts.ErrUnknownOutcome) || !errors.Is(err, boom) {
			t.Errorf("got %v, want ErrUnknownOutcome and boom", err)
		}
		if read(t, b.arch.Store, newKey(b.start())) != nil {
			t.Error("exported an unconfirmed write")
		}
		b.finish(t)
	})
	t.Run("not sent", func(t *testing.T) {
		boom := errors.New("boom")
		b := fromV1(t)
		b.live.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Fault: fake.Fail(boom)})
		err := b.refuse(t)
		if !errors.Is(err, boom) || errors.Is(err, accounts.ErrUnknownOutcome) {
			t.Errorf("got %v, want boom with a known outcome", err)
		}
	})
}

// finish checks that another run adopts the generation that is already live.
func (b *recoveryBuckets) finish(t *testing.T) {
	t.Helper()
	live, n := read(t, b.live, accounts.Key), events(t, b.live)
	if g := b.accept(t); !bytes.Equal(g.Envelope, live) {
		t.Error("the second run published another generation")
	}
	if got := events(t, b.live); got != n {
		t.Errorf("%d events after the second run, want %d", got, n)
	}
}

// lateStore keeps the first write of the directory back and loses its reply.
// late then delivers it. before runs ahead of every later write, and afterGet
// once, after the next read of the directory.
type lateStore struct {
	*fake.Store
	late             func() error
	before, afterGet func()
}

func (s *lateStore) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, version)
	if f := s.afterGet; f != nil && key == accounts.Key {
		s.afterGet = nil
		f()
	}
	return o, err
}

func (s *lateStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != accounts.Key {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	if s.late != nil {
		if s.before != nil {
			s.before()
		}
		return s.Store.Put(ctx, key, body, size, cond)
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	s.late = func() error {
		_, err := s.Store.Put(context.WithoutCancel(ctx), key, bytes.NewReader(b), size, cond)
		return err
	}
	return "", objectstore.ErrUnknownOutcome
}

// Both writes name the version of the parent, so only one of them can land.
func TestPublishRecoveryLateWrite(t *testing.T) {
	// A reread of the live directory would fail with another error for each
	// version of the parent.
	for version, open := range map[string]func(*testing.T) *recoveryBuckets{"version 1": fromV1, "version 2": fromV2} {
		for name, at := range map[string]func(st *lateStore, deliver func()){
			"after the second run's first read": func(st *lateStore, deliver func()) { st.afterGet = deliver },
			"before the second write":           func(st *lateStore, deliver func()) { st.before = deliver },
		} {
			t.Run(name+", "+version, func(t *testing.T) {
				b := open(t)
				st := &lateStore{Store: b.live}
				b.repo.Store = st
				wantRefused(t, "first run", b.refuse(t), accounts.ErrUnknownOutcome)
				at(st, func() {
					if err := st.late(); err != nil {
						t.Errorf("late write: %v", err)
					}
				})
				if _, err := b.publish(t); !errors.Is(err, accounts.ErrConflict) {
					t.Errorf("second run: got %v, want ErrConflict", err)
				}
				if read(t, b.arch.Store, newKey(b.start())) != nil {
					t.Error("exported a generation that lost")
				}
				b.finish(t)
			})
		}
	}
	t.Run("after the second write", func(t *testing.T) {
		b := fromV1(t)
		st := &lateStore{Store: b.live}
		b.repo.Store = st
		wantRefused(t, "first run", b.refuse(t), accounts.ErrUnknownOutcome)
		b.accept(t)
		if err := st.late(); !errors.Is(err, objectstore.ErrPreconditionFailed) {
			t.Errorf("late write: got %v, want ErrPreconditionFailed", err)
		}
		b.finish(t)
	})
}

// edited returns the first generation of chain with one change. A trusted key
// signed it, even if the change makes it invalid.
func (b *recoveryBuckets) edited(t *testing.T, change func(d *margitv1.AccountDirectory)) []byte {
	t.Helper()
	d := proto.CloneOf(b.chain[0].gen.Directory)
	change(d)
	return marshal(t, envelope(t, marshal(t, d)))
}

// A write that breaks the fence is never overwritten. Each of these directories
// is valid, so it is a conflict whatever epoch and clients it has.
func TestPublishRecoveryBrokenFence(t *testing.T) {
	type dir = margitv1.AccountDirectory
	for name, change := range map[string]func(d *dir){
		"older generation with other clients": func(*dir) {},
		"other epoch":                         func(d *dir) { d.Epoch = id(90) },
		"other epoch of version 2":            func(d *dir) { d.Epoch, d.SchemaVersion = id(90), accounts.SchemaVersion2 },
		"other issuer":                        func(d *dir) { d.Issuer += "/" },
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			other := b.edited(t, change)
			b.repo.Store = &interrupted{Store: b.live, before: func() { overwrite(t, b.live, accounts.Key, other) }}
			_, err := b.publish(t)
			wantRefused(t, "publish", err, accounts.ErrConflict)
			if !bytes.Equal(read(t, b.live, accounts.Key), other) {
				t.Error("overwrote the other directory")
			}
			if read(t, b.arch.Store, newKey(b.start())) != nil {
				t.Error("exported a generation that lost")
			}
		})
	}
}

// A live directory that doesn't verify is no result of another run, so it isn't
// reported as a conflict.
func TestPublishRecoveryCorruptReread(t *testing.T) {
	type dir = margitv1.AccountDirectory
	edit := func(change func(d *dir)) func(*testing.T, *recoveryBuckets) []byte {
		return func(t *testing.T, b *recoveryBuckets) []byte {
			t.Helper()
			return b.edited(t, change)
		}
	}
	for name, tt := range map[string]struct {
		live func(t *testing.T, b *recoveryBuckets) []byte
		want error
	}{
		"corrupt": {func(*testing.T, *recoveryBuckets) []byte { return []byte("other") }, accounts.ErrCorrupt},
		"untrusted": {func(t *testing.T, b *recoveryBuckets) []byte {
			t.Helper()
			return archiveGeneration(t, signingtest.NewSigner(t), b.chain[0].gen.Directory).Envelope
		}, signing.ErrSignature},

		"version 1 without a writer token": {edit(func(d *dir) { d.WriterToken = nil }), accounts.ErrCorrupt},
		"version 3":                        {edit(func(d *dir) { d.SchemaVersion = 3 }), accounts.ErrSchemaVersion},

		// These also differ from both configurations, which must not hide that they
		// are invalid.
		"version 1 without clients": {edit(func(d *dir) { d.Clients = nil }), accounts.ErrCorrupt},
		"version 1, invalid issuer": {edit(func(d *dir) { d.Issuer = "http://idp.example" }), accounts.ErrCorrupt},
		"other epoch without clients": {edit(func(d *dir) {
			d.Epoch, d.SchemaVersion, d.Clients = id(90), accounts.SchemaVersion2, nil
		}), accounts.ErrCorrupt},
		"other epoch, invalid issuer": {edit(func(d *dir) {
			d.Epoch, d.SchemaVersion, d.Issuer = id(90), accounts.SchemaVersion2, ""
		}), accounts.ErrCorrupt},

		// The pins rule these out, although their clients differ too.
		"parent epoch in version 2": {edit(func(d *dir) { d.SchemaVersion = accounts.SchemaVersion2 }), accounts.ErrSchemaVersion},
		"new epoch in version 1":    {edit(func(d *dir) { d.Epoch = id(6) }), accounts.ErrSchemaVersion},
		"new epoch, other start": {edit(func(d *dir) {
			d.Epoch, d.SchemaVersion = id(6), accounts.SchemaVersion2
		}), accounts.ErrMismatch},
		"parent epoch, second start": {edit(func(d *dir) {
			d.Generation++
			d.Parent.Generation++
		}), accounts.ErrMismatch},
	} {
		for _, lost := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, landed and reply lost %t", name, lost), func(t *testing.T) {
				b := fromV1(t)
				bad := tt.live(t, b)
				replace := func() { overwrite(t, b.live, accounts.Key, bad) }
				st := &interrupted{Store: b.live, before: replace}
				if lost {
					st.before, st.after = nil, replace
				}
				b.repo.Store = st
				_, err := b.publish(t)
				wantRefused(t, "first run", err, tt.want)
				if !errors.Is(err, accounts.ErrUnknownOutcome) || errors.Is(err, accounts.ErrConflict) {
					t.Errorf("first run: got %v, want ErrUnknownOutcome without ErrConflict", err)
				}
				wantRefused(t, "second run", b.refuse(t), tt.want)
				if read(t, b.arch.Store, newKey(b.start())) != nil {
					t.Error("exported a generation that lost")
				}
			})
		}
	}
}

// changedV1 and changedV2 return buckets whose parent changed the clients.
func changedV1(t *testing.T) *recoveryBuckets {
	t.Helper()
	_, chain := archiveChain(t, directory(recovery), bind, setClients)
	return newRecoveryBuckets(t, accounts.NewArchiveStore, chain)
}

func changedV2(t *testing.T) *recoveryBuckets {
	t.Helper()
	return newRecoveryBuckets(t, accounts.NewArchiveStoreV2, stateChain(t)[:clientChangeV2+1])
}

// landingStore calls land once, after the first read of key.
type landingStore struct {
	*exportStore
	key  string
	land func()
}

func (s *landingStore) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	o, err := s.exportStore.Get(ctx, key, version)
	if land := s.land; land != nil && key == s.key {
		s.land = nil
		land()
	}
	return o, err
}

// An export of the parent by an earlier run can land at any point of the replay.
// ClientChanges has to leave the change out, because it had no record before.
func TestPublishRecoveryLateParentExport(t *testing.T) {
	for version, open := range map[string]func(*testing.T) *recoveryBuckets{"version 1": changedV1, "version 2": changedV2} {
		for name, back := range map[string]uint64{"before the replay reads it": 1, "after the replay found none": 0} {
			t.Run(version+", "+name, func(t *testing.T) {
				b := open(t)
				gen := b.start() - 1
				b.from.ClientChanges = nil
				setRecord(t, b.arch.Store, gen, nil)
				st := &landingStore{exportStore: b.arch, key: archiveKey(gen - back)}
				st.land = func() { setRecord(t, b.arch.Store, gen, b.last().record) }
				b.from.Store = st

				b.accept(t)
				if st.land != nil {
					t.Error("the late export never landed")
				}
				if !bytes.Equal(getRecord(t, b.arch.Store, gen), b.last().record) {
					t.Error("the archive doesn't hold the parent")
				}
			})
		}
	}
}

// The first run exports a parent that changed the clients, and then fails. The
// next one finds a record that ClientChanges had to leave out until then.
func TestPublishRecoveryClientChangeRetry(t *testing.T) {
	for version, open := range map[string]func(*testing.T) *recoveryBuckets{"version 1": changedV1, "version 2": changedV2} {
		for name, landed := range map[string]bool{"export lost": true, "live write lost": false} {
			for _, listed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, listed %t", version, name, listed), func(t *testing.T) {
					b := open(t)
					changes, gen := b.from.ClientChanges, b.start()-1
					b.from.ClientChanges = nil
					setRecord(t, b.arch.Store, gen, nil)

					st, key, want := b.live, accounts.Key, accounts.ErrUnknownOutcome
					if landed {
						st, key, want = b.arch.Store, newKey(b.start()), accounts.ErrArchive
					}
					st.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
					if _, err := b.publish(t); !errors.Is(err, want) {
						t.Fatalf("first run: got %v, want %v", err, want)
					}
					if !bytes.Equal(getRecord(t, b.arch.Store, gen), b.last().record) {
						t.Fatal("the first run didn't export the parent")
					}
					if listed {
						b.from.ClientChanges = changes
					}

					b.arch.hidden = archiveKey(gen)
					wantRefused(t, "parent behind a delete marker", b.refuse(t), accounts.ErrRetention)
					b.arch.hidden = ""

					if !landed {
						b.accept(t)
					}
					b.finish(t)
				})
			}
		}
	}
}

// ClientChanges lists the parent, so its record existed. If it is missing, no run
// writes it again.
func TestPublishRecoveryListedParentLost(t *testing.T) {
	for version, open := range map[string]func(*testing.T) *recoveryBuckets{"version 1": changedV1, "version 2": changedV2} {
		for name, resumed := range map[string]bool{"first run": false, "new epoch already live": true} {
			t.Run(version+", "+name, func(t *testing.T) {
				b := open(t)
				if resumed {
					b.accept(t)
				}
				gen, puts, n := b.start()-1, b.arch.puts, events(t, b.live)
				setRecord(t, b.arch.Store, gen, nil)

				err := b.refuse(t)
				wantRefused(t, "Publish", err, accounts.ErrMismatch)
				wantRefused(t, "Publish", err, accounts.ErrRecordLost)
				if read(t, b.arch.Store, archiveKey(gen)) != nil || b.arch.puts != puts {
					t.Error("wrote to the archive")
				}
				if got := events(t, b.live); got != n {
					t.Errorf("%d events, want %d", got, n)
				}
			})
		}
	}
}

// Once the archive accepted or returned the first record of the new epoch, or
// refused to overwrite it, its absence is a loss.
func TestPublishRecoveryLostAfterExport(t *testing.T) {
	for name, tt := range map[string]struct {
		refused, resumed bool

		// reads is how often the record is read before it is gone.
		reads int
	}{
		"created":                            {false, false, 2},
		"412 with the same record":           {true, false, 3},
		"found and compared, then no record": {false, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			key := newKey(b.start())
			if tt.resumed {
				b.accept(t)
			}
			puts := b.arch.puts
			if tt.refused {
				b.arch.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.FailAfter(objectstore.ErrPreconditionFailed)})
			}
			b.arch.Add(fake.Rule{Op: fake.OpGet, Key: key, Skip: tt.reads, Fault: fake.Fail(objectstore.ErrNotFound)})

			g, err := b.publish(t)
			for _, want := range []error{accounts.ErrArchive, accounts.ErrRecordLost, objectstore.ErrNotFound} {
				wantRefused(t, "Publish", err, want)
			}
			if g.Directory != nil {
				t.Error("Publish returned a generation with an error")
			}
			want := puts + 1
			if tt.resumed {
				want = puts
			}
			if b.arch.puts != want {
				t.Errorf("%d archive writes, want %d", b.arch.puts, want)
			}
		})
	}
}

// After the live write, an outage leaves a generation without a confirmed record,
// and another run of the same Recovery completes it. The Repository would refuse
// the parent epoch then if it had counted a record of the new one.
func TestPublishRecoveryIncompleteArchive(t *testing.T) {
	start := fromV1(t).start()
	for name, rule := range map[string]fake.Rule{
		"export lost": {Op: fake.OpPut, Key: newKey(start), Fault: fake.Fail(objectstore.ErrUnknownOutcome)},

		// The first read of each key comes before the live write.
		"look ahead fails":         {Op: fake.OpGet, Key: newKey(start + 1), Skip: 1, Fault: fake.Fail(errArchiveDown)},
		"read before export fails": {Op: fake.OpGet, Key: newKey(start), Skip: 1, Fault: fake.Fail(errArchiveDown)},
		"read back fails":          {Op: fake.OpGet, Key: newKey(start), Skip: 2, Fault: fake.Fail(errArchiveDown)},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			rule.Times = 1
			b.arch.Add(rule)
			r := b.prepare(t)
			_, err := r.Publish(t.Context(), operator)
			wantUnavailable(t, name, err, accounts.ErrArchive)

			live := read(t, b.live, accounts.Key)
			g, err := r.Publish(t.Context(), operator)
			if err != nil {
				t.Fatalf("same Recovery: %v", err)
			}
			if !bytes.Equal(g.Envelope, live) {
				t.Error("the same Recovery published another generation")
			}
			b.finish(t)
		})
	}
	t.Run("export reply lost", func(t *testing.T) {
		b := fromV1(t)
		b.arch.Add(fake.Rule{Op: fake.OpPut, Key: newKey(start), Times: 1, Fault: fake.DropResponse()})
		b.accept(t)
	})
}

// These need a broken fence or a bucket without a default retention, and another
// run doesn't repair them.
func TestPublishRecoveryArchiveRefused(t *testing.T) {
	check := func(name string, err, want error) {
		t.Helper()
		wantRefused(t, name, err, want)
		wantRefused(t, name, err, accounts.ErrArchive)
	}

	b := fromV1(t)
	key := newKey(b.start())
	b.arch.before = func() { overwrite(t, b.arch.Store, key, []byte("other")) }
	_, err := b.publish(t)
	check("another record lands first", err, accounts.ErrArchiveConflict)
	b.arch.before = nil
	check("another record, second run", b.refuse(t), accounts.ErrArchiveConflict)

	b = fromV1(t)
	b.arch.expired = key
	_, err = b.publish(t)
	check("record not retained", err, accounts.ErrRetention)
	check("record not retained, second run", b.refuse(t), accounts.ErrRetention)

	// The store would accept a write on top of the delete marker.
	b = fromV1(t)
	b.accept(t)
	if err := b.arch.Delete(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	b.arch.hidden = key
	puts := b.arch.puts
	check("record behind a delete marker, second run", b.refuse(t), accounts.ErrRetention)
	if b.arch.puts != puts {
		t.Error("wrote on top of a delete marker")
	}

	// refuse also checks that the second run exports nothing.
	for i := uint64(1); i <= 2; i++ {
		b = fromV1(t)
		b.arch.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		_, err = b.publish(t)
		wantUnavailable(t, "export lost", err, accounts.ErrArchive)
		overwrite(t, b.arch.Store, newKey(b.start()+i), []byte("other"))
		check("later record", b.refuse(t), accounts.ErrArchiveConflict)
	}
}

// The first read of another record is a conflict, even if every later read
// returns the expected one.
func TestPublishRecoveryFirstReadConflict(t *testing.T) {
	b := fromV1(t)
	b.accept(t)
	key := newKey(b.start())
	record := read(t, b.arch.Store, key)
	overwrite(t, b.arch.Store, key, []byte("other"))
	st := &landingStore{exportStore: b.arch, key: key}
	st.land = func() { overwrite(t, b.arch.Store, key, record) }
	b.to.Store = st

	puts := b.arch.puts
	r := b.prepare(t)
	g, err := r.Publish(t.Context(), operator)
	checkRejected(t, "Publish", err, accounts.ErrArchiveConflict)
	if g.Directory != nil || g.Envelope != nil || g.Intent != nil {
		t.Error("Publish returned a generation with an error")
	}
	if st.land != nil {
		t.Error("Publish never read the record")
	}

	// The archive holds the expected record again.
	_, err = r.Publish(t.Context(), operator)
	checkRejected(t, "same Recovery", err, accounts.ErrArchiveConflict)
	if b.arch.puts != puts {
		t.Error("Publish wrote to the archive")
	}
	b.finish(t)
}

// The replay finds another valid record than the read before it did. The outage of
// the next read must not hide that.
func TestPublishRecoveryReplayConflict(t *testing.T) {
	b := fromV1(t)
	g := b.accept(t)
	key := newKey(b.start())
	record := read(t, b.arch.Store, key)
	other, err := accounts.EncodeRecordV2(archiveGeneration(t, signingtest.Signer(), g.Directory))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(other, record) {
		t.Fatal("both records have the same bytes")
	}
	st := &landingStore{exportStore: b.arch, key: key}
	st.land = func() { overwrite(t, b.arch.Store, key, other) }
	b.to.Store = st

	// The first read of this key is the look ahead before the export.
	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: newKey(b.start() + 1), Skip: 1, Times: 1, Fault: fake.Fail(errArchiveDown)})

	puts, r := b.arch.puts, b.prepare(t)
	_, err = r.Publish(t.Context(), operator)
	checkRejected(t, "Publish", err, accounts.ErrArchiveConflict)
	if st.land != nil {
		t.Error("Publish never read the record")
	}

	overwrite(t, b.arch.Store, key, record)
	_, err = r.Publish(t.Context(), operator)
	checkRejected(t, "repaired", err, accounts.ErrArchiveConflict)
	if b.arch.puts != puts {
		t.Error("Publish wrote to the archive")
	}
}

// The replay finds a record signed by a trusted key that isn't cached yet, and the
// key set is unavailable. The bytes alone prove the conflict.
func TestPublishRecoveryReplayConflictKeyOutage(t *testing.T) {
	b := fromV1(t)
	g := b.accept(t)
	key := newKey(b.start())
	record := read(t, b.arch.Store, key)
	v, signer := uncachedKey(t)
	other, err := accounts.EncodeRecordV2(archiveGeneration(t, signer, g.Directory))
	if err != nil {
		t.Fatal(err)
	}
	st := &landingStore{exportStore: b.arch, key: key}
	st.land = func() { overwrite(t, b.arch.Store, key, other) }
	b.to.Store, b.to.Verifier = st, v

	puts, r := b.arch.puts, b.prepare(t)
	_, err = r.Publish(t.Context(), operator)
	checkRejected(t, "Publish", err, accounts.ErrArchiveConflict)
	if st.land != nil {
		t.Error("Publish never read the record")
	}

	// Without a generation to compare, the replay needs the key.
	_, err = openArchive(t, b.openTo, b.to).ReplayFenced(t.Context())
	wantUnavailable(t, "ReplayFenced", err, errArchiveDown)

	overwrite(t, b.arch.Store, key, record)
	_, err = r.Publish(t.Context(), operator)
	checkRejected(t, "repaired", err, accounts.ErrArchiveConflict)
	if b.arch.puts != puts {
		t.Error("Publish wrote to the archive")
	}
}

// An attempt confirms the first record and then ends in an outage. The same
// Recovery then refuses another valid generation for good, even if both buckets
// hold it and the next read would fail.
func TestPublishRecoveryRetryOtherGeneration(t *testing.T) {
	for name, tt := range map[string]struct {
		// other returns a valid generation that differs from the confirmed one.
		other func(t *testing.T, g accounts.Generation) accounts.Generation

		// down returns the archive key that is read after the comparison.
		down func(b *recoveryBuckets) string
	}{
		"another recovery": {
			func(t *testing.T, g accounts.Generation) accounts.Generation {
				t.Helper()
				d := proto.CloneOf(g.Directory)
				d.WriterToken, d.EventId = bytes.Repeat([]byte{200}, 16), id(80)
				return archiveGeneration(t, signingtest.Signer(), d)
			},
			func(b *recoveryBuckets) string { return archiveKey(b.start() - 1) },
		},
		"another intent": {
			func(t *testing.T, g accounts.Generation) accounts.Generation {
				t.Helper()
				g.Intent = editIntent(t, g, func(e *margitv1.AuditEvent) { e.Actor = "mallory" })
				return g
			},
			func(b *recoveryBuckets) string { return newKey(b.start() + 1) },
		},
	} {
		for _, published := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, record found %t", name, published), func(t *testing.T) {
				b := fromV1(t)

				// The lookup of the end of the epoch comes after one look ahead, or two
				// if this attempt also does the live write.
				skip := 2
				if published {
					b.accept(t)
					skip = 1
				}
				b.arch.Add(fake.Rule{Op: fake.OpGet, Key: newKey(b.start() + 1), Skip: skip, Times: 1, Fault: fake.Fail(errArchiveDown)})
				r := b.prepare(t)
				_, err := r.Publish(t.Context(), operator)
				wantUnavailable(t, "outage", err, errArchiveDown)
				confirmed, err := openArchive(t, b.openTo, b.to).ReplayFenced(t.Context())
				if err != nil {
					t.Fatal(err)
				}

				set := func(g accounts.Generation) {
					t.Helper()
					record, err := accounts.EncodeRecordV2(g)
					if err != nil {
						t.Fatal(err)
					}
					overwrite(t, b.live, accounts.Key, g.Envelope)
					overwrite(t, b.live, audit.Prefix+g.Directory.GetEventId(), marshal(t, g.Intent))
					overwrite(t, b.arch.Store, newKey(b.start()), record)
				}
				set(tt.other(t, confirmed))

				// A Repository without that knowledge accepts the other generation.
				b.finish(t)

				puts := b.arch.puts
				b.arch.Add(fake.Rule{Op: fake.OpGet, Key: tt.down(b), Times: 1, Fault: fake.Fail(errArchiveDown)})
				_, err = r.Publish(t.Context(), operator)
				checkRejected(t, "replaced", err, accounts.ErrArchiveConflict)

				set(confirmed)
				_, err = r.Publish(t.Context(), operator)
				checkRejected(t, "repaired", err, accounts.ErrArchiveConflict)
				if b.arch.puts != puts {
					t.Error("a refused call wrote to the archive")
				}
			})
		}
	}
}

// A signed replacement can fail the epoch, client or intent check. That failure
// must not hide that the live bucket changed after confirmation.
func TestPublishRecoveryRetryConflictingIdentity(t *testing.T) {
	type dir = margitv1.AccountDirectory
	replaceDirectory := func(change func(*dir)) func(*testing.T, *recoveryBuckets, accounts.Generation) {
		return func(t *testing.T, b *recoveryBuckets, g accounts.Generation) {
			t.Helper()
			d := proto.CloneOf(g.Directory)
			change(d)
			overwrite(t, b.live, accounts.Key, archiveGeneration(t, signingtest.Signer(), d).Envelope)
		}
	}
	for name, replace := range map[string]func(t *testing.T, b *recoveryBuckets, g accounts.Generation){
		"version 1": replaceDirectory(func(d *dir) { d.SchemaVersion = accounts.SchemaVersion }),
		"resign at epoch start": replaceDirectory(func(d *dir) {
			d.Mutation, d.Parent, d.PreviousSha384 = resign, nil, make([]byte, sha512.Size384)
		}),
		"other clients": replaceDirectory(func(d *dir) { d.Clients.Browser = "other" }),
		"other issuer":  replaceDirectory(func(d *dir) { d.Issuer += "/" }),
		"other writer token": func(t *testing.T, b *recoveryBuckets, g accounts.Generation) {
			t.Helper()
			intent := editIntent(t, g, func(e *margitv1.AuditEvent) {
				e.GetAccountDirectoryIntent().WriterToken[0] ^= 1
			})
			overwrite(t, b.live, audit.Prefix+g.Directory.GetEventId(), marshal(t, intent))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			g := b.accept(t)
			r := b.prepare(t)
			b.arch.Add(fake.Rule{Op: fake.OpGet, Key: newKey(b.start() + 1), Skip: 1, Times: 1, Fault: fake.Fail(errArchiveDown)})
			_, err := r.Publish(t.Context(), operator)
			wantUnavailable(t, "after confirmation", err, errArchiveDown)

			replace(t, b, g)
			_, err = r.Publish(t.Context(), operator)
			checkRejected(t, "replaced", err, accounts.ErrArchiveConflict)
			overwrite(t, b.live, accounts.Key, g.Envelope)
			overwrite(t, b.live, audit.Prefix+g.Directory.GetEventId(), marshal(t, g.Intent))
			_, err = r.Publish(t.Context(), operator)
			checkRejected(t, "repaired", err, accounts.ErrArchiveConflict)
			b.finish(t)
		})
	}
}

// An attempt that ends in an outage still learned that the record exists. If the
// record is gone at the next attempt, the same Recovery never writes it again, even
// if the parent was put back as the live directory.
func TestPublishRecoveryRetryLostRecord(t *testing.T) {
	// down fails one read of the first record, after skip others.
	down := func(skip int) func(*recoveryBuckets) {
		return func(b *recoveryBuckets) {
			b.arch.Add(fake.Rule{Op: fake.OpGet, Key: newKey(b.start()), Skip: skip, Times: 1, Fault: fake.Fail(errArchiveDown)})
		}
	}
	for name, tt := range map[string]struct {
		published bool
		fault     func(b *recoveryBuckets)
	}{
		"created, then the replay fails": {false, down(2)},
		"412, then the read fails": {false, func(b *recoveryBuckets) {
			b.arch.Add(fake.Rule{Op: fake.OpPut, Key: newKey(b.start()), Times: 1, Fault: fake.FailAfter(objectstore.ErrPreconditionFailed)})
			down(2)(b)
		}},
		"found and compared, then the replay fails": {true, down(1)},
		"found, then its retention lookup fails":    {true, func(b *recoveryBuckets) { b.arch.cut = newKey(b.start()) }},
	} {
		for _, restored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, parent restored %t", name, restored), func(t *testing.T) {
				b := fromV1(t)
				if tt.published {
					b.accept(t)
				}
				tt.fault(b)
				r := b.prepare(t)
				_, err := r.Publish(t.Context(), operator)
				wantUnavailable(t, "outage", err, errArchiveDown)

				key := newKey(b.start())
				record := read(t, b.arch.Store, key)
				if record == nil {
					t.Fatal("the archive has no record to lose")
				}
				if err := b.arch.Delete(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				if restored {
					overwrite(t, b.live, accounts.Key, b.last().gen.Envelope)
				}
				live, puts, n := read(t, b.live, accounts.Key), b.arch.puts, events(t, b.live)

				_, err = r.Publish(t.Context(), operator)
				checkRejected(t, "record lost", err, accounts.ErrRecordLost)
				if read(t, b.arch.Store, key) != nil {
					t.Error("exported the lost record again")
				}
				overwrite(t, b.arch.Store, key, record)
				_, err = r.Publish(t.Context(), operator)
				checkRejected(t, "repaired", err, accounts.ErrRecordLost)
				if !bytes.Equal(read(t, b.live, accounts.Key), live) || b.arch.puts != puts || events(t, b.live) != n {
					t.Error("a refused call wrote something")
				}
			})
		}
	}
}

// Once the archive of the new epoch refuses for good, the same Recovery stays
// refused after a repair. Only one with a new Repository can go on.
func TestPublishRecoveryStaysRefused(t *testing.T) {
	// put returns a damage that puts another record at generation start+i.
	put := func(i uint64) func(*testing.T, *recoveryBuckets) {
		return func(t *testing.T, b *recoveryBuckets) {
			t.Helper()
			overwrite(t, b.arch.Store, newKey(b.start()+i), []byte("other"))
		}
	}
	hide := func(i uint64) func(*testing.T, *recoveryBuckets) {
		return func(_ *testing.T, b *recoveryBuckets) { b.arch.hidden = newKey(b.start() + i) }
	}

	// cut is put, but the lookup of the record's retention fails once.
	cut := func(i uint64) func(*testing.T, *recoveryBuckets) {
		return func(t *testing.T, b *recoveryBuckets) {
			t.Helper()
			put(i)(t, b)
			b.arch.cut = newKey(b.start() + i)
		}
	}
	for name, tt := range map[string]struct {
		published bool
		damage    func(t *testing.T, b *recoveryBuckets)
		want      error
	}{
		"another record":                       {true, put(0), accounts.ErrArchiveConflict},
		"delete marker":                        {true, hide(0), accounts.ErrRetention},
		"later record":                         {true, put(1), accounts.ErrArchiveConflict},
		"later delete marker":                  {true, hide(1), accounts.ErrRetention},
		"another record before the live write": {false, put(0), accounts.ErrArchiveConflict},
		"delete marker before the live write":  {false, hide(0), accounts.ErrRetention},

		"later record, retention lookup fails":                         {true, cut(1), accounts.ErrArchiveConflict},
		"another record before the live write, retention lookup fails": {false, cut(0), accounts.ErrArchiveConflict},
		"later record before the live write, retention lookup fails":   {false, cut(1), accounts.ErrArchiveConflict},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			if tt.published {
				b.accept(t)
			}
			keys := []string{newKey(b.start()), newKey(b.start() + 1)}
			before := [][]byte{read(t, b.arch.Store, keys[0]), read(t, b.arch.Store, keys[1])}
			live, puts, n := read(t, b.live, accounts.Key), b.arch.puts, events(t, b.live)

			tt.damage(t, b)
			r := b.prepare(t)
			_, err := r.Publish(t.Context(), operator)
			checkRejected(t, "damaged", err, tt.want)

			b.arch.hidden = ""
			for i, key := range keys {
				if err := b.arch.Delete(t.Context(), key); err != nil {
					t.Fatal(err)
				}
				if before[i] != nil {
					overwrite(t, b.arch.Store, key, before[i])
				}
			}
			_, err = r.Publish(t.Context(), operator)
			checkRejected(t, "repaired", err, tt.want)
			if !bytes.Equal(read(t, b.live, accounts.Key), live) || b.arch.puts != puts || events(t, b.live) != n {
				t.Error("a refused call wrote something")
			}
			b.accept(t)
		})
	}
}

// A live directory of the new epoch is adopted only if it is the recovery of the
// confirmed parent.
func TestPublishRecoveryResumeRefuses(t *testing.T) {
	for name, tt := range map[string]struct {
		do   func(t *testing.T, b *recoveryBuckets, g accounts.Generation)
		want error
	}{
		"later generation": {func(t *testing.T, b *recoveryBuckets, g accounts.Generation) {
			t.Helper()
			overwrite(t, b.live, accounts.Key, archiveGeneration(t, signingtest.Signer(), successor(g.Directory, g.Envelope, resign)).Envelope)
		}, accounts.ErrRecovery},
		"binding dropped": {func(t *testing.T, b *recoveryBuckets, g accounts.Generation) {
			t.Helper()
			d := proto.CloneOf(g.Directory)
			d.Bindings = d.GetBindings()[1:]
			overwrite(t, b.live, accounts.Key, archiveGeneration(t, signingtest.Signer(), d).Envelope)
		}, accounts.ErrRecovery},
		"no intent": {func(t *testing.T, b *recoveryBuckets, g accounts.Generation) {
			t.Helper()
			if err := b.live.Delete(t.Context(), audit.Prefix+g.Directory.GetEventId()); err != nil {
				t.Fatal(err)
			}
		}, objectstore.ErrNotFound},
		"parent record lost": {func(t *testing.T, b *recoveryBuckets, _ accounts.Generation) {
			t.Helper()
			setRecord(t, b.arch.Store, b.start()-1, nil)
		}, accounts.ErrParent},
		"parent record behind a delete marker": {func(_ *testing.T, b *recoveryBuckets, _ accounts.Generation) {
			b.arch.hidden = archiveKey(b.start() - 1)
		}, accounts.ErrRetention},

		// The parent is a later generation, so it matches this live pin too.
		"live pin, other start": {func(_ *testing.T, b *recoveryBuckets, _ accounts.Generation) {
			b.repo.Config.StartGeneration++
		}, accounts.ErrConfig},
		"archive pin, other start": {func(_ *testing.T, b *recoveryBuckets, _ accounts.Generation) {
			b.from.Config.StartGeneration++
		}, accounts.ErrConfig},
	} {
		t.Run(name, func(t *testing.T) {
			b := fromV1(t)
			g := b.accept(t)
			if err := b.arch.Delete(t.Context(), newKey(b.start())); err != nil {
				t.Fatal(err)
			}
			tt.do(t, b, g)
			n := events(t, b.live)
			wantRefused(t, name, b.refuse(t), tt.want)
			if got := events(t, b.live); got != n {
				t.Errorf("%d events, want %d", got, n)
			}
		})
	}
}
