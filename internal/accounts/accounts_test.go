package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	prefix = "margit.v1.AccountDirectory\x00"

	initialize = margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE
	bind       = margitv1.AccountMutation_ACCOUNT_MUTATION_BIND
	setClients = margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS
	resign     = margitv1.AccountMutation_ACCOUNT_MUTATION_RESIGN
	recovery   = margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER
	suspend    = margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND
	reactivate = margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE
)

// mutations are those of version 1. Version 2 also has suspend and reactivate.
var (
	mutations   = []margitv1.AccountMutation{initialize, bind, setClients, resign, recovery}
	mutationsV2 = []margitv1.AccountMutation{initialize, bind, setClients, resign, recovery, suspend, reactivate}
)

func now() time.Time { return time.Unix(1_800_000_000, 0) }

// id returns a fixed ULID.
func id(n int) string { return fmt.Sprintf("%026d", n) }

// directory returns a valid directory that m produced. A suspend or reactivate
// is valid only with the version and the states that directoryV2 adds.
func directory(m margitv1.AccountMutation) *margitv1.AccountDirectory {
	d := &margitv1.AccountDirectory{
		SchemaVersion: accounts.SchemaVersion,
		WriterToken:   bytes.Repeat([]byte{7}, 16),
		DirectoryId:   id(1),
		Epoch:         id(2),
		Generation:    5,
		InitEventId:   id(3),
		EventId:       id(4),
		Issuer:        "https://idp.example",
		Clients:       &margitv1.AccountClients{Browser: "web", Cli: "cli", Forge: "forge"},
		Mutation:      m,
		Bindings: []*margitv1.AccountBinding{
			{Subject: "alice", AccountId: id(10), EventId: id(20)},
			{Subject: "bob", AccountId: id(11), EventId: id(21)},
		},
	}
	switch m {
	case initialize:
		d.Generation, d.EventId, d.Bindings = 1, d.GetInitEventId(), nil
	case recovery:
		d.Parent = &margitv1.AccountEpochParent{Epoch: id(5), Generation: 4, Sha384: make([]byte, 48)}
	case margitv1.AccountMutation_ACCOUNT_MUTATION_UNSPECIFIED:
		panic("fixture needs a mutation")
	case bind, setClients, resign, suspend, reactivate:
		d.PreviousSha384 = make([]byte, 48)
	}
	if m == bind {
		d.EventId = id(21)
	}
	return d
}

// config returns the configuration that names d.
func config(d *margitv1.AccountDirectory) accounts.Config {
	c := accounts.Config{
		DirectoryID:     d.GetDirectoryId(),
		Epoch:           d.GetEpoch(),
		StartGeneration: 1,
		Issuer:          d.GetIssuer(),
		BrowserClientID: d.GetClients().GetBrowser(),
		CLIClientID:     d.GetClients().GetCli(),
		ForgeClientID:   d.GetClients().GetForge(),
	}
	if d.GetMutation() == recovery {
		c.StartGeneration = d.GetGeneration()
	}
	return c
}

type verifierFunc func(msg []byte, sigs []*margitv1.Signature) error

func (f verifierFunc) VerifyTrusted(_ context.Context, msg []byte, sigs []*margitv1.Signature) error {
	return f(msg, sigs)
}

func accept([]byte, []*margitv1.Signature) error { return nil }

func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// envelope signs payload as it is, so a test can store what Encode refuses.
func envelope(tb testing.TB, payload []byte) *margitv1.SignedAccountDirectory {
	tb.Helper()
	sigs, err := signingtest.Signer().Sign(append([]byte(prefix), payload...))
	if err != nil {
		tb.Fatal(err)
	}
	return &margitv1.SignedAccountDirectory{Directory: payload, Signatures: sigs}
}

func unknown() []byte {
	return protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), "future")
}

func TestRoundTrip(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, m := range mutations {
		d := directory(m)
		b, err := accounts.Encode(signingtest.Signer(), config(d), d)
		if err != nil {
			t.Fatalf("%s: Encode: %v", m, err)
		}
		got, err := accounts.Decode(t.Context(), v, config(d), b)
		if err != nil {
			t.Fatalf("%s: Decode: %v", m, err)
		}
		if !proto.Equal(got, d) {
			t.Errorf("%s: got %v, want %v", m, got, d)
		}
	}
}

