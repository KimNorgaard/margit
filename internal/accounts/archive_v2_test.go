package accounts_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// stepV2 is one mutation, and the state record it leaves if it changes one.
type stepV2 struct {
	mutation margitv1.AccountMutation
	state    *margitv1.AccountState
}

// archiveChainV2 signs d, which starts a version 2 epoch, and one successor per
// step. Step i has event 60+i, except that a bind has event 30.
func archiveChainV2(tb testing.TB, d *margitv1.AccountDirectory, steps ...stepV2) []archivedGen {
	tb.Helper()
	start := d.GetGeneration()
	out := make([]archivedGen, 0, 1+len(steps))
	add := func(d *margitv1.AccountDirectory) {
		a := archivedGen{gen: archiveGeneration(tb, signingtest.Signer(), d), c: config(d)}
		a.c.StartGeneration = start
		var err error
		if a.record, err = accounts.EncodeRecordV2(a.gen); err != nil {
			tb.Fatalf("generation %d: %v", d.GetGeneration(), err)
		}
		out = append(out, a)
	}
	add(d)
	for i, s := range steps {
		prev := out[i].gen
		n := successor(prev.Directory, prev.Envelope, s.mutation)
		n.WriterToken = bytes.Repeat([]byte{byte(100 + i)}, 16)
		if s.mutation != bind {
			n.EventId = id(60 + i)
		}
		if s.state != nil {
			setState(n, s.state)
		}
		add(n)
	}
	return out
}

// stateChain starts with accounts 10 suspended and 11 active. It adds a state
// record at the end and replaces the first and the middle one, between every
// other routine mutation.
func stateChain(tb testing.TB) []archivedGen {
	tb.Helper()
	return archiveChainV2(tb, directoryV2(recovery),
		stepV2{bind, nil},
		stepV2{suspend, state(12, true, 0, 61)},
		stepV2{reactivate, state(10, false, 200, 62)},
		stepV2{setClients, nil},
		stepV2{suspend, state(11, true, 100, 64)},
		stepV2{resign, nil},
		stepV2{suspend, state(10, true, 200, 66)},
	)
}

// editRecord returns the delta record b with one change.
func editRecord(t *testing.T, b []byte, change func(r *margitv1.AccountArchiveRecord, d *margitv1.AccountArchiveDelta)) []byte {
	t.Helper()
	r, d := &margitv1.AccountArchiveRecord{}, &margitv1.AccountArchiveDelta{}
	if err := proto.Unmarshal(b, r); err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(r.GetDelta(), d); err != nil {
		t.Fatal(err)
	}
	change(r, d)
	r.Delta = marshal(t, d)
	return marshal(t, r)
}

// editIntent returns the intent of g with one change, signed again.
func editIntent(t *testing.T, g accounts.Generation, change func(e *margitv1.AuditEvent)) *margitv1.SignedAuditEvent {
	t.Helper()
	e := &margitv1.AuditEvent{}
	if err := proto.Unmarshal(g.Intent.GetEvent(), e); err != nil {
		t.Fatal(err)
	}
	change(e)
	return signEvent(t, signingtest.Signer(), e)
}

func TestReplayV2(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for name, h := range map[string][]archivedGen{
		"recovery": stateChain(t),
		"recovery without states": archiveChainV2(t, withStates(directoryV2(recovery)),
			stepV2{suspend, state(11, true, 0, 60)}, stepV2{suspend, state(10, true, 0, 61)}),
		"initialize": archiveChainV2(t, directoryV2(initialize),
			stepV2{bind, nil}, stepV2{suspend, state(12, true, 0, 61)}, stepV2{reactivate, state(12, false, 200, 62)}),
	} {
		r, err := accounts.NewReplayV2(t.Context(), v, h[0].c, h[0].record)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for i, a := range h {
			if i > 0 {
				if err := r.Next(t.Context(), a.c, a.record); err != nil {
					t.Fatalf("%s: record %d: %v", name, i, err)
				}
			}
			checkGeneration(t, r.Generation(), a.gen)
			again, err := accounts.EncodeRecordV2(r.Generation())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(again, a.record) {
				t.Errorf("%s: record %d has another encoding after replay", name, i)
			}
		}
	}
}

