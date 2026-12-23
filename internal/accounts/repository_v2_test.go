package accounts_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"slices"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// bucketsV2 are a live bucket and an archive, and the options of the pods that
// share them.
type bucketsV2 struct {
	live, arch *fake.Store
	opts       accounts.Options
	archive    accounts.ArchiveOptions
}

func newBucketsV2(t *testing.T, c accounts.Config) *bucketsV2 {
	t.Helper()
	live, arch, v := fake.New(now), fake.New(now), signingtest.Verifier(t, fake.New(now))
	return &bucketsV2{
		live: live, arch: arch,
		opts:    accounts.Options{Store: live, Signer: signingtest.Signer(), Verifier: v, Config: c, Now: now},
		archive: accounts.ArchiveOptions{Store: arch, Verifier: v, Config: c},
	}
}

// stateBuckets returns buckets that hold a version 2 epoch, and its three
// generations. The last one suspends the account that the second one bound, and
// alice is suspended from the start.
func stateBuckets(t *testing.T) (*bucketsV2, []archivedGen) {
	t.Helper()
	chain := archiveChainV2(t, directoryV2(recovery), stepV2{bind, nil}, stepV2{suspend, state(12, true, 0, 61)})
	b := newBucketsV2(t, chain[0].c)
	for _, g := range chain {
		b.commit(t, g)
	}
	return b, chain
}

// commit archives g and makes it live.
func (b *bucketsV2) commit(t *testing.T, g archivedGen) {
	t.Helper()
	setRecord(t, b.arch, g.gen.Directory.GetGeneration(), g.record)
	b.setLive(t, g)
}

// setLive makes g the live directory, as a restore of the live bucket would.
func (b *bucketsV2) setLive(t *testing.T, g archivedGen) {
	t.Helper()
	overwrite(t, b.live, accounts.Key, g.gen.Envelope)
	overwrite(t, b.live, audit.Prefix+g.gen.Directory.GetEventId(), marshal(t, g.gen.Intent))
}

// pod returns a version 2 repository with nothing cached.
func (b *bucketsV2) pod(t *testing.T) *accounts.Repository {
	t.Helper()
	o := b.opts
	o.Archive = openArchive(t, accounts.NewArchiveStoreV2, b.archive)
	r, err := accounts.NewV2(o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// unchanged returns a function that fails the test if the live directory, the
// audit log or the archive changed since the call to unchanged.
func (b *bucketsV2) unchanged(t *testing.T) func(name string) {
	t.Helper()
	records := func() int {
		n := 0
		for _, err := range b.arch.List(t.Context(), "accounts/", "") {
			if err != nil {
				t.Fatal(err)
			}
			n++
		}
		return n
	}
	live, n, archived := read(t, b.live, accounts.Key), events(t, b.live), records()
	return func(name string) {
		t.Helper()
		if !bytes.Equal(read(t, b.live, accounts.Key), live) || events(t, b.live) != n || records() != archived {
			t.Errorf("%s: wrote something", name)
		}
	}
}

func wantLoadError(t *testing.T, name string, r *accounts.Repository, want error) {
	t.Helper()
	if s, err := r.Load(t.Context()); !errors.Is(err, want) || s.Directory() != nil {
		t.Errorf("%s: Load: got %v, %v, want no directory and %v", name, s.Directory(), err, want)
	}
}

func sameStates(a, b *margitv1.AccountDirectory) bool {
	return slices.EqualFunc(a.GetStates(), b.GetStates(), func(x, y *margitv1.AccountState) bool { return proto.Equal(x, y) })
}

func TestNewV2(t *testing.T) {
	b := newBucketsV2(t, config(directoryV2(initialize)))
	good := b.opts
	good.Archive = openArchive(t, accounts.NewArchiveStoreV2, b.archive)
	if _, err := accounts.NewV2(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(o *accounts.Options){
		"no archive": func(o *accounts.Options) { o.Archive = nil },
		"bad config": func(o *accounts.Options) { o.Config.Epoch = "" },

		// The wrapper hides HasRecord.
		"archive without HasRecord": func(o *accounts.Options) { o.Archive = wrappedArchive{o.Archive} },
	} {
		o := good
		change(&o)
		if _, err := accounts.NewV2(o); !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("%s: got %v, want ErrConfig", name, err)
		}
	}
}

func TestRepositoryV2(t *testing.T) {
	b := newBucketsV2(t, config(directoryV2(initialize)))
	r := b.pod(t)
	wantLoadError(t, "before Initialize", r, accounts.ErrMissing)
	s, err := r.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	clients := &margitv1.AccountClients{Browser: "web2", Cli: "cli2"}
	for _, ch := range []accounts.Change{
		bindTo("bob"), bindTo("alice"), {Mutation: resign}, {Mutation: setClients, Clients: clients},
	} {
		if s, err = r.Replace(t.Context(), operator, s, ch); err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
	}
	d := s.Directory()
	if d.GetSchemaVersion() != accounts.SchemaVersion2 || d.GetGeneration() != 5 || subjects(d) != "alice bob " || len(d.GetStates()) != 0 {
		t.Errorf("got %v", d)
	}
	sum := sha512.Sum384(read(t, b.live, accounts.Key))
	if got, want := s.Evidence(), (&margitv1.AccountEpochParent{Epoch: d.GetEpoch(), Generation: 5, Sha384: sum[:]}); !proto.Equal(got, want) {
		t.Errorf("Evidence = %v, want %v", got, want)
	}
	wantLoadError(t, "old clients", r, accounts.ErrMismatch)

	b.opts.Config = config(d)
	b.archive.ClientChanges = []accounts.ClientChange{{Generation: 5, Clients: clients}}
	if got := load(t, b.pod(t)); !proto.Equal(got, d) {
		t.Errorf("another pod got %v, want %v", got, d)
	}
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("second Initialize: got %v, want ErrConflict", err)
	}
}

// No routine write drops or changes a state record.
func TestReplaceKeepsStatesV2(t *testing.T) {
	b, chain := stateBuckets(t)
	want := chain[2].gen.Directory
	r := b.pod(t)
	if _, err := r.GetOrBind(t.Context(), operator, want.GetIssuer(), "zoe"); err != nil {
		t.Fatal(err)
	}

	// A suspension leaves the binding in place.
	if got, err := r.GetOrBind(t.Context(), operator, want.GetIssuer(), "alice"); err != nil || got != id(10) {
		t.Errorf("suspended account: got %q, %v, want %q", got, err, id(10))
	}
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	clients := &margitv1.AccountClients{Browser: "web2", Cli: "cli2"}
	for _, ch := range []accounts.Change{{Mutation: resign}, bindTo("aaron"), {Mutation: setClients, Clients: clients}} {
		if s, err = r.Replace(t.Context(), operator, s, ch); err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
		if !sameStates(s.Directory(), want) {
			t.Errorf("%s: got states %v, want %v", ch.Mutation, s.Directory().GetStates(), want.GetStates())
		}
	}

	d := s.Directory()
	b.opts.Config.BrowserClientID, b.opts.Config.CLIClientID, b.opts.Config.ForgeClientID = "web2", "cli2", ""
	b.archive.ClientChanges = []accounts.ClientChange{{Generation: d.GetGeneration(), Clients: clients}}
	got := load(t, b.pod(t))
	if !proto.Equal(got, d) || subjects(got) != "aaron alice alina bob zoe " {
		t.Errorf("cold pod got %v, want %v", got, d)
	}
}

func TestReplaceV2Rejects(t *testing.T) {
	b, _ := stateBuckets(t)
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check := b.unchanged(t)
	for _, ch := range []accounts.Change{{Mutation: suspend}, {Mutation: reactivate}, {Mutation: recovery}, bindTo("alice"), {}} {
		if _, err := r.Replace(t.Context(), operator, s, ch); !errors.Is(err, accounts.ErrIntent) {
			t.Errorf("%s: got %v, want ErrIntent", ch.Mutation, err)
		}
	}
	check("rejected change")
}

// A bind must leave room for a state record of every account.
func TestReplaceFullV2(t *testing.T) {
	bindings, states := fullV2(t)
	d := directoryV2(recovery)
	d.Bindings, d.States = bindings[:len(states)], states[:1]
	start := archiveChainV2(t, d)[0]
	b := newBucketsV2(t, start.c)
	b.commit(t, start)
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	check := b.unchanged(t)
	if _, err := r.Replace(t.Context(), operator, s, bindTo(bindings[len(states)].GetSubject())); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("bind: got %v, want ErrFull", err)
	}
	check("bind")
	if s, err = r.Replace(t.Context(), operator, s, accounts.Change{Mutation: resign}); err != nil {
		t.Fatal(err)
	}
	if !sameStates(s.Directory(), d) {
		t.Error("the re-sign changed the state records")
	}
	if _, err := r.Replace(t.Context(), operator, s, suspension(states[1].GetAccountId())); err != nil {
		t.Errorf("suspend: %v", err)
	}
}

