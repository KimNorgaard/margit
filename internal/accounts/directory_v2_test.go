package accounts_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// directoryV2 returns a valid version 2 directory that m produced, with a state
// record for each of its bindings except one that m added. A suspend or
// reactivate changed account 10.
func directoryV2(m margitv1.AccountMutation) *margitv1.AccountDirectory {
	d := directory(m)
	d.SchemaVersion = accounts.SchemaVersion2
	if m != initialize {
		d.States = []*margitv1.AccountState{state(10, true, 0, 50), state(11, false, 100, 51)}
	}
	if m == bind {
		d.States = d.GetStates()[:1]
	}
	if m == suspend || m == reactivate {
		d.States[0] = state(10, m == suspend, 100, 4)
	}
	return d
}

// directoriesV2 returns directoryV2(m) with each number of state records that
// keeps it valid.
func directoriesV2(m margitv1.AccountMutation) []*margitv1.AccountDirectory {
	all := directoryV2(m)
	out := make([]*margitv1.AccountDirectory, 0, len(all.GetStates())+1)
	if m != suspend && m != reactivate {
		out = append(out, withStates(all))
	}
	for n := range all.GetStates() {
		out = append(out, withStates(all, all.GetStates()[:n+1]...))
	}
	return out
}

// withStates returns a copy of d that holds exactly states.
func withStates(d *margitv1.AccountDirectory, states ...*margitv1.AccountState) *margitv1.AccountDirectory {
	d = proto.CloneOf(d)
	d.States = states
	return d
}

func stateField(raw []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, 14, protowire.BytesType), raw)
}

func TestRoundTripV2(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, m := range mutationsV2 {
		for _, d := range directoriesV2(m) {
			n := len(d.GetStates())
			b, err := accounts.EncodeV2(signingtest.Signer(), config(d), d)
			if err != nil {
				t.Fatalf("%s, %d states: Encode: %v", m, n, err)
			}
			got, err := accounts.DecodeV2(t.Context(), v, config(d), b)
			if err != nil {
				t.Fatalf("%s, %d states: Decode: %v", m, n, err)
			}
			if !proto.Equal(got, d) {
				t.Errorf("%s, %d states: got %v, want %v", m, n, got, d)
			}

			// The signed bytes must stay the same in every release.
			se := &margitv1.SignedAccountDirectory{}
			if err := proto.Unmarshal(b, se); err != nil {
				t.Fatal(err)
			}
			if want := canonical(d); !bytes.Equal(se.GetDirectory(), want) {
				t.Errorf("%s, %d states:\n got %x\nwant %x", m, n, se.GetDirectory(), want)
			}
		}
	}
}