func TestNoForgeClient(t *testing.T) {
	d := directory(initialize)
	d.Clients.Forge = ""
	if _, err := accounts.Encode(signingtest.Signer(), config(d), d); err != nil {
		t.Error(err)
	}
}

func appendBytes(b []byte, n protowire.Number, v []byte) []byte {
	if len(v) == 0 {
		return b
	}
	return protowire.AppendBytes(protowire.AppendTag(b, n, protowire.BytesType), v)
}

func appendUint(b []byte, n protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
}

// canonical encodes d by the rules of the format, without the protobuf module.
func canonical(d *margitv1.AccountDirectory) []byte {
	b := appendUint(nil, 1, uint64(d.GetSchemaVersion()))
	b = appendBytes(b, 2, d.GetWriterToken())
	b = appendBytes(b, 3, []byte(d.GetDirectoryId()))
	b = appendBytes(b, 4, []byte(d.GetEpoch()))
	b = appendUint(b, 5, d.GetGeneration())
	b = appendBytes(b, 6, []byte(d.GetInitEventId()))
	b = appendBytes(b, 7, []byte(d.GetEventId()))
	b = appendBytes(b, 8, []byte(d.GetIssuer()))
	c := appendBytes(nil, 1, []byte(d.GetClients().GetBrowser()))
	c = appendBytes(c, 2, []byte(d.GetClients().GetCli()))
	b = appendBytes(b, 9, appendBytes(c, 3, []byte(d.GetClients().GetForge())))
	b = appendUint(b, 10, uint64(d.GetMutation()))
	b = appendBytes(b, 11, d.GetPreviousSha384())
	p := appendBytes(nil, 1, []byte(d.GetParent().GetEpoch()))
	p = appendUint(p, 2, d.GetParent().GetGeneration())
	b = appendBytes(b, 12, appendBytes(p, 3, d.GetParent().GetSha384()))
	for _, e := range d.GetBindings() {
		eb := appendBytes(nil, 1, []byte(e.GetSubject()))
		eb = appendBytes(eb, 2, []byte(e.GetAccountId()))
		b = appendBytes(b, 13, appendBytes(eb, 3, []byte(e.GetEventId())))
	}
	for _, s := range d.GetStates() {
		b = appendBytes(b, 14, canonicalState(s))
	}
	return b
}

func canonicalState(s *margitv1.AccountState) []byte {
	b := appendBytes(nil, 1, []byte(s.GetAccountId()))
	if s.GetSuspended() {
		b = appendUint(b, 2, 1)
	}
	b = appendBytes(b, 3, appendUint(nil, 1, uint64(s.GetNotBefore().GetSeconds())))
	return appendBytes(b, 4, []byte(s.GetEventId()))
}

// Archive replay must reproduce these bytes in every release, so an upgrade of
// the protobuf module that changes them has to fail here.
func TestEncodeCanonical(t *testing.T) {
	for _, m := range mutations {
		d := directory(m)
		b, err := accounts.Encode(signingtest.Signer(), config(d), d)
		if err != nil {
			t.Fatal(err)
		}
		se := &margitv1.SignedAccountDirectory{}
		if err := proto.Unmarshal(b, se); err != nil {
			t.Fatal(err)
		}
		if want := canonical(d); !bytes.Equal(se.GetDirectory(), want) {
			t.Errorf("%s:\n got %x\nwant %x", m, se.GetDirectory(), want)
		}
	}
}