// A version 2 repository uses neither a version 1 directory nor a version 1
// archive.
func TestRepositoryVersions(t *testing.T) {
	v1 := newBucket(t)
	_, old := v1.initialized(t)
	b := newBucketsV2(t, v1.opts.Config)
	b.live, b.opts.Store = v1.st, v1.st
	r := b.pod(t)
	check := b.unchanged(t)
	wantLoadError(t, "version 1 directory", r, accounts.ErrSchemaVersion)
	if _, err := r.GetOrBind(t.Context(), operator, b.opts.Config.Issuer, "alice"); !errors.Is(err, accounts.ErrSchemaVersion) {
		t.Errorf("GetOrBind: got %v, want ErrSchemaVersion", err)
	}
	if _, err := r.Replace(t.Context(), operator, old, bindTo("alice")); !errors.Is(err, accounts.ErrSchemaVersion) {
		t.Errorf("Replace: got %v, want ErrSchemaVersion", err)
	}
	check("version 1 directory")

	b = newBucketsV2(t, config(directoryV2(initialize)))
	o := b.opts
	o.Archive = openArchive(t, accounts.NewArchiveStore, b.archive)
	r, err := accounts.NewV2(o)
	if err != nil {
		t.Fatal(err)
	}
	check = b.unchanged(t)
	_, err = r.Initialize(t.Context(), operator)
	wantRefused(t, "Initialize with a version 1 archive", err, accounts.ErrSchemaVersion)
	check("version 1 archive")
}

// The archive shows a cold pod that the live directory was restored to an older
// generation, which here lacks a suspension.
func TestLoadRollbackV2(t *testing.T) {
	b, chain := stateBuckets(t)
	warm, cold := b.pod(t), b.pod(t)
	load(t, warm)
	for _, old := range chain[:2] {
		b.setLive(t, old)
		check := b.unchanged(t)
		for name, r := range map[string]*accounts.Repository{"warm": warm, "cold": cold} {
			wantLoadError(t, name, r, accounts.ErrRollback)
			if got, err := r.GetOrBind(t.Context(), operator, b.opts.Config.Issuer, "zoe"); got != "" || !errors.Is(err, accounts.ErrRollback) {
				t.Errorf("%s: GetOrBind: got %q, %v, want ErrRollback", name, got, err)
			}
		}
		check("rolled back")
	}

	// Once the latest generation is live again, the same pods use it.
	b.setLive(t, chain[2])
	for name, r := range map[string]*accounts.Repository{"warm": warm, "cold": cold} {
		if got := load(t, r); !proto.Equal(got, chain[2].gen.Directory) {
			t.Errorf("%s: got %v, want the last generation", name, got)
		}
	}
}

// A pod that confirmed a generation before others replaced it can't tell that it
// was restored, and the restored copy has the version the pod read. It must still
// not extend it.
func TestReplaceRollbackV2(t *testing.T) {
	b, chain := stateBuckets(t)
	setRecord(t, b.arch, chain[2].gen.Directory.GetGeneration(), nil)
	b.setLive(t, chain[1])
	idle := b.pod(t)
	s, err := idle.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.commit(t, chain[2])
	b.setLive(t, chain[1])
	check := b.unchanged(t)

	// The archived successor alone ends the cached confirmation, even if the pod
	// can't read the live directory again.
	errLiveDown := errors.New("live bucket down")
	b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(errLiveDown)})
	if _, err := idle.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, errLiveDown) {
		t.Errorf("Replace with a failed reread: got %v, want %v", err, errLiveDown)
	}
	wantLoadError(t, "after the failed reread", idle, accounts.ErrRollback)

	if _, err := idle.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, accounts.ErrRollback) {
		t.Errorf("Replace: got %v, want ErrRollback", err)
	}
	wantLoadError(t, "after Replace", idle, accounts.ErrRollback)
	check("rolled back")
}

