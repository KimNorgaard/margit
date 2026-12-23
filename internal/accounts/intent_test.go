package accounts_test

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var operator = wal.Actor{Subject: "operator", TokenID: id(40), RequestID: id(41)}

// intent returns the intent of directory(m). A bind adds bob, and a suspend or
// reactivate changes the account of alice.
func intent(m margitv1.AccountMutation) *margitv1.AccountDirectoryIntent {
	d := directory(m)
	in := &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    m,
	}
	if m == bind {
		in.Issuer, in.Subject, in.AccountId = "https://idp.example", "bob", id(11)
	}
	if m == suspend || m == reactivate {
		in.AccountId = id(10)
	}
	return in
}

// recorded writes intent(m) and returns the event read back with its
// signatures checked, and the decoded directory that names it.
func recorded(t *testing.T, m margitv1.AccountMutation) (*margitv1.AuditEvent, *margitv1.AccountDirectory) {
	t.Helper()
	st := fake.New(now)
	v := signingtest.Verifier(t, st)
	eventID, err := accounts.WriteIntent(t.Context(), audit.NewWriter(st, signingtest.Signer(), now), operator, intent(m))
	if err != nil {
		t.Fatalf("%s: WriteIntent: %v", m, err)
	}
	_, e, err := audit.Read(t.Context(), st, v, audit.Prefix+eventID)
	if err != nil {
		t.Fatalf("%s: Read: %v", m, err)
	}

	d, encode, decode := directory(m), accounts.Encode, accounts.Decode
	if m == suspend || m == reactivate {
		d, encode, decode = directoryV2(m), accounts.EncodeV2, accounts.DecodeV2
		d.States[0].EventId = eventID
	}
	d.EventId = eventID
	if m == initialize {
		d.InitEventId = eventID
	}
	if m == bind {
		d.Bindings[1].EventId = eventID
	}
	b, err := encode(signingtest.Signer(), config(d), d)
	if err != nil {
		t.Fatalf("%s: Encode: %v", m, err)
	}
	d, err = decode(t.Context(), v, config(d), b)
	if err != nil {
		t.Fatalf("%s: Decode: %v", m, err)
	}
	return e, d
}

func TestIntentReadBack(t *testing.T) {
	for _, m := range mutationsV2 {
		e, d := recorded(t, m)
		if got := (wal.Actor{Subject: e.GetActor(), TokenID: e.GetActorTokenId(), RequestID: e.GetRequestId()}); got != operator {
			t.Errorf("%s: actor %v, want %v", m, got, operator)
		}
		if got, want := e.GetAccountDirectoryIntent(), intent(m); !proto.Equal(got, want) {
			t.Errorf("%s: intent %v, want %v", m, got, want)
		}
		if err := accounts.MatchIntent(e, d); err != nil {
			t.Errorf("%s: MatchIntent: %v", m, err)
		}
	}
}

// checkNoEvents fails the test if st holds an audit event.
func checkNoEvents(t *testing.T, name string, st *fake.Store) {
	t.Helper()
	for o, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		t.Errorf("%s: wrote %s", name, o.Key)
	}
}

