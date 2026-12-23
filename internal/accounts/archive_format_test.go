package accounts_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// archivedGen is a verified generation, its configuration and its record.
type archivedGen struct {
	gen    accounts.Generation
	c      accounts.Config
	record []byte
}

// archiveChain signs d, which starts an epoch, and one successor per mutation.
// It returns their records and a verifier for them.
func archiveChain(tb testing.TB, d *margitv1.AccountDirectory, next ...margitv1.AccountMutation) (*signing.Verifier, []archivedGen) {
	tb.Helper()
	st := fake.New(now)
	v := signingtest.Verifier(tb, st)
	start := d.GetGeneration()
	out := make([]archivedGen, 1, 1+len(next))
	out[0] = archiveGen(tb, st, v, start, d)
	for i, m := range next {
		prev := out[i].gen
		n := successor(prev.Directory, prev.Envelope, m)
		n.WriterToken = bytes.Repeat([]byte{byte(100 + i)}, 16)
		out = append(out, archiveGen(tb, st, v, start, n))
	}
	return v, out
}

// archiveGen records the intent of d, puts the ID of that event in d, signs d and
// encodes its record.
func archiveGen(tb testing.TB, st *fake.Store, v *signing.Verifier, start uint64, d *margitv1.AccountDirectory) archivedGen {
	tb.Helper()
	in := &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    d.GetMutation(),
	}
	var bound *margitv1.AccountBinding
	for _, b := range d.GetBindings() {
		if b.GetEventId() == d.GetEventId() {
			bound = b
			in.Issuer, in.Subject, in.AccountId = d.GetIssuer(), b.GetSubject(), b.GetAccountId()
		}
	}
	event, err := accounts.WriteIntent(tb.Context(), audit.NewWriter(st, signingtest.Signer(), now), operator, in)
	if err != nil {
		tb.Fatal(err)
	}
	d.EventId = event
	if bound != nil {
		bound.EventId = event
	}
	if d.GetMutation() == initialize {
		d.InitEventId = event
	}

	a := archivedGen{c: config(d)}
	a.c.StartGeneration = start
	a.gen.Directory = d
	if a.gen.Envelope, err = accounts.Encode(signingtest.Signer(), a.c, d); err != nil {
		tb.Fatal(err)
	}
	if a.gen.Intent, _, err = audit.Read(tb.Context(), st, v, audit.Prefix+event); err != nil {
		tb.Fatal(err)
	}
	if a.record, err = accounts.EncodeRecord(a.gen); err != nil {
		tb.Fatal(err)
	}
	return a
}

func checkGeneration(t *testing.T, got, want accounts.Generation) {
	t.Helper()
	if !bytes.Equal(got.Envelope, want.Envelope) {
		t.Errorf("generation %d: other envelope", want.Directory.GetGeneration())
	}
	if !proto.Equal(got.Directory, want.Directory) {
		t.Errorf("generation %d: got %v, want %v", want.Directory.GetGeneration(), got.Directory, want.Directory)
	}
	if !proto.Equal(got.Intent, want.Intent) {
		t.Errorf("generation %d: other intent", want.Directory.GetGeneration())
	}
}

func TestReplay(t *testing.T) {
	for _, first := range []margitv1.AccountMutation{initialize, recovery} {
		v, h := archiveChain(t, directory(first), bind, setClients, resign)
		r, err := accounts.NewReplay(t.Context(), v, h[0].c, h[0].record)
		if err != nil {
			t.Fatalf("%s: %v", first, err)
		}
		for i, a := range h {
			if i > 0 {
				if err := r.Next(t.Context(), a.c, a.record); err != nil {
					t.Fatalf("%s: record %d: %v", first, i, err)
				}
				if bytes.Contains(a.record, []byte("alice")) {
					t.Errorf("%s: record %d repeats an unchanged binding", first, i)
				}
			}
			checkGeneration(t, r.Generation(), a.gen)

			// Any pod must reproduce the record from what it read.
			again, err := accounts.EncodeRecord(r.Generation())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(again, a.record) {
				t.Errorf("%s: record %d has another encoding after replay", first, i)
			}
		}
	}
}