// resigned returns another valid envelope of g and its record. Signatures are
// randomized, so both differ from those of g.
func resigned(t *testing.T, g archivedGen) archivedGen {
	t.Helper()
	g.gen = archiveGeneration(t, signingtest.Signer(), g.gen.Directory)
	var err error
	if g.record, err = accounts.EncodeRecordV2(g.gen); err != nil {
		t.Fatal(err)
	}
	return g
}

// A stale snapshot leads a pod to look for a record that it already confirmed.
// That is only a conflict while the record is intact. If it is gone or changed,
// the cached generation is refused for good too.
func TestReplaceSuccessorDamagedV2(t *testing.T) {
	for name, tt := range map[string]struct {
		record func(t *testing.T, g archivedGen) []byte
		want   error
	}{
		"lost":    {func(*testing.T, archivedGen) []byte { return nil }, objectstore.ErrNotFound},
		"changed": {func(t *testing.T, g archivedGen) []byte { t.Helper(); return resigned(t, g).record }, accounts.ErrArchiveConflict},
	} {
		t.Run(name, func(t *testing.T) {
			b, chain := stateBuckets(t)
			third := chain[2].gen.Directory.GetGeneration()
			setRecord(t, b.arch, third, nil)
			b.setLive(t, chain[1])
			stale, err := b.pod(t).Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			b.commit(t, chain[2])
			r := b.pod(t)
			load(t, r)
			if _, err := r.Replace(t.Context(), operator, stale, bindTo("zoe")); !errors.Is(err, accounts.ErrConflict) || errors.Is(err, accounts.ErrArchive) {
				t.Errorf("intact successor: got %v, want only ErrConflict", err)
			}
			load(t, r)

			setRecord(t, b.arch, third, tt.record(t, chain[2]))
			check := b.unchanged(t)
			_, err = r.Replace(t.Context(), operator, stale, bindTo("zoe"))
			checkRejected(t, "Replace", err, tt.want)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load", err, tt.want)
			check("damaged successor")

			setRecord(t, b.arch, third, chain[2].record)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, tt.want)
		})
	}
}

// A snapshot that contradicts the confirmed generation is refused for good, even
// if the change is invalid because its subject is already bound.
func TestReplaceContradictingSnapshotV2(t *testing.T) {
	b, chain := stateBuckets(t)
	r := b.pod(t)
	load(t, r)
	b.commit(t, resigned(t, chain[2]))
	other, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.commit(t, chain[2])

	check := b.unchanged(t)
	_, err = r.Replace(t.Context(), operator, other, bindTo("alice"))
	checkRejected(t, "Replace", err, accounts.ErrArchiveConflict)
	_, err = r.Load(t.Context())
	checkRejected(t, "Load", err, accounts.ErrArchiveConflict)
	check("contradicting snapshot")
}

// The envelope doesn't name the administrator, so a replaced archive can hold the
// confirmed envelope with another signed intent. A snapshot of that record is
// refused for good, although the archive now matches it.
func TestReplaceContradictingIntentV2(t *testing.T) {
	b, chain := stateBuckets(t)
	r := b.pod(t)
	load(t, r)

	forged := chain[2]
	forged.gen.Intent = editIntent(t, forged.gen, func(e *margitv1.AuditEvent) { e.Actor = "mallory" })
	var err error
	if forged.record, err = accounts.EncodeRecordV2(forged.gen); err != nil {
		t.Fatal(err)
	}
	b.commit(t, forged)
	other, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// A read of the live directory has no intent to compare yet.
	load(t, r)

	check := b.unchanged(t)
	_, err = r.Replace(t.Context(), operator, other, bindTo("zoe"))
	checkRejected(t, "Replace", err, accounts.ErrArchiveConflict)
	check("contradicting intent")

	b.commit(t, chain[2])
	_, err = r.Load(t.Context())
	checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
	load(t, b.pod(t))
}

// Reconciliation refuses such an intent in the live bucket for good too, even if
// the archive is down.
func TestReconcileContradictingIntentV2(t *testing.T) {
	b, chain := stateBuckets(t)
	last := chain[2]
	b.archive.Store = &exportStore{retainedStore: &retainedStore{Store: b.arch, t: t}}
	r := b.pod(t)
	load(t, r)

	forged := last
	forged.gen.Intent = editIntent(t, last.gen, func(e *margitv1.AuditEvent) { e.Actor = "mallory" })
	b.setLive(t, forged)
	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(last.gen.Directory.GetGeneration()), Times: 1, Fault: fake.Fail(errArchiveDown)})
	_, err := openArchive(t, accounts.NewArchiveStoreV2, b.archive).ReconcileFenced(t.Context(), r)
	checkRejected(t, "ReconcileFenced", err, accounts.ErrArchiveConflict)

	b.setLive(t, last)
	_, err = r.Load(t.Context())
	checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
}

// The archive lost the record after the live generation, but still holds the one
// after that, which suspends alina. A write would put a new generation in front
// of that suspension.
func TestLostSuccessorV2(t *testing.T) {
	for name, do := range map[string]func(t *testing.T, r *accounts.Repository, s accounts.Snapshot) error{
		"Load": func(t *testing.T, r *accounts.Repository, _ accounts.Snapshot) error {
			t.Helper()
			_, err := r.Load(t.Context())
			return err
		},
		"Replace": func(t *testing.T, r *accounts.Repository, s accounts.Snapshot) error {
			t.Helper()
			_, err := r.Replace(t.Context(), operator, s, bindTo("zoe"))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, chain := stateBuckets(t)
			second, third := chain[1].gen.Directory.GetGeneration(), chain[2].gen.Directory.GetGeneration()
			setRecord(t, b.arch, second, nil)
			setRecord(t, b.arch, third, nil)
			b.setLive(t, chain[0])
			s, err := b.pod(t).Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			setRecord(t, b.arch, third, chain[2].record)

			r := b.pod(t)
			check := b.unchanged(t)
			checkRejected(t, "cold pod", do(t, r, s), objectstore.ErrNotFound)
			check("lost successor")

			b.commit(t, chain[1])
			b.commit(t, chain[2])
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, objectstore.ErrNotFound)
			load(t, b.pod(t))
		})
	}
}