func TestWriteIntentRejects(t *testing.T) {
	type in = margitv1.AccountDirectoryIntent
	st := fake.New(now)
	aw := audit.NewWriter(st, signingtest.Signer(), now)
	for name, tt := range map[string]struct {
		mutation margitv1.AccountMutation
		change   func(i *in)
	}{
		"directory":                  {resign, func(i *in) { i.DirectoryId = "x" }},
		"epoch":                      {resign, func(i *in) { i.Epoch = "" }},
		"writer token":               {resign, func(i *in) { i.WriterToken = i.GetWriterToken()[1:] }},
		"unknown field":              {resign, func(i *in) { i.ProtoReflect().SetUnknown(unknown()) }},
		"no mutation":                {resign, func(i *in) { i.Mutation = 0 }},
		"unknown mutation":           {resign, func(i *in) { i.Mutation = 99 }},
		"initialize generation 2":    {initialize, func(i *in) { i.Generation = 2 }},
		"resign generation 1":        {resign, func(i *in) { i.Generation = 1 }},
		"recovery generation 0":      {recovery, func(i *in) { i.Generation = 0 }},
		"resign with issuer":         {resign, func(i *in) { i.Issuer = "https://idp.example" }},
		"resign with subject":        {resign, func(i *in) { i.Subject = "bob" }},
		"resign with account":        {resign, func(i *in) { i.AccountId = id(11) }},
		"bind without issuer":        {bind, func(i *in) { i.Issuer = "" }},
		"bind, issuer with userinfo": {bind, func(i *in) { i.Issuer = "https://user:pass@idp.example" }},
		"bind, http issuer":          {bind, func(i *in) { i.Issuer = "http://idp.example" }},
		"bind, long issuer":          {bind, func(i *in) { i.Issuer = "https://" + strings.Repeat("a", accounts.MaxIssuerSize-7) }},
		"bind without subject":       {bind, func(i *in) { i.Subject = "" }},
		"bind, long subject":         {bind, func(i *in) { i.Subject = strings.Repeat("a", accounts.MaxSubjectSize+1) }},
		"bind without account":       {bind, func(i *in) { i.AccountId = "" }},
		"suspend generation 1":       {suspend, func(i *in) { i.Generation = 1 }},
		"suspend without account":    {suspend, func(i *in) { i.AccountId = "" }},
		"reactivate, bad account":    {reactivate, func(i *in) { i.AccountId = "x" }},
		"suspend with issuer":        {suspend, func(i *in) { i.Issuer = "https://idp.example" }},
		"reactivate with subject":    {reactivate, func(i *in) { i.Subject = "alice" }},
	} {
		i := intent(tt.mutation)
		tt.change(i)
		if got, err := accounts.WriteIntent(t.Context(), aw, operator, i); got != "" || !errors.Is(err, accounts.ErrIntent) {
			t.Errorf("%s: got %q, %v, want ErrIntent", name, got, err)
		}
	}
	if got, err := accounts.WriteIntent(t.Context(), aw, operator, nil); got != "" || !errors.Is(err, accounts.ErrIntent) {
		t.Errorf("nil intent: got %q, %v, want ErrIntent", got, err)
	}
	if got, err := accounts.WriteIntent(t.Context(), aw, wal.Actor{}, intent(resign)); got != "" || !errors.Is(err, accounts.ErrIntent) {
		t.Errorf("no actor: got %q, %v, want ErrIntent", got, err)
	}
	checkNoEvents(t, "rejected intents", st)
}

// Suspending or reactivating an account needs the administrator's token ID, both
// to sign the intent and to match it. Other changes can come without a token.
func TestIntentTokenID(t *testing.T) {
	for _, m := range mutationsV2 {
		for name, tokenID := range map[string]string{"none": "", "not a ULID": "x"} {
			var wantWrite, wantMatch error
			if m == suspend || m == reactivate {
				wantWrite, wantMatch = accounts.ErrIntent, accounts.ErrIntentMismatch
			}

			st := fake.New(now)
			a := operator
			a.TokenID = tokenID
			got, err := accounts.WriteIntent(t.Context(), audit.NewWriter(st, signingtest.Signer(), now), a, intent(m))
			if !errors.Is(err, wantWrite) || (got == "") != (wantWrite != nil) {
				t.Errorf("%s, %s: WriteIntent: got %q, %v, want %v", m, name, got, err, wantWrite)
			}
			if wantWrite != nil {
				checkNoEvents(t, m.String()+", "+name, st)
			}

			e, d := recorded(t, m)
			e.ActorTokenId = tokenID
			if err := accounts.MatchIntent(e, d); !errors.Is(err, wantMatch) {
				t.Errorf("%s, %s: MatchIntent: got %v, want %v", m, name, err, wantMatch)
			}
		}
	}
}

