package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// retainedStore reports a retention for each record it returns, and fails the
// test on a write.
type retainedStore struct {
	*fake.Store
	t       *testing.T
	expired string // The key of a record whose retention has ended.
	hidden  string // The key of a record behind a delete marker. A Put still succeeds.
	last    string
}

func (s *retainedStore) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	if key == s.hidden {
		return nil, fmt.Errorf("%w: delete marker", accounts.ErrRetention)
	}
	o, err := s.Store.Get(ctx, key, version)
	if err == nil {
		s.last = key
	}
	return o, err
}

func (s *retainedStore) Put(_ context.Context, key string, _ io.ReadSeeker, _ int64, _ objectstore.Condition) (objectstore.Version, error) {
	s.t.Errorf("replay wrote %s", key)
	return "", objectstore.ErrUnknownOutcome
}

func (s *retainedStore) RetainedUntil() time.Time {
	if s.last == s.expired {
		return time.Now().Add(-time.Hour)
	}
	return time.Now().Add(time.Hour)
}

// fencedArchive is filledArchive, which holds generations 1 to 4, behind a
// retainedStore.
func fencedArchive(t *testing.T) (*retainedStore, []accounts.Generation, accounts.ArchiveOptions) {
	t.Helper()
	st, chain, o := filledArchive(t)
	rs := &retainedStore{Store: st, t: t}
	o.Store = rs
	return rs, chain, o
}

// refuseReplay checks that ReplayFenced returns an error and no generation.
func refuseReplay(t *testing.T, o accounts.ArchiveOptions) error {
	t.Helper()
	g, err := newArchive(t, o).ReplayFenced(t.Context())
	if err == nil {
		t.Error("ReplayFenced accepted the archive")
	}
	if g.Directory != nil || g.Envelope != nil || g.Intent != nil {
		t.Errorf("ReplayFenced returned generation %d with an error", g.Directory.GetGeneration())
	}
	return err
}

func TestReplayFenced(t *testing.T) {
	st, chain, o := fencedArchive(t)
	a := newArchive(t, o)
	got, err := a.ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, chain[3])

	setRecord(t, st.Store, 5, archiveRecord(t, chain[4]))
	if got, err = a.ReplayFenced(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, chain[4])
}

func TestReplayFencedStartOnly(t *testing.T) {
	st, chain, o := fencedArchive(t)
	o.ClientChanges = nil
	for gen := uint64(2); gen <= 4; gen++ {
		setRecord(t, st.Store, gen, nil)
	}
	got, err := newArchive(t, o).ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, chain[0])
}

// An epoch that a recovery started begins at a later generation.
func TestReplayFencedRecoveredEpoch(t *testing.T) {
	v, h := archiveChain(t, directory(recovery), bind, resign)
	st := &retainedStore{Store: fake.New(now), t: t}
	for _, a := range h {
		setRecord(t, st.Store, a.gen.Directory.GetGeneration(), a.record)
	}
	got, err := newArchive(t, accounts.ArchiveOptions{Store: st, Verifier: v, Config: h[0].c}).ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, h[2].gen)
}

// The archive alone can't show that its last record was lost, so a caller must
// reconcile the result with the live directory.
func TestReplayFencedLostTail(t *testing.T) {
	st, chain, o := fencedArchive(t)
	setRecord(t, st.Store, 4, nil)
	got, err := newArchive(t, o).ReplayFenced(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, got, chain[2])
}

func TestReplayFencedRejects(t *testing.T) {
	st, chain, o := fencedArchive(t)
	rec := func(gen int) []byte { return archiveRecord(t, chain[gen-1]) }
	fork := archiveRecord(t, archiveGeneration(t, signingtest.Signer(), chain[2].Directory))
	for name, tt := range map[string]struct {
		records map[uint64][]byte
		want    error
	}{
		"no start":                     {map[uint64][]byte{1: nil}, objectstore.ErrNotFound},
		"empty archive":                {map[uint64][]byte{1: nil, 2: nil, 3: nil, 4: nil}, objectstore.ErrNotFound},
		"gap":                          {map[uint64][]byte{3: nil}, accounts.ErrMismatch},
		"ends before a client change":  {map[uint64][]byte{3: nil, 4: nil}, accounts.ErrMismatch},
		"starts with a delta":          {map[uint64][]byte{1: rec(2)}, accounts.ErrRecord},
		"snapshot inside the epoch":    {map[uint64][]byte{2: rec(1)}, accounts.ErrRecord},
		"record of a later generation": {map[uint64][]byte{2: rec(3)}, accounts.ErrSuccessor},
		"repeated record":              {map[uint64][]byte{3: rec(2)}, accounts.ErrSuccessor},
		"fork":                         {map[uint64][]byte{3: fork}, accounts.ErrSuccessor},
		"truncated last record":        {map[uint64][]byte{4: rec(4)[:20]}, accounts.ErrRecord},
		"empty record at the end":      {map[uint64][]byte{5: {}}, accounts.ErrRecord},
		"oversized":                    {map[uint64][]byte{4: make([]byte, accounts.MaxRecordSize+2)}, accounts.ErrRecord},
	} {
		for gen, b := range tt.records {
			setRecord(t, st.Store, gen, b)
		}
		wantRefused(t, name, refuseReplay(t, o), tt.want)

		for gen := 1; gen <= 4; gen++ {
			setRecord(t, st.Store, uint64(gen), rec(gen))
		}
		setRecord(t, st.Store, 5, nil)
	}
	if _, err := newArchive(t, o).ReplayFenced(t.Context()); err != nil {
		t.Errorf("restored archive: %v", err)
	}
}