// Every release must write these bytes, or an existing record stops matching.
func TestEncodeRecordCanonical(t *testing.T) {
	signatures := func(b []byte, n protowire.Number, sigs []*margitv1.Signature) []byte {
		for _, s := range sigs {
			sb := appendBytes(nil, 1, []byte(s.GetAlgorithm()))
			sb = appendBytes(sb, 2, []byte(s.GetKeyId()))
			b = appendBytes(b, n, appendBytes(sb, 3, s.GetValue()))
		}
		return b
	}
	_, h := archiveChain(t, directory(recovery), bind, resign)
	for i, a := range slices.Concat(h, stateChain(t)) {
		want := appendUint(nil, 1, uint64(a.gen.Directory.GetSchemaVersion()))
		if a.gen.Directory.GetMutation() == recovery {
			want = appendBytes(want, 2, a.gen.Envelope)
		} else {
			se := &margitv1.SignedAccountDirectory{}
			if err := proto.Unmarshal(a.gen.Envelope, se); err != nil {
				t.Fatal(err)
			}
			header := proto.CloneOf(a.gen.Directory)
			header.Bindings, header.States = nil, nil
			delta := appendBytes(nil, 1, canonical(header))
			for _, b := range a.gen.Directory.GetBindings() {
				if b.GetEventId() == header.GetEventId() {
					bb := appendBytes(nil, 1, []byte(b.GetSubject()))
					bb = appendBytes(bb, 2, []byte(b.GetAccountId()))
					delta = appendBytes(delta, 2, appendBytes(bb, 3, []byte(b.GetEventId())))
				}
			}
			delta = signatures(delta, 3, se.GetSignatures())
			sum := sha512.Sum384(a.gen.Envelope)
			delta = appendBytes(delta, 4, sum[:])
			for _, s := range a.gen.Directory.GetStates() {
				if s.GetEventId() == header.GetEventId() {
					delta = appendBytes(delta, 5, canonicalState(s))
				}
			}
			want = appendBytes(want, 3, delta)
		}
		in := appendBytes(nil, 1, a.gen.Intent.GetEvent())
		want = appendBytes(want, 4, signatures(in, 2, a.gen.Intent.GetSignatures()))
		if !bytes.Equal(a.record, want) {
			t.Errorf("record %d:\n got %x\nwant %x", i, a.record, want)
		}
	}
}