// A failed audit write gives the caller no ID to put in a directory.
func TestWriteIntentFails(t *testing.T) {
	boom := errors.New("boom")
	failing := fake.New(now)
	failing.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(boom)})
	for name, tt := range map[string]struct {
		st     *fake.Store
		signer audit.Signer
		want   error
	}{
		"store":  {failing, signingtest.Signer(), boom},
		"signer": {fake.New(now), failingSigner{}, errSign},
	} {
		got, err := accounts.WriteIntent(t.Context(), audit.NewWriter(tt.st, tt.signer, now), operator, intent(bind))
		if got != "" || !errors.Is(err, tt.want) {
			t.Errorf("%s: got %q, %v, want %v", name, got, err, tt.want)
		}
		checkNoEvents(t, name, tt.st)
	}
}

func TestMatchIntentRejects(t *testing.T) {
	type (
		event = margitv1.AuditEvent
		dir   = margitv1.AccountDirectory
	)
	for name, tt := range map[string]struct {
		mutation margitv1.AccountMutation
		change   func(e *event, d *dir)
	}{
		"other event":     {resign, func(e *event, _ *dir) { e.Id = id(90) }},
		"no actor":        {resign, func(e *event, _ *dir) { e.Actor = "" }},
		"no body":         {resign, func(e *event, _ *dir) { e.Body = nil }},
		"other body":      {resign, func(e *event, _ *dir) { e.Body = &margitv1.AuditEvent_TokenIssued{} }},
		"unknown field":   {resign, func(e *event, _ *dir) { e.GetAccountDirectoryIntent().ProtoReflect().SetUnknown(unknown()) }},
		"directory":       {resign, func(_ *event, d *dir) { d.DirectoryId = id(90) }},
		"epoch":           {resign, func(_ *event, d *dir) { d.Epoch = id(90) }},
		"generation":      {resign, func(_ *event, d *dir) { d.Generation++ }},
		"writer token":    {resign, func(_ *event, d *dir) { d.WriterToken[0]++ }},
		"mutation":        {resign, func(_ *event, d *dir) { d.Mutation = setClients }},
		"resign, subject": {resign, func(e *event, _ *dir) { e.GetAccountDirectoryIntent().Subject = "bob" }},
		"bind, issuer":    {bind, func(_ *event, d *dir) { d.Issuer += "/" }},
		"bind, subject":   {bind, func(_ *event, d *dir) { d.Bindings[1].Subject = "carol" }},
		"bind, account":   {bind, func(_ *event, d *dir) { d.Bindings[1].AccountId = id(12) }},
		"bind, existing binding": {bind, func(e *event, _ *dir) {
			i := e.GetAccountDirectoryIntent()
			i.Subject, i.AccountId = "alice", id(10)
		}},
		"suspend, other account":    {suspend, func(e *event, _ *dir) { e.GetAccountDirectoryIntent().AccountId = id(11) }},
		"reactivate, other account": {reactivate, func(e *event, _ *dir) { e.GetAccountDirectoryIntent().AccountId = id(11) }},
		"suspend, other mutation":   {suspend, func(e *event, _ *dir) { e.GetAccountDirectoryIntent().Mutation = reactivate }},

		// Decode refuses these directories, and so does MatchIntent.
		"suspend without its state": {suspend, func(e *event, d *dir) {
			e.GetAccountDirectoryIntent().AccountId = ""
			d.States = nil
		}},
		"bind without its binding": {bind, func(e *event, d *dir) {
			i := e.GetAccountDirectoryIntent()
			i.Subject, i.AccountId = "", ""
			d.Bindings = nil
		}},
		"empty": {resign, func(e *event, d *dir) {
			proto.Reset(d)
			e.Id = ""
			e.Body = &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: &margitv1.AccountDirectoryIntent{}}
		}},
	} {
		e, d := recorded(t, tt.mutation)
		tt.change(e, d)
		if err := accounts.MatchIntent(e, d); !errors.Is(err, accounts.ErrIntentMismatch) {
			t.Errorf("%s: got %v, want ErrIntentMismatch", name, err)
		}
	}
}