// Finding the record after the lost one is enough to refuse the live generation,
// even if the rest of that read fails and the record then disappears.
func TestLostSuccessorOutageV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, chain[1].gen.Directory.GetGeneration(), nil)
	b.setLive(t, chain[0])
	b.archive.Store = &lookupStore{Store: b.arch, key: archiveKey(third), lookup: func() {}}
	r := b.pod(t)
	_, err := r.Load(t.Context())
	wantUnavailable(t, "Load", err, errArchiveDown)

	setRecord(t, b.arch, third, nil)
	wantLoadError(t, "after the record disappeared", r, accounts.ErrRollback)
}

// Other pods commit both later generations right after the lookup of the first
// one. The second lookup finds it, so nothing was lost.
func TestSuccessorsLandDuringLookupV2(t *testing.T) {
	b, chain := stateBuckets(t)
	second, third := chain[1].gen.Directory.GetGeneration(), chain[2].gen.Directory.GetGeneration()
	arch := &overtaken{Store: b.arch, key: archiveKey(second)}
	b.archive.Store = arch
	land := func() {
		b.commit(t, chain[1])
		b.commit(t, chain[2])
	}
	reset := func() {
		setRecord(t, b.arch, second, nil)
		setRecord(t, b.arch, third, nil)
		b.setLive(t, chain[0])
	}

	reset()
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	arch.after = land
	if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, accounts.ErrConflict) || errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Replace: got %v, want only ErrConflict", err)
	}
	if arch.after != nil {
		t.Fatal("Replace didn't look for the next generation")
	}
	if got := load(t, r); !proto.Equal(got, chain[2].gen.Directory) {
		t.Errorf("after Replace: got %v, want the last generation", got)
	}

	reset()
	cold := b.pod(t)
	arch.after = land
	if got := load(t, cold); !proto.Equal(got, chain[2].gen.Directory) {
		t.Errorf("cold pod: got %v, want the last generation", got)
	}
	if arch.after != nil {
		t.Fatal("Load didn't look for the next generation")
	}
}

// The successor lands and is confirmed by the same pod while the lookup is in
// flight, so its absence in the reply is no loss.
func TestReplaceSuccessorLandsDuringLookupV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, third, nil)
	b.setLive(t, chain[1])
	arch := &overtaken{Store: b.arch, key: archiveKey(third)}
	b.archive.Store = arch
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	arch.after = func() {
		b.commit(t, chain[2])
		load(t, r)
	}
	_, err = r.Replace(t.Context(), operator, s, bindTo("zoe"))
	if !errors.Is(err, accounts.ErrConflict) || errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Replace: got %v, want only ErrConflict", err)
	}
	if arch.after != nil {
		t.Fatal("Replace didn't look for the next generation")
	}
	if got := load(t, r); !proto.Equal(got, chain[2].gen.Directory) {
		t.Errorf("got %v, want the last generation", got)
	}
}

// If the archive went back too, it has no successor to find. A pod still refuses
// everything below the highest generation it confirmed or found before. Once it
// looks for that record itself, it refuses the archive for good.
func TestRollbackBothBucketsV2(t *testing.T) {
	b, chain := stateBuckets(t)
	confirmed, found := b.pod(t), b.pod(t)
	load(t, confirmed)
	b.setLive(t, chain[1])
	wantLoadError(t, "found", found, accounts.ErrRollback)
	setRecord(t, b.arch, chain[2].gen.Directory.GetGeneration(), nil)

	// A new pod has no evidence of the last generation. Its snapshot has the live
	// version, so the CAS of a write from it would succeed.
	s, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	live := read(t, b.live, accounts.Key)
	for name, r := range map[string]*accounts.Repository{"confirmed": confirmed, "found": found} {
		wantLoadError(t, name, r, accounts.ErrRollback)
		_, err := r.Replace(t.Context(), operator, s, bindTo("zoe"))
		checkRejected(t, name+": Replace", err, objectstore.ErrNotFound)
		_, err = r.Load(t.Context())
		checkRejected(t, name+": Load after Replace", err, objectstore.ErrNotFound)
	}
	if !bytes.Equal(read(t, b.live, accounts.Key), live) {
		t.Error("wrote on top of the old directory")
	}
}

// The reread after a found successor refuses a directory that is later than the
// snapshot but older than one the pod confirmed.
func TestReplaceRereadRollbackV2(t *testing.T) {
	b, chain := stateBuckets(t)
	for _, g := range chain[1:] {
		setRecord(t, b.arch, g.gen.Directory.GetGeneration(), nil)
	}
	b.setLive(t, chain[0])
	s, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.commit(t, chain[1])
	b.commit(t, chain[2])
	r := b.pod(t)
	load(t, r)
	b.setLive(t, chain[1])
	check := b.unchanged(t)
	if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, accounts.ErrRollback) {
		t.Errorf("got %v, want ErrRollback", err)
	}
	check("rolled back")
}

// A confirmation that was in progress when the pod found the successor doesn't
// make the old generation usable again.
func TestDelayedConfirmationV2(t *testing.T) {
	b, chain := stateBuckets(t)
	setRecord(t, b.arch, chain[2].gen.Directory.GetGeneration(), nil)
	b.setLive(t, chain[1])
	s, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Load reads the intent after it looked for the successor.
	st := &overtaken{Store: b.live, key: audit.Prefix + chain[1].gen.Directory.GetEventId()}
	b.opts.Store = st
	r := b.pod(t)
	st.after = func() {
		b.commit(t, chain[2])
		b.setLive(t, chain[1])
		if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, accounts.ErrRollback) {
			t.Errorf("Replace: got %v, want ErrRollback", err)
		}
	}
	load(t, r)
	if st.after != nil {
		t.Fatal("Load didn't read the intent")
	}
	wantLoadError(t, "after the delayed confirmation", r, accounts.ErrRollback)
}