func TestRejectsDirectoryV2(t *testing.T) {
	type (
		dir    = margitv1.AccountDirectory
		states = []*margitv1.AccountState
	)
	for name, tt := range map[string]struct {
		mutation margitv1.AccountMutation
		change   func(d *dir)
		want     error
	}{
		"schema version 0":     {resign, func(d *dir) { d.SchemaVersion = 0 }, accounts.ErrSchemaVersion},
		"schema version 1":     {resign, func(d *dir) { d.SchemaVersion = 1; d.States = nil }, accounts.ErrSchemaVersion},
		"version 1 and states": {resign, func(d *dir) { d.SchemaVersion = 1 }, accounts.ErrSchemaVersion},
		"schema version 3":     {resign, func(d *dir) { d.SchemaVersion = 3 }, accounts.ErrSchemaVersion},

		"unknown field":            {resign, func(d *dir) { d.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"unknown field in binding": {resign, func(d *dir) { d.GetBindings()[1].ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"unknown field in state":   {resign, func(d *dir) { d.GetStates()[1].ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"header":                   {resign, func(d *dir) { d.WriterToken = nil }, accounts.ErrCorrupt},
		"later mutation":           {resign, func(d *dir) { d.Mutation = 8 }, accounts.ErrCorrupt},
		"duplicate subject":        {resign, func(d *dir) { d.Bindings[1].Subject = "alice" }, accounts.ErrCorrupt},

		"empty state":             {resign, func(d *dir) { d.States = states{{}} }, accounts.ErrCorrupt},
		"state without a binding": {resign, func(d *dir) { d.States[1] = state(12, true, 0, 32) }, accounts.ErrCorrupt},
		"unsorted states":         {resign, func(d *dir) { slices.Reverse(d.GetStates()) }, accounts.ErrCorrupt},
		"duplicate state":         {resign, func(d *dir) { d.States[1] = state(10, true, 0, 32) }, accounts.ErrCorrupt},
		"active without cutoff":   {resign, func(d *dir) { d.States = states{state(10, false, 0, 30)} }, accounts.ErrCorrupt},
		"state by init event":     {resign, func(d *dir) { d.States = states{state(10, true, 0, 3)} }, accounts.ErrCorrupt},
		"state by latest event":   {resign, func(d *dir) { d.States = states{state(10, true, 0, 4)} }, accounts.ErrCorrupt},
		"state by binding event":  {bind, func(d *dir) { d.States = states{state(10, true, 0, 21)} }, accounts.ErrCorrupt},
		"state of a new account":  {bind, func(d *dir) { d.States = states{state(11, true, 0, 31)} }, accounts.ErrCorrupt},
		"initialize with a state": {initialize, func(d *dir) { d.States = states{state(10, true, 0, 30)} }, accounts.ErrCorrupt},

		"suspend generation 1":         {suspend, func(d *dir) { d.Generation = 1 }, accounts.ErrCorrupt},
		"suspend without previous":     {suspend, func(d *dir) { d.PreviousSha384 = nil }, accounts.ErrCorrupt},
		"reactivate with parent":       {reactivate, func(d *dir) { d.Parent = directory(recovery).GetParent() }, accounts.ErrCorrupt},
		"suspend by init event":        {suspend, func(d *dir) { d.EventId = d.GetInitEventId(); d.States[0].EventId = d.GetInitEventId() }, accounts.ErrCorrupt},
		"suspend by a binding event":   {suspend, func(d *dir) { d.EventId = id(21); d.States[0].EventId = id(21) }, accounts.ErrCorrupt},
		"suspend without states":       {suspend, func(d *dir) { d.States = nil }, accounts.ErrCorrupt},
		"suspend without its state":    {suspend, func(d *dir) { d.States = d.GetStates()[1:] }, accounts.ErrCorrupt},
		"reactivate without its state": {reactivate, func(d *dir) { d.States = d.GetStates()[1:] }, accounts.ErrCorrupt},
		"suspend changes two states":   {suspend, func(d *dir) { d.States[1] = state(11, true, 0, 4) }, accounts.ErrCorrupt},
		"suspend of no binding":        {suspend, func(d *dir) { d.States = states{state(12, true, 0, 4)} }, accounts.ErrCorrupt},
		"suspend leaves active":        {suspend, func(d *dir) { d.States[0] = state(10, false, 100, 4) }, accounts.ErrCorrupt},
		"reactivate leaves suspended":  {reactivate, func(d *dir) { d.States[0] = state(10, true, 100, 4) }, accounts.ErrCorrupt},
		"reactivate without cutoff":    {reactivate, func(d *dir) { d.States[0] = state(10, false, 0, 4) }, accounts.ErrCorrupt},
	} {
		d := directoryV2(tt.mutation)
		c := config(d)
		tt.change(d)
		if _, err := accounts.EncodeV2(signingtest.Signer(), c, d); !errors.Is(err, tt.want) {
			t.Errorf("%s: Encode: got %v, want %v", name, err, tt.want)
		}
		b := marshal(t, envelope(t, marshal(t, d)))
		if _, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), c, b); !errors.Is(err, tt.want) {
			t.Errorf("%s: Decode: got %v, want %v", name, err, tt.want)
		}
	}
}

func TestDecodeNoncanonicalV2(t *testing.T) {
	d := directoryV2(resign)
	head, good := marshal(t, withStates(d)), marshal(t, d)
	records := good[len(head):]

	oneBinding := withStates(d, d.GetStates()[0])
	oneBinding.Bindings = oneBinding.GetBindings()[:1]

	first, s := marshal(t, d.GetStates()[0]), d.GetStates()[1]
	account := appendBytes(nil, 1, []byte(s.GetAccountId()))
	cutoff := appendBytes(nil, 3, marshal(t, s.GetNotBefore()))
	event := appendBytes(nil, 4, []byte(s.GetEventId()))

	for name, payload := range map[string][]byte{
		"truncated":               good[:len(good)-1],
		"states first":            slices.Concat(records, head),
		"binding after a state":   slices.Concat(marshal(t, oneBinding), appendBytes(nil, 13, marshal(t, d.GetBindings()[1]))),
		"field after the states":  slices.Concat(good, unknown()),
		"field before the states": slices.Concat(head, unknown(), records),
		"states as a varint":      appendUint(bytes.Clone(head), 14, 1),
		// Field 14 has the one-byte tag 0x72.
		"long tag":               slices.Concat(head, []byte{0xf2, 0x00}, records[1:]),
		"long length":            slices.Concat(head, []byte{0x72}, longLength(len(first)), first),
		"explicit default":       slices.Concat(head, stateField(slices.Concat(account, []byte{0x10, 0x00}, cutoff, event))),
		"state fields reordered": slices.Concat(head, stateField(slices.Concat(account, event, cutoff))),
	} {
		b := marshal(t, envelope(t, payload))
		if _, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), config(d), b); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
	if _, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), config(d), nil); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("no envelope: got %v, want ErrCorrupt", err)
	}
}

