package accounts_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
)

type newStore func(accounts.ArchiveOptions) (*accounts.ArchiveStore, error)

// clientChangeV2 is the index of the client change in stateChain.
const clientChangeV2 = 4

// epochArchive returns an empty archive for the epoch of chain that counts its
// writes.
func epochArchive(t *testing.T, chain []archivedGen) (*exportStore, accounts.ArchiveOptions) {
	t.Helper()
	st := &exportStore{retainedStore: &retainedStore{Store: fake.New(now), t: t}}
	return st, accounts.ArchiveOptions{Store: st, Verifier: signingtest.Verifier(t, fake.New(now)), Config: chain[0].c}
}

func openArchive(t *testing.T, open newStore, o accounts.ArchiveOptions) *accounts.ArchiveStore {
	t.Helper()
	a, err := open(o)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// setRecords replaces the records at the generations of chain.
func setRecords(t *testing.T, st *exportStore, chain ...archivedGen) {
	t.Helper()
	for _, g := range chain {
		setRecord(t, st.Store, g.gen.Directory.GetGeneration(), g.record)
	}
}

// reconcileLive reconciles a with a live bucket that holds live and fails the
// test on a write.
func reconcileLive(t *testing.T, a *accounts.ArchiveStore, v *signing.Verifier, live archivedGen) (accounts.Generation, error) {
	t.Helper()
	st := &retainedStore{Store: fake.New(now), t: t}
	overwrite(t, st.Store, accounts.Key, live.gen.Envelope)
	overwrite(t, st.Store, audit.Prefix+live.gen.Directory.GetEventId(), marshal(t, live.gen.Intent))
	r, err := accounts.New(accounts.Options{
		Store: st, Signer: signingtest.Signer(), Verifier: v, Archive: a, Config: live.c, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a.ReconcileFenced(t.Context(), r)
}

func TestArchiveStoreV2(t *testing.T) {
	chain := stateChain(t)
	st, o := epochArchive(t, chain)
	change := chain[clientChangeV2].gen.Directory
	o.ClientChanges = []accounts.ClientChange{{Generation: change.GetGeneration(), Clients: change.GetClients()}}
	a := openArchive(t, accounts.NewArchiveStoreV2, o)
	start := o.Config.StartGeneration
	for i, g := range chain {
		gen := g.gen.Directory.GetGeneration()
		if err := a.CheckHistory(t.Context(), g.gen, start); err != nil {
			t.Errorf("generation %d: CheckHistory: %v", gen, err)
		}
		if i > 0 {
			if err := a.Preflight(t.Context(), chain[i-1].gen, g.gen.Directory); err != nil {
				t.Errorf("generation %d: Preflight: %v", gen, err)
			}

			// This extends the start of the epoch through every later record.
			if err := a.CheckGap(t.Context(), chain[0].gen, g.gen, start); err != nil {
				t.Errorf("generation %d: CheckGap: %v", gen, err)
			}
		}

		// The second export finds the same record.
		for range 2 {
			if err := a.Export(t.Context(), g.gen); err != nil {
				t.Errorf("generation %d: Export: %v", gen, err)
			}
		}
		if err := a.Confirm(t.Context(), g.gen); err != nil {
			t.Errorf("generation %d: Confirm: %v", gen, err)
		}
		if !bytes.Equal(getRecord(t, st.Store, gen), g.record) {
			t.Errorf("generation %d: stored another record", gen)
		}
	}
	got, err := a.ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, chain[len(chain)-1].gen)
}

func TestNewArchiveStoreV2Rejects(t *testing.T) {
	_, o := epochArchive(t, stateChain(t))
	o.Config.Epoch = ""
	if _, err := accounts.NewArchiveStoreV2(o); !errors.Is(err, accounts.ErrConfig) {
		t.Errorf("got %v, want ErrConfig", err)
	}
}

// Every kind of version 2 successor can be the one that is live without its
// record.
func TestReconcileFencedV2(t *testing.T) {
	chain := stateChain(t)
	for i := 1; i < len(chain); i++ {
		live := chain[i]
		t.Run(fmt.Sprintf("generation %d", live.gen.Directory.GetGeneration()), func(t *testing.T) {
			st, o := epochArchive(t, chain)
			v := signingtest.Verifier(t, fake.New(now))
			setRecords(t, st, chain[:i]...)
			change := chain[clientChangeV2].gen.Directory
			listed := []accounts.ClientChange{{Generation: change.GetGeneration(), Clients: change.GetClients()}}
			if i > clientChangeV2 {
				o.ClientChanges = listed
			}
			got, err := reconcileLive(t, openArchive(t, accounts.NewArchiveStoreV2, o), v, live)
			if err != nil {
				t.Fatal(err)
			}
			checkGeneration(t, got, live.gen)
			if !bytes.Equal(getRecord(t, st.Store, live.gen.Directory.GetGeneration()), live.record) {
				t.Error("the archive holds another record")
			}

			// The second run finds agreement and exports nothing.
			if i >= clientChangeV2 {
				o.ClientChanges = listed
			}
			if got, err = reconcileLive(t, openArchive(t, accounts.NewArchiveStoreV2, o), v, live); err != nil {
				t.Fatal(err)
			}
			checkGeneration(t, got, live.gen)
			if st.puts != 1 {
				t.Errorf("%d archive writes, want 1", st.puts)
			}
		})
	}
}

func TestReconcileFencedV2Refuses(t *testing.T) {
	chain := stateChain(t)[:clientChangeV2]
	other := chain[2]
	other.gen = archiveGeneration(t, signingtest.Signer(), chain[2].gen.Directory)
	for name, tt := range map[string]struct {
		archived int
		live     archivedGen
		want     error
	}{
		"live behind":    {4, chain[2], accounts.ErrSuccessor},
		"live two ahead": {2, chain[3], accounts.ErrSuccessor},
		"another live":   {3, other, accounts.ErrArchiveConflict},
		"empty archive":  {0, chain[0], objectstore.ErrNotFound},
	} {
		st, o := epochArchive(t, chain)
		setRecords(t, st, chain[:tt.archived]...)
		_, err := reconcileLive(t, openArchive(t, accounts.NewArchiveStoreV2, o), signingtest.Verifier(t, fake.New(now)), tt.live)
		wantRefused(t, name, err, tt.want)
		if st.puts != 0 {
			t.Errorf("%s: %d archive writes, want none", name, st.puts)
		}
	}
}

// The two chains have the same pin, so only the version tells them apart.
func TestArchiveStoreVersions(t *testing.T) {
	_, v1 := archiveChain(t, directory(recovery), resign)
	v2 := archiveChainV2(t, withStates(directoryV2(recovery)), stepV2{resign, nil})
	for name, tt := range map[string]struct {
		open       newStore
		own, other []archivedGen
	}{
		"version 1 archive": {accounts.NewArchiveStore, v1, v2},
		"version 2 archive": {accounts.NewArchiveStoreV2, v2, v1},
	} {
		t.Run(name, func(t *testing.T) {
			own, other := tt.own, tt.other
			st, o := epochArchive(t, own)
			a := openArchive(t, tt.open, o)
			v := signingtest.Verifier(t, fake.New(now))
			start := o.Config.StartGeneration

			setRecords(t, st, own[0])
			for i, g := range other {
				wantRefused(t, fmt.Sprintf("CheckHistory %d", i), a.CheckHistory(t.Context(), g.gen, start), accounts.ErrSchemaVersion)
				wantRefused(t, fmt.Sprintf("Export %d", i), a.Export(t.Context(), g.gen), accounts.ErrSchemaVersion)
				_, err := reconcileLive(t, a, v, g)
				wantRefused(t, fmt.Sprintf("ReconcileFenced %d", i), err, accounts.ErrSchemaVersion)
			}
			wantRefused(t, "Preflight of another version", a.Preflight(t.Context(), own[0].gen, other[1].gen.Directory), accounts.ErrSchemaVersion)
			wantRefused(t, "CheckGap to another version", a.CheckGap(t.Context(), own[0].gen, other[1].gen, start), accounts.ErrSchemaVersion)

			// The archive must refuse these even where the other version's records are.
			setRecords(t, st, other...)
			wantRefused(t, "Confirm", a.Confirm(t.Context(), other[0].gen), accounts.ErrSchemaVersion)
			wantRefused(t, "Preflight from another version", a.Preflight(t.Context(), other[0].gen, own[1].gen.Directory), accounts.ErrSchemaVersion)
			wantRefused(t, "CheckGap from another version", a.CheckGap(t.Context(), other[0].gen, own[1].gen, start), accounts.ErrSchemaVersion)
			wantRefused(t, "CheckHistory over other records", a.CheckHistory(t.Context(), own[1].gen, start), accounts.ErrRecord)
			_, err := a.ReplayFenced(t.Context())
			wantRefused(t, "ReplayFenced", err, accounts.ErrRecord)
			_, err = reconcileLive(t, a, v, own[1])
			wantRefused(t, "ReconcileFenced over other records", err, accounts.ErrRecord)

			setRecords(t, st, own[0], other[1])
			_, err = a.ReplayFenced(t.Context())
			wantRefused(t, "ReplayFenced over mixed records", err, accounts.ErrRecord)
			if st.puts != 0 {
				t.Errorf("%d archive writes, want none", st.puts)
			}
		})
	}
}

// A Repository from New writes version 1, so it can't use a version 2 archive,
// even one behind a decorator.
func TestRepositoryRefusesArchiveV2(t *testing.T) {
	for name, wrap := range map[string]func(accounts.Archive) accounts.Archive{
		"bare":    func(a accounts.Archive) accounts.Archive { return a },
		"wrapped": func(a accounts.Archive) accounts.Archive { return wrappedArchive{a} },
	} {
		t.Run(name, func(t *testing.T) {
			live, st := fake.New(now), fake.New(now)
			v, c := signingtest.Verifier(t, fake.New(now)), config(directory(initialize))
			repository := func(open newStore, archive *fake.Store) *accounts.Repository {
				r, err := accounts.New(accounts.Options{
					Store: live, Signer: signingtest.Signer(), Verifier: v, Config: c, Now: now,
					Archive: wrap(openArchive(t, open, accounts.ArchiveOptions{Store: archive, Verifier: v, Config: c})),
				})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			_, err := repository(accounts.NewArchiveStoreV2, st).Initialize(t.Context(), operator)
			wantRefused(t, "Initialize", err, accounts.ErrArchive)
			wantRefused(t, "Initialize", err, accounts.ErrSchemaVersion)
			if read(t, live, accounts.Key) != nil || events(t, live) != 0 {
				t.Error("Initialize wrote to the live bucket")
			}
			if read(t, st, archiveKey(1)) != nil {
				t.Error("Initialize wrote to the archive")
			}

			if _, err := repository(accounts.NewArchiveStore, fake.New(now)).Initialize(t.Context(), operator); err != nil {
				t.Fatal(err)
			}

			// A new Repository has no rejection from Initialize to repeat.
			_, err = repository(accounts.NewArchiveStoreV2, st).Load(t.Context())
			wantRefused(t, "Load", err, accounts.ErrArchive)
			wantRefused(t, "Load", err, accounts.ErrSchemaVersion)
			if read(t, st, archiveKey(1)) != nil {
				t.Error("exported a version 1 generation to a version 2 archive")
			}
		})
	}
}