// A snapshot that another pod replaced is a conflict, and it costs no audit
// event.
func TestReplaceStaleV2(t *testing.T) {
	b, _ := stateBuckets(t)
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.pod(t).Replace(t.Context(), operator, s, bindTo("yan")); err != nil {
		t.Fatal(err)
	}
	check := b.unchanged(t)
	if _, err := r.Replace(t.Context(), operator, s, bindTo("zoe")); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("got %v, want ErrConflict", err)
	}
	check("stale snapshot")
	if _, err := r.GetOrBind(t.Context(), operator, b.opts.Config.Issuer, "zoe"); err != nil {
		t.Error(err)
	}
	if got := subjects(load(t, b.pod(t))); got != "alice alina bob yan zoe " {
		t.Errorf("subjects %q", got)
	}
}

// overtaken runs after once, right after the next read of key.
type overtaken struct {
	*fake.Store
	key   string
	after func()
}

func (s *overtaken) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, version)
	if key == s.key && s.after != nil {
		f := s.after
		s.after = nil
		f()
	}
	return o, err
}

// A write that lands during a read is no rollback. The read returns the later
// generation.
func TestLoadOvertakenV2(t *testing.T) {
	b, chain := stateBuckets(t)
	for _, g := range chain[1:] {
		setRecord(t, b.arch, g.gen.Directory.GetGeneration(), nil)
	}
	b.setLive(t, chain[0])
	b.opts.Store = &overtaken{Store: b.live, key: accounts.Key, after: func() {
		b.commit(t, chain[1])
		b.commit(t, chain[2])
	}}
	if got := load(t, b.pod(t)); !proto.Equal(got, chain[2].gen.Directory) {
		t.Errorf("got %v, want the last generation", got)
	}
}

// Without an answer about the next generation, a pod can't use one it hasn't
// confirmed. An outage isn't permanent, and a refused record is.
func TestNextGenerationUnavailableV2(t *testing.T) {
	b, chain := stateBuckets(t)
	next := archiveKey(chain[2].gen.Directory.GetGeneration() + 1)
	warm, cold := b.pod(t), b.pod(t)
	s, err := warm.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: next, Times: 2, Fault: fake.Fail(errArchiveDown)})
	check := b.unchanged(t)
	_, err = cold.Load(t.Context())
	wantUnavailable(t, "cold Load", err, errArchiveDown)
	_, err = warm.Replace(t.Context(), operator, s, bindTo("zoe"))
	wantUnavailable(t, "warm Replace", err, errArchiveDown)
	load(t, cold)

	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: next, Times: 1, Fault: fake.Fail(accounts.ErrRetention)})
	hidden := b.pod(t)
	for range 2 {
		_, err = hidden.Load(t.Context())
		checkRejected(t, "hidden record", err, accounts.ErrRetention)
	}
	check("no answer")

	b.arch.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errArchiveDown)})
	load(t, warm)
}

// A version 1 directory fails the version check, but its trusted signatures
// still prove that someone replaced a confirmed version 2 generation.
func TestConflictingVersionV2(t *testing.T) {
	v1 := newBucket(t)
	_, other := v1.initialized(t)
	env := read(t, v1.st, accounts.Key)
	for _, name := range []string{"load", "reconcile", "snapshot", "reread"} {
		t.Run(name, func(t *testing.T) {
			b := newBucketsV2(t, v1.opts.Config)
			st := &interrupted{Store: b.live}
			b.opts.Store = st
			r := b.pod(t)
			s, err := r.Initialize(t.Context(), operator)
			if err != nil {
				t.Fatal(err)
			}
			original := read(t, b.live, accounts.Key)
			replace := func() { overwrite(t, b.live, accounts.Key, env) }

			switch name {
			case "load":
				replace()
				_, err = r.Load(t.Context())
			case "reconcile":
				replace()
				_, err = openArchive(t, accounts.NewArchiveStoreV2, b.archive).ReconcileFenced(t.Context(), r)
			case "snapshot":
				_, err = r.Replace(t.Context(), operator, other, bindTo("alice"))
			case "reread":
				st.before = replace
				_, err = r.Replace(t.Context(), operator, s, bindTo("alice"))
				wantRefused(t, name, err, accounts.ErrUnknownOutcome)
			}
			wantRefused(t, name, err, accounts.ErrSchemaVersion)
			checkRejected(t, name, err, accounts.ErrArchiveConflict)
			overwrite(t, b.live, accounts.Key, original)
			_, err = r.Load(t.Context())
			checkRejected(t, "after repair", err, accounts.ErrArchiveConflict)
			load(t, b.pod(t))
		})
	}
}

// A signed successor can name the right predecessor and still contradict it.
// A different directory or epoch has its own history.
func TestConflictingIssuerV2(t *testing.T) {
	b, chain := stateBuckets(t)
	r := b.pod(t)
	last := chain[2].gen
	load(t, r)
	d := successor(last.Directory, last.Envelope, resign)
	d.EventId = id(80)
	d.Issuer += "/"
	for _, change := range []func(*margitv1.AccountDirectory){
		func(d *margitv1.AccountDirectory) { d.Epoch = id(90) },
		func(d *margitv1.AccountDirectory) { d.DirectoryId = id(90) },
	} {
		other := proto.CloneOf(d)
		change(other)
		overwrite(t, b.live, accounts.Key, archiveGeneration(t, signingtest.Signer(), other).Envelope)
		wantLoadError(t, "unrelated", r, accounts.ErrMismatch)
		overwrite(t, b.live, accounts.Key, last.Envelope)
		load(t, r)
	}

	overwrite(t, b.live, accounts.Key, archiveGeneration(t, signingtest.Signer(), d).Envelope)
	_, err := r.Load(t.Context())
	checkRejected(t, "changed issuer", err, accounts.ErrSuccessor)
	overwrite(t, b.live, accounts.Key, last.Envelope)
	_, err = r.Load(t.Context())
	checkRejected(t, "after repair", err, accounts.ErrSuccessor)
}