func TestConfigV2(t *testing.T) {
	d := directoryV2(resign)
	invalid, other := config(d), config(d)
	invalid.Epoch = ""
	other.Epoch = id(90)
	b := marshal(t, envelope(t, marshal(t, d)))
	for want, c := range map[error]accounts.Config{accounts.ErrConfig: invalid, accounts.ErrMismatch: other} {
		if _, err := accounts.EncodeV2(signingtest.Signer(), c, d); !errors.Is(err, want) {
			t.Errorf("Encode: got %v, want %v", err, want)
		}
		if _, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), c, b); !errors.Is(err, want) {
			t.Errorf("Decode: got %v, want %v", err, want)
		}
	}
}

// The signatures cover the state records too.
func TestSignaturesV2(t *testing.T) {
	d := directoryV2(resign)
	b, err := accounts.EncodeV2(signingtest.Signer(), config(d), d)
	if err != nil {
		t.Fatal(err)
	}
	se := &margitv1.SignedAccountDirectory{}
	if err := proto.Unmarshal(b, se); err != nil {
		t.Fatal(err)
	}
	v := signingtest.Verifier(t, fake.New(now))
	for name, payload := range map[string][]byte{
		"states removed":    marshal(t, withStates(d)),
		"last removed":      marshal(t, withStates(d, d.GetStates()[0])),
		"suspension lifted": marshal(t, withStates(d, state(10, false, 100, 30), d.GetStates()[1])),
		"not a directory":   {0xff},
	} {
		forged := marshal(t, &margitv1.SignedAccountDirectory{Directory: payload, Signatures: se.GetSignatures()})
		if _, err := accounts.DecodeV2(t.Context(), v, config(d), forged); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}

	if _, err := accounts.EncodeV2(failingSigner{}, config(d), d); !errors.Is(err, errSign) {
		t.Errorf("got %v, want the signer's error", err)
	}
	one := failingSigner{sigs: []*margitv1.Signature{{Algorithm: signing.MLDSA87}}}
	if _, err := accounts.EncodeV2(one, config(d), d); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("one signature: got %v, want ErrCorrupt", err)
	}
}