func TestRejectsDirectory(t *testing.T) {
	type dir = margitv1.AccountDirectory
	tests := map[string]struct {
		mutation margitv1.AccountMutation
		change   func(d *dir)
		want     error
	}{
		"schema version 0":          {resign, func(d *dir) { d.SchemaVersion = 0 }, accounts.ErrSchemaVersion},
		"schema version 2":          {resign, func(d *dir) { d.SchemaVersion = 2 }, accounts.ErrSchemaVersion},
		"later version, new field":  {resign, func(d *dir) { d.SchemaVersion = 2; d.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrSchemaVersion},
		"unknown field":             {resign, func(d *dir) { d.ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"unknown field in clients":  {resign, func(d *dir) { d.GetClients().ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"unknown field in parent":   {recovery, func(d *dir) { d.GetParent().ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"unknown field in binding":  {resign, func(d *dir) { d.GetBindings()[1].ProtoReflect().SetUnknown(unknown()) }, accounts.ErrCorrupt},
		"short writer token":        {resign, func(d *dir) { d.WriterToken = d.GetWriterToken()[1:] }, accounts.ErrCorrupt},
		"init event":                {resign, func(d *dir) { d.InitEventId = "x" }, accounts.ErrCorrupt},
		"event":                     {resign, func(d *dir) { d.EventId = "" }, accounts.ErrCorrupt},
		"no mutation":               {resign, func(d *dir) { d.Mutation = 0 }, accounts.ErrCorrupt},
		"unknown mutation":          {resign, func(d *dir) { d.Mutation = 99 }, accounts.ErrCorrupt},
		"suspend in version 1":      {suspend, func(*dir) {}, accounts.ErrCorrupt},
		"reactivate in version 1":   {reactivate, func(*dir) {}, accounts.ErrCorrupt},
		"initialize generation 2":   {initialize, func(d *dir) { d.Generation = 2 }, accounts.ErrCorrupt},
		"initialize with previous":  {initialize, func(d *dir) { d.PreviousSha384 = make([]byte, 48) }, accounts.ErrCorrupt},
		"initialize with parent":    {initialize, func(d *dir) { d.Parent = &margitv1.AccountEpochParent{} }, accounts.ErrCorrupt},
		"initialize, other event":   {initialize, func(d *dir) { d.EventId = id(4) }, accounts.ErrCorrupt},
		"initialize with a binding": {initialize, func(d *dir) { d.Bindings = directory(resign).GetBindings() }, accounts.ErrCorrupt},
		"resign generation 1":       {resign, func(d *dir) { d.Generation = 1 }, accounts.ErrCorrupt},
		"no previous":               {resign, func(d *dir) { d.PreviousSha384 = nil }, accounts.ErrCorrupt},
		"short previous":            {setClients, func(d *dir) { d.PreviousSha384 = make([]byte, 47) }, accounts.ErrCorrupt},
		"parent without recovery":   {bind, func(d *dir) { d.Parent = directory(recovery).GetParent() }, accounts.ErrCorrupt},
		"init event reused":         {resign, func(d *dir) { d.EventId = d.GetInitEventId() }, accounts.ErrCorrupt},
		"recovery without parent":   {recovery, func(d *dir) { d.Parent = nil }, accounts.ErrCorrupt},
		"recovery with previous":    {recovery, func(d *dir) { d.PreviousSha384 = make([]byte, 48) }, accounts.ErrCorrupt},
		"recovery, init event":      {recovery, func(d *dir) { d.EventId = d.GetInitEventId() }, accounts.ErrCorrupt},
		"parent epoch":              {recovery, func(d *dir) { d.Parent.Epoch = "x" }, accounts.ErrCorrupt},
		"parent is this epoch":      {recovery, func(d *dir) { d.Parent.Epoch = d.GetEpoch() }, accounts.ErrCorrupt},
		"parent generation gap":     {recovery, func(d *dir) { d.Parent.Generation = 3 }, accounts.ErrCorrupt},
		"parent digest":             {recovery, func(d *dir) { d.Parent.Sha384 = nil }, accounts.ErrCorrupt},
		"no subject":                {resign, func(d *dir) { d.Bindings[0].Subject = "" }, accounts.ErrCorrupt},
		"long subject":              {resign, func(d *dir) { d.Bindings[0].Subject = strings.Repeat("a", 256) }, accounts.ErrCorrupt},
		"account ID":                {resign, func(d *dir) { d.Bindings[0].AccountId = "x" }, accounts.ErrCorrupt},
		"binding event":             {resign, func(d *dir) { d.Bindings[0].EventId = "x" }, accounts.ErrCorrupt},
		"duplicate subject":         {resign, func(d *dir) { d.Bindings[1].Subject = "alice" }, accounts.ErrCorrupt},
		"unsorted subjects":         {resign, func(d *dir) { d.Bindings[1].Subject = "Bob" }, accounts.ErrCorrupt},
		"duplicate account":         {resign, func(d *dir) { d.Bindings[1].AccountId = id(10) }, accounts.ErrCorrupt},
		"duplicate binding event":   {resign, func(d *dir) { d.Bindings[1].EventId = id(20) }, accounts.ErrCorrupt},
		"binding by init event":     {resign, func(d *dir) { d.Bindings[1].EventId = d.GetInitEventId() }, accounts.ErrCorrupt},
		"bind without its binding":  {bind, func(d *dir) { d.EventId = id(4) }, accounts.ErrCorrupt},
		"resign adds a binding":     {resign, func(d *dir) { d.EventId = id(21) }, accounts.ErrCorrupt},
		"no issuer":                 {resign, func(d *dir) { d.Issuer = "" }, accounts.ErrCorrupt},
		"http issuer":               {resign, func(d *dir) { d.Issuer = "http://idp.example" }, accounts.ErrCorrupt},
		"no clients":                {resign, func(d *dir) { d.Clients = nil }, accounts.ErrCorrupt},
		"no CLI client":             {resign, func(d *dir) { d.Clients.Cli = "" }, accounts.ErrCorrupt},
		"browser is forge":          {resign, func(d *dir) { d.Clients.Forge = d.GetClients().GetBrowser() }, accounts.ErrCorrupt},
		"long client":               {resign, func(d *dir) { d.Clients.Forge = strings.Repeat("a", accounts.MaxClientIDSize+1) }, accounts.ErrCorrupt},
	}
	for name, tt := range tests {
		d := directory(tt.mutation)
		c := config(d)
		tt.change(d)
		if _, err := accounts.Encode(signingtest.Signer(), c, d); !errors.Is(err, tt.want) {
			t.Errorf("%s: Encode: got %v, want %v", name, err, tt.want)
		}
		b := marshal(t, envelope(t, marshal(t, d)))
		if _, err := accounts.Decode(t.Context(), verifierFunc(accept), c, b); !errors.Is(err, tt.want) {
			t.Errorf("%s: Decode: got %v, want %v", name, err, tt.want)
		}
	}
}

func TestEncodeInvalidUTF8(t *testing.T) {
	d := directory(resign)
	c := config(d)
	d.Bindings[0].Subject = "\xff"
	if _, err := accounts.Encode(signingtest.Signer(), c, d); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("got %v, want ErrCorrupt", err)
	}
}

func TestDecodeNoncanonicalDirectory(t *testing.T) {
	d := directory(resign)
	good := marshal(t, d)
	tests := map[string][]byte{
		"not protobuf": append(bytes.Clone(good), 0xff),
		// schema_version is the first field: tag 0x08, value 1.
		"long varint":      append([]byte{0x08, 0x81, 0x00}, good[2:]...),
		"fields reordered": append(bytes.Clone(good[2:]), good[:2]...),
		"repeated field":   append([]byte{0x08, 0x01}, good...),
		"explicit default": append(bytes.Clone(good), 0x62, 0x02, 0x10, 0x00),
	}
	for name, payload := range tests {
		b := marshal(t, envelope(t, payload))
		if _, err := accounts.Decode(t.Context(), verifierFunc(accept), config(d), b); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
}

// A malformed envelope is refused before any signature is checked.
func TestDecodeEnvelope(t *testing.T) {
	d := directory(resign)
	se := envelope(t, marshal(t, d))
	ml, ec := se.GetSignatures()[0], se.GetSignatures()[1]
	with := func(sigs ...*margitv1.Signature) []byte {
		return marshal(t, &margitv1.SignedAccountDirectory{Directory: se.GetDirectory(), Signatures: sigs})
	}
	good := with(ml, ec)
	extra := proto.CloneOf(ec)
	extra.ProtoReflect().SetUnknown(unknown())
	long := proto.CloneOf(ml)
	long.Value = make([]byte, 5<<10)
	big := proto.CloneOf(se)
	big.Directory = make([]byte, accounts.MaxSize)
	sigs := good[len(good)-len(marshal(t, &margitv1.SignedAccountDirectory{Signatures: se.GetSignatures()})):]

	tests := map[string][]byte{
		"empty":                      nil,
		"over MaxSize":               marshal(t, big),
		"no directory":               sigs,
		"no signatures":              with(),
		"one signature":              with(ml),
		"three signatures":           with(ml, ec, ec),
		"signatures swapped":         with(ec, ml),
		"same algorithm twice":       with(ml, ml),
		"oversized signature":        with(long, ec),
		"unknown field":              append(bytes.Clone(good), unknown()...),
		"unknown field in signature": with(ml, extra),
		"directory last":             append(bytes.Clone(sigs), good[:len(good)-len(sigs)]...),
		"truncated":                  good[:len(good)-1],
		"long tag":                   append([]byte{0x8a, 0x00}, good[1:]...),
		"long length":                append(append([]byte{0x0a}, longLength(len(se.GetDirectory()))...), append(bytes.Clone(se.GetDirectory()), sigs...)...),
		"signature not protobuf":     append(bytes.Clone(good[:len(good)-len(sigs)]), 0x12, 0x01, 0xff),
	}
	v := verifierFunc(func([]byte, []*margitv1.Signature) error {
		t.Error("signatures checked")
		return nil
	})
	for name, b := range tests {
		if _, err := accounts.Decode(t.Context(), v, config(d), b); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
}

// longLength encodes n as a varint of five bytes, more than n needs.
func longLength(n int) []byte {
	return []byte{byte(n) | 0x80, byte(n>>7) | 0x80, byte(n>>14) | 0x80, byte(n>>21) | 0x80, 0}
}

// An object of MaxSize bytes that holds millions of empty signatures must not
// make the decoder allocate a message for each.
func TestDecodeManySignatures(t *testing.T) {
	d := directory(resign)
	se := envelope(t, marshal(t, d))
	b := marshal(t, se)
	b = append(b, bytes.Repeat([]byte{0x12, 0x00}, (accounts.MaxSize-len(b))/2)...)
	c := config(d)
	allocs := testing.AllocsPerRun(5, func() {
		if _, err := accounts.Decode(t.Context(), verifierFunc(accept), c, b); !errors.Is(err, accounts.ErrCorrupt) {
			t.Errorf("got %v, want ErrCorrupt", err)
		}
	})
	if allocs > 100 {
		t.Errorf("%v allocations", allocs)
	}
}

func TestDecodeSignatures(t *testing.T) {
	d := directory(resign)
	b, err := accounts.Encode(signingtest.Signer(), config(d), d)
	if err != nil {
		t.Fatal(err)
	}
	st := fake.New(now)
	v := signingtest.Verifier(t, st)

	se := &margitv1.SignedAccountDirectory{}
	if err := proto.Unmarshal(b, se); err != nil {
		t.Fatal(err)
	}
	tampered := proto.CloneOf(se)
	tampered.Directory[len(tampered.GetDirectory())-1] ^= 1

	// The same keys sign other messages, which must not pass as a directory.
	otherPrefix := proto.CloneOf(se)
	otherPrefix.Signatures, err = signingtest.Signer().Sign(se.GetDirectory())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range signingtest.Signer().PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}

	for name, tt := range map[string]struct {
		v accounts.Verifier
		b []byte
	}{
		"tampered":           {v, marshal(t, tampered)},
		"no domain prefix":   {v, marshal(t, otherPrefix)},
		"revoked signer":     {signing.NewVerifier(st, nil, ids), b},
		"signer not trusted": {signing.NewVerifier(st, nil, nil), b},
	} {
		if _, err := accounts.Decode(t.Context(), tt.v, config(d), tt.b); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}
}

type failingSigner struct{ sigs []*margitv1.Signature }

var errSign = errors.New("no key")

func (s failingSigner) Sign([]byte) ([]*margitv1.Signature, error) {
	if s.sigs == nil {
		return nil, errSign
	}
	return s.sigs, nil
}

func TestEncodeSigner(t *testing.T) {
	d := directory(resign)
	if _, err := accounts.Encode(failingSigner{}, config(d), d); !errors.Is(err, errSign) {
		t.Errorf("got %v, want the signer's error", err)
	}
	one := failingSigner{sigs: []*margitv1.Signature{{Algorithm: signing.MLDSA87}}}
	if _, err := accounts.Encode(one, config(d), d); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("one signature: got %v, want ErrCorrupt", err)
	}
}

func TestConfigMismatch(t *testing.T) {
	type cfg = accounts.Config
	tests := map[string]struct {
		mutation margitv1.AccountMutation
		change   func(c *cfg)
	}{
		"directory":                 {resign, func(c *cfg) { c.DirectoryID = id(90) }},
		"epoch":                     {resign, func(c *cfg) { c.Epoch = id(90) }},
		"before the epoch":          {resign, func(c *cfg) { c.StartGeneration = 6 }},
		"resign starts the epoch":   {resign, func(c *cfg) { c.StartGeneration = 5 }},
		"recovery inside the epoch": {recovery, func(c *cfg) { c.StartGeneration = 4 }},
		"issuer spelling":           {resign, func(c *cfg) { c.Issuer += "/" }},
		"browser client":            {resign, func(c *cfg) { c.BrowserClientID = "x" }},
		"CLI client":                {resign, func(c *cfg) { c.CLIClientID = "x" }},
		"forge client":              {resign, func(c *cfg) { c.ForgeClientID = "" }},
		"clients swapped":           {resign, func(c *cfg) { c.BrowserClientID, c.CLIClientID = c.CLIClientID, c.BrowserClientID }},
	}
	for name, tt := range tests {
		d := directory(tt.mutation)
		c := config(d)
		tt.change(&c)
		b := marshal(t, envelope(t, marshal(t, d)))
		if _, err := accounts.Decode(t.Context(), verifierFunc(accept), c, b); !errors.Is(err, accounts.ErrMismatch) {
			t.Errorf("%s: got %v, want ErrMismatch", name, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	type cfg = accounts.Config
	good := config(directory(resign))
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(c *cfg){
		"directory":            func(c *cfg) { c.DirectoryID = "" },
		"epoch":                func(c *cfg) { c.Epoch = "x" },
		"generation":           func(c *cfg) { c.StartGeneration = 0 },
		"http issuer":          func(c *cfg) { c.Issuer = "http://idp.example" },
		"issuer without host":  func(c *cfg) { c.Issuer = "https:///x" },
		"issuer with userinfo": func(c *cfg) { c.Issuer = "https://user:pass@idp.example" },
		"issuer not a URL":     func(c *cfg) { c.Issuer = "https://%" },
		"long issuer":          func(c *cfg) { c.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-7) },
		"no browser client":    func(c *cfg) { c.BrowserClientID = "" },
		"no CLI client":        func(c *cfg) { c.CLIClientID = "" },
		"browser is CLI":       func(c *cfg) { c.BrowserClientID = c.CLIClientID },
		"browser is forge":     func(c *cfg) { c.ForgeClientID = c.BrowserClientID },
		"CLI is forge":         func(c *cfg) { c.ForgeClientID = c.CLIClientID },
		"long client":          func(c *cfg) { c.ForgeClientID = strings.Repeat("a", accounts.MaxClientIDSize+1) },
	} {
		c := good
		change(&c)
		if err := c.Validate(); !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("%s: got %v, want ErrConfig", name, err)
		}
		d := directory(resign)
		if _, err := accounts.Encode(signingtest.Signer(), c, d); !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("%s: Encode: got %v, want ErrConfig", name, err)
		}
	}
}

// fullBindings returns bindings that take exactly MaxBindingsSize bytes.
func fullBindings(t *testing.T) []*margitv1.AccountBinding {
	t.Helper()
	binding := func(i, size int) *margitv1.AccountBinding {
		return &margitv1.AccountBinding{Subject: fmt.Sprintf("%08d", i) + strings.Repeat("s", size-8), AccountId: id(1_000_000 + i), EventId: id(2_000_000 + i)}
	}
	size := func(b ...*margitv1.AccountBinding) int {
		return proto.Size(&margitv1.AccountDirectory{Bindings: b})
	}
	each := size(binding(0, accounts.MaxSubjectSize))
	n := accounts.MaxBindingsSize / each
	out := make([]*margitv1.AccountBinding, 0, n+1)
	for i := range n {
		out = append(out, binding(i, accounts.MaxSubjectSize))
	}
	for s := 8; s < accounts.MaxSubjectSize; s++ {
		if last := binding(n, s); size(last) == accounts.MaxBindingsSize-n*each {
			return append(out, last)
		}
	}
	t.Fatal("no subject size fills the directory exactly")
	return nil
}

// A full directory still takes every maintenance write with the largest
// configuration, and refuses one more byte of bindings.
func TestFullDirectory(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	full := fullBindings(t)
	for _, m := range []margitv1.AccountMutation{bind, setClients, resign, recovery} {
		d := directory(m)
		d.Generation = math.MaxUint64
		d.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-8)
		client := strings.Repeat("c", accounts.MaxClientIDSize-1)
		d.Clients = &margitv1.AccountClients{Browser: client + "1", Cli: client + "2", Forge: client + "3"}
		d.Bindings = full
		if m == bind {
			d.EventId = full[0].GetEventId()
		}
		if m == recovery {
			d.Parent.Generation = math.MaxUint64 - 1
		}
		b, err := accounts.Encode(signingtest.Signer(), config(d), d)
		if err != nil {
			t.Fatalf("%s: Encode: %v", m, err)
		}
		if _, err := accounts.Decode(t.Context(), v, config(d), b); err != nil {
			t.Fatalf("%s: Decode: %v", m, err)
		}
	}

	d := directory(resign)
	d.Bindings = append([]*margitv1.AccountBinding{}, full...)
	last := proto.CloneOf(full[len(full)-1])
	last.Subject += "s"
	d.Bindings[len(full)-1] = last
	if _, err := accounts.Encode(signingtest.Signer(), config(d), d); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("one byte over: got %v, want ErrFull", err)
	}
}

// Whatever envelope reaches the verifier has one encoding.
func FuzzDecodeEnvelope(f *testing.F) {
	d := directory(resign)
	c := config(d)
	// The verifier below checks framing only. Short signatures keep the
	// seed small enough for the fuzzer to mutate individual fields often.
	good := marshal(f, &margitv1.SignedAccountDirectory{
		Directory: []byte{1},
		Signatures: []*margitv1.Signature{
			{Algorithm: signing.MLDSA87},
			{Algorithm: signing.ECDSAP384},
		},
	})
	f.Add(good)
	f.Add(append(bytes.Clone(good), 0x12, 0x00))
	f.Add([]byte{0x0a, 0x00, 0x12, 0x00, 0x12, 0x00})
	f.Fuzz(func(t *testing.T, b []byte) {
		v := verifierFunc(func(msg []byte, sigs []*margitv1.Signature) error {
			payload, ok := bytes.CutPrefix(msg, []byte(prefix))
			if !ok || len(sigs) != 2 {
				t.Fatalf("message %q with %d signatures", msg, len(sigs))
			}

			// An empty directory is a present field here and absent in the
			// protobuf encoding. It never decodes.
			if len(payload) == 0 {
				return nil
			}
			if !bytes.Equal(marshal(t, &margitv1.SignedAccountDirectory{Directory: payload, Signatures: sigs}), b) {
				t.Fatal("verified an envelope with another encoding")
			}
			return nil
		})
		_, _ = accounts.Decode(t.Context(), v, c, b)
	})
}

// Whatever directory decodes has one encoding.
func FuzzDecodeDirectory(f *testing.F) {
	d := directory(resign)
	c := config(d)
	sigs := []*margitv1.Signature{{Algorithm: signing.MLDSA87}, {Algorithm: signing.ECDSAP384}}
	for _, m := range mutations {
		f.Add(marshal(f, directory(m)))
	}
	f.Add(append(marshal(f, d), unknown()...))
	f.Add([]byte{0x08, 0x81, 0x00})
	f.Add(marshal(f, withStates(d, state(10, true, 0, 30))))
	f.Fuzz(func(t *testing.T, payload []byte) {
		b := marshal(t, &margitv1.SignedAccountDirectory{Directory: payload, Signatures: sigs})
		got, err := accounts.Decode(t.Context(), verifierFunc(accept), c, b)
		if err != nil {
			return
		}
		if len(got.GetStates()) > 0 {
			t.Fatal("decoded state records in version 1")
		}
		if !bytes.Equal(canonical(got), payload) {
			t.Fatal("decoded a directory with another encoding")
		}
	})
}