func TestEncodeRecordV2Rejects(t *testing.T) {
	type (
		gen   = accounts.Generation
		event = margitv1.AuditEvent
	)
	_, v1 := archiveChain(t, directory(recovery), bind)
	for _, a := range v1 {
		if _, err := accounts.EncodeRecordV2(a.gen); !errors.Is(err, accounts.ErrSchemaVersion) {
			t.Errorf("version 1, generation %d: got %v, want ErrSchemaVersion", a.gen.Directory.GetGeneration(), err)
		}
	}

	h := archiveChainV2(t, directoryV2(recovery), stepV2{suspend, state(11, true, 100, 60)}, stepV2{resign, nil})
	directory := func(change func(d *margitv1.AccountDirectory)) func(g *gen) {
		return func(g *gen) {
			change(g.Directory)
			g.Envelope = marshal(t, envelope(t, marshal(t, g.Directory)))
		}
	}
	intent := func(change func(e *event)) func(g *gen) {
		return func(g *gen) { g.Intent = editIntent(t, *g, change) }
	}
	for name, tt := range map[string]struct {
		i      int
		change func(g *gen)
		want   error
	}{
		"schema version 3":         {1, directory(func(d *margitv1.AccountDirectory) { d.SchemaVersion = 3 }), accounts.ErrSchemaVersion},
		"suspend without state":    {1, directory(func(d *margitv1.AccountDirectory) { d.States = d.GetStates()[:1] }), accounts.ErrRecord},
		"resign changes a state":   {2, directory(func(d *margitv1.AccountDirectory) { d.States[1].EventId = d.GetEventId() }), accounts.ErrRecord},
		"snapshot, invalid states": {0, directory(func(d *margitv1.AccountDirectory) { d.States[1].AccountId = id(10) }), accounts.ErrRecord},
		"other directory":          {1, func(g *gen) { g.Directory.States[0].Suspended = false }, accounts.ErrCorrupt},
		"no token ID":              {1, intent(func(e *event) { e.ActorTokenId = "" }), accounts.ErrIntentMismatch},
		"no actor":                 {1, intent(func(e *event) { e.Actor = "" }), accounts.ErrIntentMismatch},
		"intent of other account":  {1, intent(func(e *event) { e.GetAccountDirectoryIntent().AccountId = id(10) }), accounts.ErrIntentMismatch},
		"intent of other mutation": {1, intent(func(e *event) { e.GetAccountDirectoryIntent().Mutation = reactivate }), accounts.ErrIntentMismatch},
	} {
		g := h[tt.i].gen
		g.Directory = proto.CloneOf(g.Directory)
		tt.change(&g)
		if _, err := accounts.EncodeRecordV2(g); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

// Neither version replays or archives a record of the other, or a directory of
// the other version in a record of its own.
func TestReplayVersions(t *testing.T) {
	type (
		rec   = margitv1.AccountArchiveRecord
		delta = margitv1.AccountArchiveDelta
	)
	v, v1 := archiveChain(t, directory(recovery), resign)
	v2 := archiveChainV2(t, withStates(directoryV2(recovery)), stepV2{resign, nil}, stepV2{suspend, state(10, true, 0, 61)})

	r1, err := accounts.NewReplay(t.Context(), v, v1[0].c, v1[0].record)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := accounts.NewReplayV2(t.Context(), v, v2[0].c, v2[0].record)
	if err != nil {
		t.Fatal(err)
	}
	_, err = accounts.NewReplay(t.Context(), v, v2[0].c, v2[0].record)
	wantRefused(t, "version 1 replay of a version 2 snapshot", err, accounts.ErrRecord)
	_, err = accounts.NewReplayV2(t.Context(), v, v1[0].c, v1[0].record)
	wantRefused(t, "version 2 replay of a version 1 snapshot", err, accounts.ErrRecord)
	for _, a := range v2[1:] {
		wantRefused(t, "version 1 replay of a version 2 delta", r1.Next(t.Context(), a.c, a.record), accounts.ErrRecord)
	}
	wantRefused(t, "version 2 replay of a version 1 delta", r2.Next(t.Context(), v1[1].c, v1[1].record), accounts.ErrRecord)

	snapshot := marshal(t, &rec{SchemaVersion: accounts.SchemaVersion2, Snapshot: v1[0].gen.Envelope, Intent: marshal(t, v1[0].gen.Intent)})
	_, err = accounts.NewReplayV2(t.Context(), v, v1[0].c, snapshot)
	wantRefused(t, "version 1 snapshot in a version 2 record", err, accounts.ErrSchemaVersion)

	// These directories are signed and follow the start of the epoch in all but
	// their version.
	for name, tt := range map[string]struct {
		r     *accounts.Replay
		start archivedGen
		next  archivedGen
		other uint32
	}{
		"version 2 directory in a version 1 delta": {r1, v1[0], v1[1], accounts.SchemaVersion2},
		"version 1 directory in a version 2 delta": {r2, v2[0], v2[1], accounts.SchemaVersion},
	} {
		n := proto.CloneOf(tt.next.gen.Directory)
		n.SchemaVersion = tt.other
		se := envelope(t, marshal(t, n))
		sum := sha512.Sum384(marshal(t, se))
		b := editRecord(t, tt.next.record, func(_ *rec, d *delta) {
			d.Header.SchemaVersion, d.Signatures, d.Sha384 = tt.other, se.GetSignatures(), sum[:]
		})
		wantRefused(t, name, tt.r.Next(t.Context(), tt.next.c, b), accounts.ErrSchemaVersion)
		checkGeneration(t, tt.r.Generation(), tt.start.gen)
	}

	// An archive replays version 1 unless the caller selects version 2.
	st := &retainedStore{Store: fake.New(now), t: t}
	for _, a := range v2 {
		setRecord(t, st.Store, a.gen.Directory.GetGeneration(), a.record)
	}
	o := accounts.ArchiveOptions{Store: st, Verifier: v, Config: v2[0].c}
	wantRefused(t, "ReplayFenced", refuseReplay(t, o), accounts.ErrRecord)
}

func TestReplayNextV2Rejects(t *testing.T) {
	type (
		rec   = margitv1.AccountArchiveRecord
		delta = margitv1.AccountArchiveDelta
		event = margitv1.AuditEvent
	)
	v := signingtest.Verifier(t, fake.New(now))
	h := archiveChainV2(t, directoryV2(recovery), stepV2{suspend, state(11, true, 100, 60)}, stepV2{resign, nil})
	r, err := accounts.NewReplayV2(t.Context(), v, h[0].c, h[0].record)
	if err != nil {
		t.Fatal(err)
	}
	intent := func(change func(e *event)) func(r *rec, d *delta) {
		return func(r *rec, _ *delta) { r.Intent = marshal(t, editIntent(t, h[1].gen, change)) }
	}
	for name, tt := range map[string]struct {
		change func(r *rec, d *delta)
		want   error
	}{
		"no changed state":         {func(_ *rec, d *delta) { d.Changed = nil }, accounts.ErrRecord},
		"empty changed state":      {func(_ *rec, d *delta) { d.Changed = &margitv1.AccountState{} }, accounts.ErrRecord},
		"changed by another event": {func(_ *rec, d *delta) { d.Changed.EventId = id(51) }, accounts.ErrRecord},
		"another account":          {func(_ *rec, d *delta) { d.Changed.AccountId = id(10) }, accounts.ErrRecord},
		"suspension lifted":        {func(_ *rec, d *delta) { d.Changed.Suspended = false }, accounts.ErrRecord},
		"states in the header":     {func(_ *rec, d *delta) { d.Header.States = h[1].gen.Directory.GetStates() }, accounts.ErrRecord},
		"bindings in the header":   {func(_ *rec, d *delta) { d.Header.Bindings = h[1].gen.Directory.GetBindings() }, accounts.ErrRecord},
		"another mutation":         {func(_ *rec, d *delta) { d.Header.Mutation = reactivate }, accounts.ErrRecord},
		"mutation without a state": {func(_ *rec, d *delta) { d.Header.Mutation = resign }, accounts.ErrRecord},
		"schema version 3":         {func(r *rec, _ *delta) { r.SchemaVersion = 3 }, accounts.ErrRecord},
		"unknown field in changed": {func(_ *rec, d *delta) { d.GetChanged().ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
		"oversized delta":          {func(_ *rec, d *delta) { d.Changed.AccountId = strings.Repeat("0", 32<<10) }, accounts.ErrRecord},
		"forged cutoff, matching digest": {func(_ *rec, d *delta) {
			n := proto.CloneOf(h[1].gen.Directory)
			n.States[1].NotBefore = nil
			d.Changed.NotBefore = nil
			sum := sha512.Sum384(marshal(t, &margitv1.SignedAccountDirectory{Directory: marshal(t, n), Signatures: d.GetSignatures()}))
			d.Sha384 = sum[:]
		}, signing.ErrSignature},
		"intent without token ID":  {intent(func(e *event) { e.ActorTokenId = "" }), accounts.ErrIntentMismatch},
		"intent without actor":     {intent(func(e *event) { e.Actor = "" }), accounts.ErrIntentMismatch},
		"intent of other account":  {intent(func(e *event) { e.GetAccountDirectoryIntent().AccountId = id(10) }), accounts.ErrIntentMismatch},
		"intent of other mutation": {intent(func(e *event) { e.GetAccountDirectoryIntent().Mutation = reactivate }), accounts.ErrIntentMismatch},
		"intent of other event":    {intent(func(e *event) { e.Id = id(90) }), accounts.ErrIntentMismatch},
	} {
		wantRefused(t, name, r.Next(t.Context(), h[1].c, editRecord(t, h[1].record, tt.change)), tt.want)
	}

	// Each of these directories is valid and signed on its own, and has a record.
	start := h[0].gen
	for name, tt := range map[string]struct {
		mutation margitv1.AccountMutation
		states   []*margitv1.AccountState
		want     error
	}{
		"suspends a suspended":       {suspend, []*margitv1.AccountState{state(10, true, 0, 30), state(11, false, 100, 51)}, accounts.ErrSuccessor},
		"suspension moves a cutoff":  {suspend, []*margitv1.AccountState{state(10, true, 0, 50), state(11, true, 200, 30)}, accounts.ErrSuccessor},
		"suspension lifts another":   {suspend, []*margitv1.AccountState{state(10, false, 100, 50), state(11, true, 100, 30)}, accounts.ErrRecord},
		"suspension drops another":   {suspend, []*margitv1.AccountState{state(11, true, 100, 30)}, accounts.ErrRecord},
		"resign lifts a suspension":  {resign, []*margitv1.AccountState{state(10, false, 100, 50), state(11, false, 100, 51)}, accounts.ErrRecord},
		"set clients drops a record": {setClients, []*margitv1.AccountState{state(11, false, 100, 51)}, accounts.ErrRecord},
	} {
		n := successor(start.Directory, start.Envelope, tt.mutation)
		n.States = tt.states
		b, err := accounts.EncodeRecordV2(archiveGeneration(t, signingtest.Signer(), n))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		c := config(n)
		c.StartGeneration = h[0].c.StartGeneration
		wantRefused(t, name, r.Next(t.Context(), c, b), tt.want)
	}
	wantRefused(t, "skipped generation", r.Next(t.Context(), h[2].c, h[2].record), accounts.ErrSuccessor)

	// A rejected record leaves the replay where it was.
	checkGeneration(t, r.Generation(), h[0].gen)
	if err := r.Next(t.Context(), h[1].c, h[1].record); err != nil {
		t.Fatal(err)
	}

	// Replacing a state record by itself rebuilds the signed directory.
	for _, s := range h[1].gen.Directory.GetStates() {
		b := editRecord(t, h[2].record, func(_ *rec, d *delta) { d.Changed = s })
		wantRefused(t, "resign repeats the state of "+s.GetAccountId(), r.Next(t.Context(), h[2].c, b), accounts.ErrRecord)
	}
	if err := r.Next(t.Context(), h[2].c, h[2].record); err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, r.Generation(), h[2].gen)
}

// The delta stays small in a full directory with the largest configuration.
func TestReplayFullDirectoryV2(t *testing.T) {
	bindings, states := fullV2(t)
	d := directoryV2(recovery)
	d.Bindings, d.States = bindings[:len(states)], states[1:]
	d.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-8)
	client := strings.Repeat("c", accounts.MaxClientIDSize-1)
	d.Clients = &margitv1.AccountClients{Browser: client + "1", Cli: client + "2", Forge: client + "3"}
	h := archiveChainV2(t, d,
		stepV2{suspend, state(1_000_000, true, 0, 60)}, stepV2{reactivate, state(1_000_000, false, lastNotBefore, 61)})

	r, err := accounts.NewReplayV2(t.Context(), signingtest.Verifier(t, fake.New(now)), h[0].c, h[0].record)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range h[1:] {
		if n := len(a.record); n > 32<<10 {
			t.Errorf("delta record takes %d bytes", n)
		}
		if err := r.Next(t.Context(), a.c, a.record); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(r.Generation().Envelope, a.gen.Envelope) {
			t.Error("other envelope")
		}
	}
}

// Whatever version 2 record replays has one encoding.
func FuzzReplayV2(f *testing.F) {
	h := archiveChainV2(f, directoryV2(recovery), stepV2{suspend, state(11, true, 100, 60)}, stepV2{resign, nil})
	for _, a := range h {
		f.Add(a.record)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		check := func(r *accounts.Replay) {
			again, err := accounts.EncodeRecordV2(r.Generation())
			if err != nil {
				t.Fatalf("replayed a generation with no record: %v", err)
			}
			if !bytes.Equal(again, b) {
				t.Fatal("replayed a record with another encoding")
			}
		}
		if r, err := accounts.NewReplayV2(t.Context(), acceptAll{}, h[0].c, b); err == nil {
			check(r)
		}

		// Try b as a suspension and as the re-sign after it.
		r, err := accounts.NewReplayV2(t.Context(), acceptAll{}, h[0].c, h[0].record)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range h[1:] {
			if err := r.Next(t.Context(), a.c, b); err == nil {
				check(r)
				return
			}
			if err := r.Next(t.Context(), a.c, a.record); err != nil {
				t.Fatal(err)
			}
		}
	})
}