// fullV2 returns the largest state record of every account that fits in version
// 2, and bindings for those accounts and at least one more.
func fullV2(t *testing.T) ([]*margitv1.AccountBinding, []*margitv1.AccountState) {
	t.Helper()
	full := fullBindings(t)
	each := proto.Size(&margitv1.AccountDirectory{Bindings: full[:1]}) + accounts.MaxStateSize
	n := accounts.MaxBindingsSize / each
	states := make([]*margitv1.AccountState, 0, n)
	for i := range n {
		states = append(states, state(1_000_000+i, true, lastNotBefore, 3_000_000+i))
	}
	return full, states
}

// A directory at the binding limit has room for the largest record of every
// account that can have one, next to the largest configuration.
func TestFullDirectoryV2(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	full, states := fullV2(t)
	n := len(states)

	for _, m := range []margitv1.AccountMutation{bind, setClients, resign, recovery, suspend} {
		d := directoryV2(m)
		d.Generation = math.MaxUint64
		d.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-8)
		client := strings.Repeat("c", accounts.MaxClientIDSize-1)
		d.Clients = &margitv1.AccountClients{Browser: client + "1", Cli: client + "2", Forge: client + "3"}
		d.Bindings, d.States = full[:n], states
		if m == bind {
			d.EventId, d.States = full[0].GetEventId(), states[1:]
		}
		if m == suspend {
			d.EventId = states[0].GetEventId()
		}
		if m == recovery {
			d.Parent.Generation = math.MaxUint64 - 1
		}
		b, err := accounts.EncodeV2(signingtest.Signer(), config(d), d)
		if err != nil {
			t.Fatalf("%s: Encode: %v", m, err)
		}
		if got, err := accounts.DecodeV2(t.Context(), v, config(d), b); err != nil || len(got.GetStates()) != len(d.GetStates()) {
			t.Fatalf("%s: Decode: %d states, %v", m, len(got.GetStates()), err)
		}
	}

	// The reservation holds for accounts without a record too, so version 1
	// takes this directory and version 2 doesn't.
	d := withStates(directoryV2(resign))
	d.Bindings = full[:n+1]
	if _, err := accounts.EncodeV2(signingtest.Signer(), config(d), d); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("one binding over: Encode: got %v, want ErrFull", err)
	}
	b := marshal(t, envelope(t, marshal(t, d)))
	if _, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), config(d), b); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("one binding over: Decode: got %v, want ErrFull", err)
	}
	d.SchemaVersion = accounts.SchemaVersion
	if _, err := accounts.Encode(signingtest.Signer(), config(d), d); err != nil {
		t.Errorf("version 1: %v", err)
	}
}

// A Repository from New never reads, replaces or writes a version 2 directory,
// even one that is valid and signed by a trusted key.
func TestLiveRefusesVersion2(t *testing.T) {
	all := directoryV2(resign)
	for name, d := range map[string]*margitv1.AccountDirectory{
		"with states": all, "without states": withStates(all),
		"suspend": directoryV2(suspend), "reactivate": directoryV2(reactivate),
	} {
		b := newBucket(t)
		warm, v1 := b.initialized(t)
		if got := v1.Directory().GetSchemaVersion(); got != 1 {
			t.Errorf("%s: Initialize wrote version %d", name, got)
		}
		env, err := accounts.EncodeV2(b.opts.Signer, b.opts.Config, d)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := accounts.Decode(t.Context(), b.opts.Verifier, b.opts.Config, env); !errors.Is(err, accounts.ErrSchemaVersion) {
			t.Errorf("%s: Decode: got %v, want ErrSchemaVersion", name, err)
		}
		if _, err := accounts.Encode(b.opts.Signer, b.opts.Config, d); !errors.Is(err, accounts.ErrSchemaVersion) {
			t.Errorf("%s: Encode: got %v, want ErrSchemaVersion", name, err)
		}

		overwrite(t, b.st, accounts.Key, env)
		for pod, r := range map[string]*accounts.Repository{"warm": warm, "cold": b.pod(t)} {
			if _, err := r.Load(t.Context()); !errors.Is(err, accounts.ErrSchemaVersion) {
				t.Errorf("%s, %s: Load: got %v, want ErrSchemaVersion", name, pod, err)
			}
			if got, err := r.Lookup(t.Context(), d.GetIssuer(), "alice"); got != "" || !errors.Is(err, accounts.ErrSchemaVersion) {
				t.Errorf("%s, %s: Lookup: got %q, %v, want ErrSchemaVersion", name, pod, got, err)
			}
			if got, err := r.GetOrBind(t.Context(), operator, d.GetIssuer(), "carol"); got != "" || !errors.Is(err, accounts.ErrSchemaVersion) {
				t.Errorf("%s, %s: GetOrBind: got %q, %v, want ErrSchemaVersion", name, pod, got, err)
			}
		}
		if _, err := warm.Replace(t.Context(), operator, v1, bindTo("carol")); !errors.Is(err, accounts.ErrSchemaVersion) {
			t.Errorf("%s: Replace: got %v, want ErrSchemaVersion", name, err)
		}
		if !bytes.Equal(read(t, b.st, accounts.Key), env) {
			t.Errorf("%s: the live directory changed", name)
		}
		if read(t, b.arch.st, archiveKey(d.GetGeneration())) != nil {
			t.Errorf("%s: exported a version 2 generation", name)
		}
	}
}