// Another live envelope of the confirmed generation is refused for good, even if
// the next read of either bucket would fail.
func TestLatestReplacedOutageV2(t *testing.T) {
	for name, fail := range map[string]func(b *bucketsV2, d *margitv1.AccountDirectory){
		"successor lookup": func(b *bucketsV2, d *margitv1.AccountDirectory) {
			b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(d.GetGeneration() + 1), Times: 1, Fault: fake.Fail(errArchiveDown)})
		},
		"audit read": func(b *bucketsV2, d *margitv1.AccountDirectory) {
			b.live.Add(fake.Rule{Op: fake.OpGet, Key: audit.Prefix + d.GetEventId(), Times: 1, Fault: fake.Fail(errors.New("live bucket down"))})
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, chain := stateBuckets(t)
			last := chain[2].gen
			r := b.pod(t)
			load(t, r)

			// Signatures are randomized, so this envelope differs.
			b.setLive(t, archivedGen{gen: archiveGeneration(t, signingtest.Signer(), last.Directory)})
			fail(b, last.Directory)
			_, err := r.Load(t.Context())
			checkRejected(t, "Load", err, accounts.ErrArchiveConflict)

			overwrite(t, b.live, accounts.Key, last.Envelope)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
		})
	}
}

// An empty live bucket with an archived epoch needs a recovery. A new first
// generation would drop every binding and suspension.
func TestInitializeAfterLossV2(t *testing.T) {
	b := newBucketsV2(t, config(directoryV2(initialize)))
	if _, err := b.pod(t).Initialize(t.Context(), operator); err != nil {
		t.Fatal(err)
	}
	if err := b.live.Delete(t.Context(), accounts.Key); err != nil {
		t.Fatal(err)
	}
	check := b.unchanged(t)
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrRollback) {
		t.Errorf("got %v, want ErrRollback", err)
	}
	check("lost directory")
}

// If the archive also lost the first generation, the second one still shows that
// the epoch existed.
func TestInitializeLostFirstV2(t *testing.T) {
	b := newBucketsV2(t, config(directoryV2(initialize)))
	w := b.pod(t)
	s, err := w.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Replace(t.Context(), operator, s, bindTo("alice")); err != nil {
		t.Fatal(err)
	}
	if err := b.live.Delete(t.Context(), accounts.Key); err != nil {
		t.Fatal(err)
	}
	setRecord(t, b.arch, 1, nil)

	r := b.pod(t)
	check := b.unchanged(t)
	for range 2 {
		_, err = r.Initialize(t.Context(), operator)
		checkRejected(t, "Initialize", err, objectstore.ErrNotFound)
	}
	check("lost first record")
}

// A pod that found the first generation in the archive never initializes, even if
// its own check failed then and the archive is empty now.
func TestInitializeAfterFoundV2(t *testing.T) {
	b := newBucketsV2(t, config(directoryV2(initialize)))
	if _, err := b.pod(t).Initialize(t.Context(), operator); err != nil {
		t.Fatal(err)
	}
	if err := b.live.Delete(t.Context(), accounts.Key); err != nil {
		t.Fatal(err)
	}
	getRecord(t, b.arch, 1)

	// The first read finds no directory, and the one after the lookup fails.
	r := b.pod(t)
	errLiveDown := errors.New("live bucket down")
	b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Skip: 1, Times: 1, Fault: fake.Fail(errLiveDown)})
	if _, err := r.Initialize(t.Context(), operator); !errors.Is(err, errLiveDown) {
		t.Errorf("failed reread: got %v, want %v", err, errLiveDown)
	}

	setRecord(t, b.arch, 1, nil)
	check := b.unchanged(t)
	_, err := r.Initialize(t.Context(), operator)
	checkRejected(t, "empty archive", err, objectstore.ErrNotFound)
	check("empty archive")
}

// The preflight of a write finds a later generation than the cached one, then
// can't look for the one after it. The cached one is refused from the moment the
// record is found, while the write still runs.
func TestPreflightFoundV2(t *testing.T) {
	b, chain := stateBuckets(t)
	second, third := chain[1].gen.Directory.GetGeneration(), chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, second, nil)
	setRecord(t, b.arch, third, nil)
	b.setLive(t, chain[0])
	arch := &overtaken{Store: b.arch, key: archiveKey(third)}
	b.archive.Store = arch
	r := b.pod(t)
	c := accounts.NewCredentialChecker(t.Context(), r)
	wantAccepts(t, "first generation", c, false)

	b.commit(t, chain[1])
	s, err := b.pod(t).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.setLive(t, chain[0])
	check := b.unchanged(t)

	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(third), Times: 1, Fault: fake.Fail(errArchiveDown)})
	arch.after = func() {
		wantLoadError(t, "during the preflight", r, accounts.ErrRollback)
		wantUndecided(t, "during the preflight", c, accounts.ErrRollback)
	}
	_, err = r.Replace(t.Context(), operator, s, bindTo("zoe"))
	wantUnavailable(t, "Replace", err, errArchiveDown)
	if arch.after != nil {
		t.Fatal("Replace didn't look for the next generation")
	}
	check("rolled back")

	// The record can disappear again without lowering what the pod knows.
	setRecord(t, b.arch, second, nil)
	wantLoadError(t, "after the preflight", r, accounts.ErrRollback)
	wantUndecided(t, "after the preflight", c, accounts.ErrRollback)
}

// A replay finds the second generation, then the export of the live third one
// fails. That rules out the first generation, but not the second, because nothing
// shows that the third was archived.
func TestReplayFoundV2(t *testing.T) {
	b, chain := stateBuckets(t)
	second, third := chain[1].gen.Directory.GetGeneration(), chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, second, nil)
	setRecord(t, b.arch, third, nil)
	b.setLive(t, chain[0])
	warm, cold := b.pod(t), b.pod(t)
	load(t, warm)
	b.commit(t, chain[1])
	b.setLive(t, chain[2])

	pods := map[string]*accounts.Repository{"warm": warm, "cold": cold}
	b.arch.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(third), Times: len(pods), Fault: fake.Fail(errArchiveDown)})
	for name, r := range pods {
		_, err := r.Load(t.Context())
		wantUnavailable(t, name, err, errArchiveDown)
	}

	// The archive went back too, so only the memory of each pod is left.
	setRecord(t, b.arch, second, nil)
	b.setLive(t, chain[0])
	for name, r := range pods {
		wantLoadError(t, name, r, accounts.ErrRollback)
	}

	b.commit(t, chain[1])
	for name, r := range pods {
		if got := load(t, r); !proto.Equal(got, chain[1].gen.Directory) {
			t.Errorf("%s: got %v, want the second generation", name, got)
		}
	}
}