func TestEncodeRecordRejects(t *testing.T) {
	type gen = accounts.Generation
	_, h := archiveChain(t, directory(recovery), bind, resign)
	for _, item := range h {
		g := item.gen
		g.Directory = proto.CloneOf(g.Directory)
		g.Directory.States = []*margitv1.AccountState{{}}
		g.Envelope = marshal(t, envelope(t, marshal(t, g.Directory)))
		if _, err := accounts.EncodeRecord(g); !errors.Is(err, accounts.ErrRecord) {
			t.Errorf("generation %d with states: got %v, want ErrRecord", g.Directory.GetGeneration(), err)
		}
	}
	version := func(v uint32) func(g *gen) {
		return func(g *gen) {
			g.Directory.SchemaVersion = v
			g.Envelope = marshal(t, envelope(t, marshal(t, g.Directory)))
		}
	}
	for name, tt := range map[string]struct {
		change func(g *gen)
		want   error
	}{
		"schema version 0":  {version(0), accounts.ErrSchemaVersion},
		"schema version 3":  {version(3), accounts.ErrSchemaVersion},
		"empty":             {func(g *gen) { *g = gen{} }, accounts.ErrCorrupt},
		"no directory":      {func(g *gen) { g.Directory = nil }, accounts.ErrCorrupt},
		"changed directory": {func(g *gen) { g.Directory.Generation++ }, accounts.ErrCorrupt},
		"other envelope":    {func(g *gen) { g.Envelope = h[2].gen.Envelope }, accounts.ErrCorrupt},
		"cut envelope":      {func(g *gen) { g.Envelope = g.Envelope[1:] }, accounts.ErrCorrupt},
		"no intent":         {func(g *gen) { g.Intent = nil }, accounts.ErrIntentMismatch},
		"other intent":      {func(g *gen) { g.Intent = h[2].gen.Intent }, accounts.ErrIntentMismatch},
		"garbled intent":    {func(g *gen) { g.Intent.Event = []byte{0xff} }, accounts.ErrIntentMismatch},
		"unknown field":     {func(g *gen) { g.Intent.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
	} {
		g := h[1].gen
		g.Directory, g.Intent = proto.CloneOf(g.Directory), proto.CloneOf(g.Intent)
		tt.change(&g)
		if _, err := accounts.EncodeRecord(g); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

func TestNewReplayRejects(t *testing.T) {
	v, h := archiveChain(t, directory(recovery), bind, resign)
	st := h[0]
	withPin := func(gen uint64) accounts.Config {
		c := st.c
		c.StartGeneration = gen
		return c
	}
	otherEpoch := st.c
	otherEpoch.Epoch = id(90)

	// A snapshot of a later generation is signed and valid, but nothing proves
	// the generations before it.
	later := marshal(t, &margitv1.AccountArchiveRecord{
		SchemaVersion: accounts.RecordSchemaVersion, Snapshot: h[2].gen.Envelope, Intent: marshal(t, h[2].gen.Intent),
	})
	otherIntent := marshal(t, &margitv1.AccountArchiveRecord{
		SchemaVersion: accounts.RecordSchemaVersion, Snapshot: st.gen.Envelope, Intent: marshal(t, h[1].gen.Intent),
	})

	for name, tt := range map[string]struct {
		v    *signing.Verifier
		c    accounts.Config
		b    []byte
		want error
	}{
		"delta":              {v, h[1].c, h[1].record, accounts.ErrRecord},
		"later snapshot":     {v, h[2].c, later, accounts.ErrMismatch},
		"later pin":          {v, withPin(6), st.record, accounts.ErrMismatch},
		"earlier pin":        {v, withPin(4), st.record, accounts.ErrMismatch},
		"other epoch":        {v, otherEpoch, st.record, accounts.ErrMismatch},
		"no pin":             {v, accounts.Config{}, st.record, accounts.ErrConfig},
		"signer not trusted": {signing.NewVerifier(fake.New(now), nil, nil), st.c, st.record, signing.ErrSignature},
		"other intent":       {v, st.c, otherIntent, accounts.ErrIntentMismatch},
	} {
		if _, err := accounts.NewReplay(t.Context(), tt.v, tt.c, tt.b); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}

func TestReplayNextRejects(t *testing.T) {
	type (
		rec   = margitv1.AccountArchiveRecord
		delta = margitv1.AccountArchiveDelta
		event = margitv1.SignedAuditEvent
	)
	v, h := archiveChain(t, directory(recovery), bind, setClients)
	r, err := accounts.NewReplay(t.Context(), v, h[0].c, h[0].record)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(name string, c accounts.Config, b []byte, want error) {
		t.Helper()
		if err := r.Next(t.Context(), c, b); !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", name, err, want)
		}
	}

	// edit returns the record of the bind with one change.
	edit := func(change func(r *rec, d *delta, e *event)) []byte {
		m, d, e := &rec{}, &delta{}, proto.CloneOf(h[1].gen.Intent)
		if err := proto.Unmarshal(h[1].record, m); err != nil {
			t.Fatal(err)
		}
		if err := proto.Unmarshal(m.GetDelta(), d); err != nil {
			t.Fatal(err)
		}
		change(m, d, e)
		m.Delta, m.Intent = marshal(t, d), marshal(t, e)
		return marshal(t, m)
	}
	for name, tt := range map[string]struct {
		change func(r *rec, d *delta, e *event)
		want   error
	}{
		"schema version 0":        {func(r *rec, _ *delta, _ *event) { r.SchemaVersion = 0 }, accounts.ErrRecord},
		"schema version 2":        {func(r *rec, _ *delta, _ *event) { r.SchemaVersion = 2 }, accounts.ErrRecord},
		"unknown field":           {func(r *rec, _ *delta, _ *event) { r.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
		"unknown field in delta":  {func(_ *rec, d *delta, _ *event) { d.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
		"unknown field in header": {func(_ *rec, d *delta, _ *event) { d.GetHeader().ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
		"unknown field in intent": {func(_ *rec, _ *delta, e *event) { e.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrRecord},
		"snapshot and delta":      {func(r *rec, _ *delta, _ *event) { r.Snapshot = h[1].gen.Envelope }, accounts.ErrRecord},
		"no snapshot, no delta":   {func(_ *rec, d *delta, _ *event) { proto.Reset(d) }, accounts.ErrRecord},
		"no header":               {func(_ *rec, d *delta, _ *event) { d.Header = nil }, accounts.ErrRecord},
		"bindings in the header":  {func(_ *rec, d *delta, _ *event) { d.Header.Bindings = h[1].gen.Directory.GetBindings() }, accounts.ErrRecord},
		"oversized delta":         {func(_ *rec, d *delta, _ *event) { d.Inserted.Subject = strings.Repeat("a", 32<<10) }, accounts.ErrRecord},
		"oversized intent":        {func(_ *rec, _ *delta, e *event) { e.Event = make([]byte, 64<<10) }, accounts.ErrRecord},
		"no inserted binding":     {func(_ *rec, d *delta, _ *event) { d.Inserted = nil }, accounts.ErrRecord},
		"other account":           {func(_ *rec, d *delta, _ *event) { d.Inserted.AccountId = id(13) }, accounts.ErrRecord},
		"signatures swapped": {func(_ *rec, d *delta, _ *event) {
			d.Signatures[0], d.Signatures[1] = d.GetSignatures()[1], d.GetSignatures()[0]
		}, accounts.ErrRecord},
		"no digest":       {func(_ *rec, d *delta, _ *event) { d.Sha384 = nil }, accounts.ErrRecord},
		"other digest":    {func(_ *rec, d *delta, _ *event) { d.Sha384[0] ^= 1 }, accounts.ErrRecord},
		"previous digest": {func(_ *rec, d *delta, _ *event) { d.Header.PreviousSha384[0] ^= 1 }, accounts.ErrSuccessor},
		"forged directory, matching digest": {func(_ *rec, d *delta, _ *event) {
			n := proto.CloneOf(h[1].gen.Directory)
			for _, b := range n.GetBindings() {
				if b.GetEventId() == n.GetEventId() {
					b.AccountId = id(13)
				}
			}
			d.Inserted.AccountId = id(13)
			sum := sha512.Sum384(marshal(t, &margitv1.SignedAccountDirectory{Directory: marshal(t, n), Signatures: d.GetSignatures()}))
			d.Sha384 = sum[:]
		}, signing.ErrSignature},
		"states in the header, matching digest": {func(_ *rec, d *delta, _ *event) {
			n := withStates(h[1].gen.Directory, state(10, true, 0, 30))
			d.Header.States = n.GetStates()
			sum := sha512.Sum384(marshal(t, &margitv1.SignedAccountDirectory{Directory: marshal(t, n), Signatures: d.GetSignatures()}))
			d.Sha384 = sum[:]
		}, accounts.ErrRecord},
		"changed state": {func(_ *rec, d *delta, _ *event) {
			d.Changed = state(10, true, 0, 30)
			d.Changed.EventId = d.GetHeader().GetEventId()
		}, accounts.ErrRecord},
		"suspension": {func(_ *rec, d *delta, _ *event) {
			d.Header.Mutation = suspend
			d.Changed = state(10, true, 0, 30)
			d.Changed.EventId = d.GetHeader().GetEventId()
		}, accounts.ErrRecord},
		"no intent": {func(_ *rec, _ *delta, e *event) { proto.Reset(e) }, signing.ErrSignature},
		"tampered intent": {func(_ *rec, _ *delta, e *event) {
			e.Event[len(e.GetEvent())-1] ^= 1
		}, signing.ErrSignature},
		"other intent": {func(_ *rec, _ *delta, e *event) {
			proto.Reset(e)
			proto.Merge(e, h[2].gen.Intent)
		}, accounts.ErrIntentMismatch},
	} {
		reject(name, h[1].c, edit(tt.change), tt.want)
	}
	reject("empty", h[1].c, nil, accounts.ErrRecord)
	reject("not protobuf", h[1].c, []byte{0xff}, accounts.ErrRecord)
	reject("repeated field", h[1].c, append([]byte{0x08, 0x01}, h[1].record...), accounts.ErrRecord)
	reject("over MaxRecordSize", h[1].c, make([]byte, accounts.MaxRecordSize+1), accounts.ErrRecord)
	reject("snapshot again", h[0].c, h[0].record, accounts.ErrRecord)
	reject("skipped generation", h[2].c, h[2].record, accounts.ErrSuccessor)
	reject("clients of another generation", h[2].c, h[1].record, accounts.ErrMismatch)
	movedPin := h[1].c
	movedPin.StartGeneration--
	reject("moved pin", movedPin, h[1].record, accounts.ErrSuccessor)

	// A rejected record leaves the replay where it was.
	checkGeneration(t, r.Generation(), h[0].gen)
	if err := r.Next(t.Context(), h[1].c, h[1].record); err != nil {
		t.Fatal(err)
	}
	reject("record repeated", h[1].c, h[1].record, accounts.ErrSuccessor)
	reject("client change with the old clients", h[1].c, h[2].record, accounts.ErrMismatch)
	if err := r.Next(t.Context(), h[2].c, h[2].record); err != nil {
		t.Fatal(err)
	}
	checkGeneration(t, r.Generation(), h[2].gen)
}

// A full directory with the largest configuration still fits a record.
func TestReplayFullDirectory(t *testing.T) {
	d := directory(recovery)
	d.Bindings = fullBindings(t)
	d.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-8)
	client := strings.Repeat("c", accounts.MaxClientIDSize-1)
	d.Clients = &margitv1.AccountClients{Browser: client + "1", Cli: client + "2", Forge: client + "3"}
	v, h := archiveChain(t, d, resign)
	if n := len(h[1].record); n > 32<<10 {
		t.Errorf("delta record takes %d bytes", n)
	}
	r, err := accounts.NewReplay(t.Context(), v, h[0].c, h[0].record)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Next(t.Context(), h[1].c, h[1].record); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(r.Generation().Envelope, h[1].gen.Envelope) {
		t.Error("other envelope")
	}
}

// acceptAll lets the fuzzer reach the code behind the signature checks.
type acceptAll struct{}

func (acceptAll) VerifyTrusted(context.Context, []byte, []*margitv1.Signature) error { return nil }

func (acceptAll) Verify(context.Context, string, []byte, []*margitv1.Signature) error { return nil }

// Whatever record replays has one encoding.
func FuzzReplay(f *testing.F) {
	_, h := archiveChain(f, directory(recovery), bind)
	for _, a := range h {
		f.Add(a.record)
	}
	f.Add([]byte{0x08, 0x01, 0x12, 0x00, 0x1a, 0x00, 0x22, 0x00})
	check := func(t *testing.T, r *accounts.Replay, b []byte) {
		t.Helper()
		again, err := accounts.EncodeRecord(r.Generation())
		if err != nil {
			t.Fatalf("replayed a generation with no record: %v", err)
		}
		if !bytes.Equal(again, b) {
			t.Fatal("replayed a record with another encoding")
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, err := accounts.NewReplay(t.Context(), acceptAll{}, h[0].c, b); err == nil {
			check(t, r, b)
		}
		r, err := accounts.NewReplay(t.Context(), acceptAll{}, h[0].c, h[0].record)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Next(t.Context(), h[1].c, b); err == nil {
			check(t, r, b)
		}
	})
}