// A version 1 archive takes no version 2 generation, because it replays only
// version 1 and never rewrites a record.
func TestArchiveRefusesVersion2(t *testing.T) {
	s, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(now))
	for _, m := range mutationsV2 {
		for _, d := range directoriesV2(m) {
			name := fmt.Sprintf("%s, %d states", m, len(d.GetStates()))
			g := archiveGeneration(t, s, d)
			_, err := accounts.EncodeRecord(g)
			wantRefused(t, name+": EncodeRecord", err, accounts.ErrSchemaVersion)

			st, gen := fake.New(now), d.GetGeneration()
			a := newArchive(t, accounts.ArchiveOptions{Store: st, Verifier: v, Config: config(d)})
			wantRefused(t, name+": Export", a.Export(t.Context(), g), accounts.ErrSchemaVersion)
			if _, err := st.Get(t.Context(), archiveKey(gen), ""); !errors.Is(err, objectstore.ErrNotFound) {
				t.Errorf("%s: after Export: got %v, want no record", name, err)
			}

			// Confirm must refuse even a snapshot record that holds exactly g.
			b := marshal(t, &margitv1.AccountArchiveRecord{
				SchemaVersion: accounts.RecordSchemaVersion, Snapshot: g.Envelope, Intent: marshal(t, g.Intent),
			})
			setRecord(t, st, gen, b)
			wantRefused(t, name+": Confirm", a.Confirm(t.Context(), g), accounts.ErrSchemaVersion)
			_, err = accounts.NewReplay(t.Context(), v, config(d), b)
			wantRefused(t, name+": NewReplay", err, accounts.ErrSchemaVersion)
		}
	}
}

// Whatever version 2 directory decodes has one encoding.
func FuzzDecodeDirectoryV2(f *testing.F) {
	d := directoryV2(resign)
	c := config(d)
	sigs := []*margitv1.Signature{{Algorithm: signing.MLDSA87}, {Algorithm: signing.ECDSAP384}}
	for n := range len(d.GetStates()) + 1 {
		f.Add(marshal(f, withStates(d, d.GetStates()[:n]...)))
	}
	f.Add(marshal(f, directoryV2(suspend)))
	f.Add(marshal(f, directoryV2(reactivate)))
	f.Add(append(marshal(f, d), unknown()...))
	f.Add(append(marshal(f, withStates(d)), 0x72, 0x00))
	f.Add(marshal(f, directory(resign)))
	f.Fuzz(func(t *testing.T, payload []byte) {
		b := marshal(t, &margitv1.SignedAccountDirectory{Directory: payload, Signatures: sigs})
		got, err := accounts.DecodeV2(t.Context(), verifierFunc(accept), c, b)
		if err != nil {
			return
		}
		if !bytes.Equal(canonical(got), payload) {
			t.Fatal("decoded a directory with another encoding")
		}
	})
}