// loseExport makes the next export of g fail with a 412. Another pod archives g
// right after the lookup before that export, and the read after the 412 fails.
func (b *bucketsV2) loseExport(t *testing.T, g archivedGen) {
	t.Helper()
	gen := g.gen.Directory.GetGeneration()
	setRecord(t, b.arch, gen, nil)
	b.archive.Store = &overtaken{Store: b.arch, key: archiveKey(gen), after: func() {
		setRecord(t, b.arch, gen, g.record)
		b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(errArchiveDown)})
	}}
}

// A 412 on export proves that the live generation is archived, even if its record
// can't be read then.
func TestExportConflictFoundV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	b.loseExport(t, chain[2])
	r := b.pod(t)
	_, err := r.Load(t.Context())
	wantUnavailable(t, "Load", err, errArchiveDown)

	setRecord(t, b.arch, third, nil)
	b.setLive(t, chain[1])
	wantLoadError(t, "rolled back", r, accounts.ErrRollback)
}

// A pod that knows from a 412 that the live generation was archived doesn't
// archive it again once the record is gone.
func TestExportFoundLostV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	b.loseExport(t, chain[2])
	r := b.pod(t)
	_, err := r.Load(t.Context())
	wantUnavailable(t, "Load", err, errArchiveDown)

	setRecord(t, b.arch, third, nil)
	for range 2 {
		_, err = r.Load(t.Context())
		checkRejected(t, "record lost", err, objectstore.ErrNotFound)
	}
	if read(t, b.arch, archiveKey(third)) != nil {
		t.Error("exported a lost record again")
	}
}

// markerStore makes the archive of b count writes and accept a create-only write
// on top of a delete marker, which then no longer hides the key, as on S3.
func (b *bucketsV2) markerStore(t *testing.T) *exportStore {
	t.Helper()
	st := &exportStore{retainedStore: &retainedStore{Store: b.arch, t: t}}
	st.after = func() { st.hidden = "" }
	b.archive.Store = st
	return st
}

// A cold pod exports the live generation only if the archive says that it has no
// record of it.
func TestLoadReadsBeforeExportV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	st := b.markerStore(t)
	load(t, b.pod(t))
	if st.puts != 0 {
		t.Errorf("archived: %d writes, want 0", st.puts)
	}

	setRecord(t, b.arch, third, nil)
	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(third), Times: 1, Fault: fake.Fail(errArchiveDown)})
	r := b.pod(t)
	_, err := r.Load(t.Context())
	wantUnavailable(t, "failed read", err, errArchiveDown)
	if st.puts != 0 {
		t.Errorf("failed read: %d writes, want 0", st.puts)
	}

	load(t, r)
	if st.puts != 1 {
		t.Errorf("absent: %d writes, want 1", st.puts)
	}
}

// The read before the export also confirms a matching record, so the pod gets the
// full record only once.
func TestLoadReadsRecordOnceV2(t *testing.T) {
	b, chain := stateBuckets(t)
	key := archiveKey(chain[2].gen.Directory.GetGeneration())
	st := &getCounter{Store: b.arch, gets: map[string]int{}}
	b.archive.Store = st
	load(t, b.pod(t))
	if st.gets[key] != 1 {
		t.Errorf("%d reads of the live generation's record, want 1", st.gets[key])
	}
}

// The first read of another record is enough to refuse the archive for good, even
// if every later read would fail.
func TestLoadConflictOutageV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, third, resigned(t, chain[2]).record)
	b.arch.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(third), Skip: 1, Times: 1, Fault: fake.Fail(errArchiveDown)})
	r := b.pod(t)
	check := b.unchanged(t)
	_, err := r.Load(t.Context())
	checkRejected(t, "Load", err, accounts.ErrArchiveConflict)
	check("conflicting record")

	setRecord(t, b.arch, third, chain[2].record)
	_, err = r.Load(t.Context())
	checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
}

// One Load has read the record of the live generation but not yet used the reply
// when another Load of the same pod confirms that generation.
func TestConcurrentLoadsV2(t *testing.T) {
	// start returns a cold pod whose first read of the last record overlaps
	// during. The archive holds first at that time, or no record if it is nil.
	start := func(t *testing.T, b *bucketsV2, gen uint64, first []byte, during func(r *accounts.Repository)) (*accounts.Repository, error) {
		t.Helper()
		setRecord(t, b.arch, gen, first)
		st := &overtaken{Store: b.arch, key: archiveKey(gen)}
		b.archive.Store = st
		r := b.pod(t)
		st.after = func() { during(r) }
		_, err := r.Load(t.Context())
		if st.after != nil {
			t.Fatal("Load didn't read the record")
		}
		return r, err
	}

	// The other Load finds the right record and caches its confirmation. The
	// conflict still counts.
	t.Run("conflict", func(t *testing.T) {
		b, chain := stateBuckets(t)
		third := chain[2].gen.Directory.GetGeneration()
		r, err := start(t, b, third, resigned(t, chain[2]).record, func(r *accounts.Repository) {
			setRecord(t, b.arch, third, chain[2].record)
			load(t, r)
		})
		checkRejected(t, "Load", err, accounts.ErrArchiveConflict)
		_, err = r.Load(t.Context())
		checkRejected(t, "cached generation", err, accounts.ErrArchiveConflict)
	})

	// The other Load exports the record, so its absence in the reply is no loss, and
	// a second export would fail.
	t.Run("exported", func(t *testing.T) {
		b, chain := stateBuckets(t)
		third := chain[2].gen.Directory.GetGeneration()
		b.arch.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(third), Skip: 1, Fault: fake.Fail(errArchiveDown)})
		r, err := start(t, b, third, nil, func(r *accounts.Repository) { load(t, r) })
		if err != nil {
			t.Errorf("Load: %v", err)
		}
		load(t, r)
	})

	// The exported record is gone again before the first Load continues.
	t.Run("lost", func(t *testing.T) {
		b, chain := stateBuckets(t)
		third := chain[2].gen.Directory.GetGeneration()
		r, err := start(t, b, third, nil, func(r *accounts.Repository) {
			load(t, r)
			setRecord(t, b.arch, third, nil)
		})
		checkRejected(t, "Load", err, objectstore.ErrNotFound)
		_, err = r.Load(t.Context())
		checkRejected(t, "cached generation", err, objectstore.ErrNotFound)
		if read(t, b.arch, archiveKey(third)) != nil {
			t.Error("exported a lost record again")
		}
	})
}