// A record after the first absent one proves a gap, without help from the
// client changes.
func TestReplayFencedGap(t *testing.T) {
	st, _, o := fencedArchive(t)
	o.ClientChanges = nil
	setRecord(t, st.Store, 2, nil)
	wantRefused(t, "gap", refuseReplay(t, o), objectstore.ErrNotFound)

	// Finding the later record is enough, even if the rest of its read fails.
	o.Store = &exportStore{retainedStore: st, cut: archiveKey(3)}
	wantRefused(t, "failed after find", refuseReplay(t, o), objectstore.ErrNotFound)
}

func TestReplayFencedClientChanges(t *testing.T) {
	_, chain, o := fencedArchive(t)
	clients := chain[2].Directory.GetClients()
	for name, changes := range map[string][]accounts.ClientChange{
		"unlisted":        nil,
		"too early":       {{Generation: 2, Clients: clients}},
		"after the end":   {{Generation: 3, Clients: clients}, {Generation: 5, Clients: chain[0].Directory.GetClients()}},
		"another clients": {{Generation: 3, Clients: &margitv1.AccountClients{Browser: "web3", Cli: "cli"}}},
	} {
		o.ClientChanges = changes
		wantRefused(t, name, refuseReplay(t, o), accounts.ErrMismatch)
	}
}

func TestReplayFencedRetention(t *testing.T) {
	st, _, o := fencedArchive(t)
	for gen := uint64(1); gen <= 4; gen++ {
		st.expired = archiveKey(gen)
		wantRefused(t, st.expired, refuseReplay(t, o), accounts.ErrRetention)
	}

	// A store that can't show a retention proves nothing.
	o.Store = st.Store
	wantRefused(t, "no retention reported", refuseReplay(t, o), accounts.ErrConfig)
}

func TestReplayFencedKeys(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	chain := storedChain(t, old, cur)
	st, ks := &retainedStore{Store: fake.New(now), t: t}, fake.New(now)
	oldIDs, curIDs := publishKeys(t, ks, old), publishKeys(t, ks, cur)
	both := slices.Concat(oldIDs, curIDs)
	for _, g := range chain {
		setRecord(t, st.Store, g.Directory.GetGeneration(), archiveRecord(t, g))
	}
	for name, v := range map[string]*signing.Verifier{
		"retired": signing.NewVerifier(ks, curIDs, nil),
		"revoked": signing.NewVerifier(ks, both, oldIDs),
	} {
		o := archiveOptions(chain, st.Store, v)
		o.Store = st
		wantRefused(t, name, refuseReplay(t, o), signing.ErrSignature)
	}
}

// endorsing accepts every audit event, as Verify does for an endorsed one.
type endorsing struct{ *signing.Verifier }

func (endorsing) Verify(context.Context, string, []byte, []*margitv1.Signature) error { return nil }

// An endorsement makes an old intent valid elsewhere. Here only a trusted key
// counts.
func TestReplayFencedEndorsedIntent(t *testing.T) {
	st, chain, o := fencedArchive(t)
	g := chain[3]
	g.Intent = archiveGeneration(t, signingtest.NewSigner(t), g.Directory).Intent
	setRecord(t, st.Store, 4, archiveRecord(t, g))
	o.Verifier = endorsing{signingtest.Verifier(t, fake.New(now))}
	wantRefused(t, "endorsed intent", refuseReplay(t, o), signing.ErrSignature)
}

// Generation 5 is the first absent one, and 6 is read to find a gap. A failure
// at either proves no absence.
func TestReplayFencedOutage(t *testing.T) {
	st, chain, o := fencedArchive(t)
	for gen := uint64(1); gen <= 6; gen++ {
		st.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(errArchiveDown)})
		wantUnavailable(t, archiveKey(gen), refuseReplay(t, o), errArchiveDown)
	}
	got, err := newArchive(t, o).ReplayFenced(t.Context())
	if err != nil {
		t.Fatalf("after the outage: %v", err)
	}
	checkGeneration(t, got, chain[3])

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := newArchive(t, o).ReplayFenced(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %v", err)
	}
}