// A cold pod refuses a live generation whose record is behind a delete marker. A
// new export would hide the deletion.
func TestLoadHiddenRecordV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, third, nil)
	st := b.markerStore(t)
	st.hidden = archiveKey(third)
	r := b.pod(t)
	_, err := r.Load(t.Context())
	checkRejected(t, "Load", err, accounts.ErrRetention)
	if st.puts != 0 {
		t.Error("wrote on top of a delete marker")
	}

	st.hidden = ""
	setRecord(t, b.arch, third, chain[2].record)
	_, err = r.Load(t.Context())
	checkRejected(t, "Load after repair", err, accounts.ErrRetention)
}

// The delete marker appears after the lookups that precede the live write, so
// only the read before the export can find it.
func TestWriteHiddenRecordV2(t *testing.T) {
	// hideOnWrite hides the record of gen as soon as the pod writes its intent.
	hideOnWrite := func(t *testing.T, b *bucketsV2, gen uint64) *exportStore {
		t.Helper()
		st := b.markerStore(t)
		b.opts.Store = &exportStore{
			retainedStore: &retainedStore{Store: b.live, t: t},
			after:         func() { st.hidden = archiveKey(gen) },
		}
		return st
	}
	for name, do := range map[string]func(t *testing.T) (*accounts.Repository, *exportStore, error){
		"Initialize": func(t *testing.T) (*accounts.Repository, *exportStore, error) {
			t.Helper()
			b := newBucketsV2(t, config(directoryV2(initialize)))
			st := hideOnWrite(t, b, 1)
			r := b.pod(t)
			_, err := r.Initialize(t.Context(), operator)
			return r, st, err
		},
		"Replace": func(t *testing.T) (*accounts.Repository, *exportStore, error) {
			t.Helper()
			b, chain := stateBuckets(t)
			st := hideOnWrite(t, b, chain[2].gen.Directory.GetGeneration()+1)
			r := b.pod(t)
			s, err := r.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.Replace(t.Context(), operator, s, bindTo("zoe"))
			return r, st, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, st, err := do(t)
			checkRejected(t, name, err, accounts.ErrRetention)
			if st.puts != 0 {
				t.Error("wrote on top of a delete marker")
			}
			_, err = r.Load(t.Context())
			checkRejected(t, "Load", err, accounts.ErrRetention)
		})
	}
}

// lookupStore is an archive that looks something up after it got the record at
// key, as the S3 archive does for the retention. The lookup runs once and fails.
type lookupStore struct {
	*fake.Store
	key    string
	lookup func()
}

func (s *lookupStore) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, version)
	if err != nil || key != s.key || s.lookup == nil {
		return o, err
	}
	_ = o.Body.Close()
	accounts.RecordFound(ctx)
	f := s.lookup
	s.lookup = nil
	f()
	return nil, errArchiveDown
}

// Finding the successor ends the use of the cached credential state at once,
// while the lookup that follows still runs.
func TestRecordFoundDuringLookupV2(t *testing.T) {
	b, chain := stateBuckets(t)
	third := chain[2].gen.Directory.GetGeneration()
	setRecord(t, b.arch, third, nil)
	b.setLive(t, chain[1])
	st := &lookupStore{Store: b.arch, key: archiveKey(third)}
	b.archive.Store = st
	r := b.pod(t)
	c := accounts.NewCredentialChecker(t.Context(), r)
	wantAccepts(t, "cached", c, false)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	b.commit(t, chain[2])
	b.setLive(t, chain[1])
	check := b.unchanged(t)
	st.lookup = func() {
		wantUndecided(t, "during the lookup", c, accounts.ErrRollback)
		wantLoadError(t, "during the lookup", r, accounts.ErrRollback)
	}
	_, err = r.Replace(t.Context(), operator, s, bindTo("zoe"))
	wantUnavailable(t, "Replace", err, errArchiveDown)
	if st.lookup != nil {
		t.Fatal("Replace didn't look for the next generation")
	}
	check("rolled back")
}

// Pods that race to bind the same subjects agree, and keep the state records.
func TestCompetingBindsV2(t *testing.T) {
	const pods = 4
	b, chain := stateBuckets(t)
	var (
		wg   sync.WaitGroup
		ids  [pods]string
		errs [pods]error
	)
	for i := range pods {
		r := b.pod(t)
		wg.Go(func() { ids[i], errs[i] = r.GetOrBind(t.Context(), operator, b.opts.Config.Issuer, "zoe") })
	}
	wg.Wait()
	for i := range pods {
		if errs[i] != nil || ids[i] == "" || ids[i] != ids[0] {
			t.Errorf("pod %d: got %q, %v, want %q", i, ids[i], errs[i], ids[0])
		}
	}
	d, last := load(t, b.pod(t)), chain[2].gen.Directory
	if d.GetGeneration() != last.GetGeneration()+1 || !sameStates(d, last) {
		t.Errorf("got %v", d)
	}
}

func TestArchiveStoreHasRecord(t *testing.T) {
	b, chain := stateBuckets(t)
	a := openArchive(t, accounts.NewArchiveStoreV2, b.archive)
	last := chain[2].gen.Directory.GetGeneration()
	for gen, want := range map[uint64]bool{last: true, last + 1: false} {
		if got, err := a.HasRecord(t.Context(), gen); got != want || err != nil {
			t.Errorf("generation %d: got %t, %v, want %t", gen, got, err, want)
		}
	}

	// Whatever is at the key counts, even if no reader would accept it.
	setRecord(t, b.arch, last+1, []byte("other"))
	if got, err := a.HasRecord(t.Context(), last+1); !got || err != nil {
		t.Errorf("invalid record: got %t, %v, want true", got, err)
	}

	b.arch.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errArchiveDown)})
	got, err := a.HasRecord(t.Context(), last)
	wantUnavailable(t, "outage", err, errArchiveDown)
	if got {
		t.Error("outage: reported a record")
	}
	b.arch.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(accounts.ErrRetention)})
	got, err = a.HasRecord(t.Context(), last)
	wantRefused(t, "hidden record", err, accounts.ErrRetention)
	if got {
		t.Error("hidden record: reported a record")
	}
}
