package accounts_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"math"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// signed signs d as it is, with the configuration that names it.
func signed(t *testing.T, d *margitv1.AccountDirectory) accounts.Signed {
	t.Helper()
	return accounts.Signed{Config: config(d), Envelope: marshal(t, envelope(t, marshal(t, d)))}
}

// successor returns a valid directory that m produced from d, which env holds.
func successor(d *margitv1.AccountDirectory, env []byte, m margitv1.AccountMutation) *margitv1.AccountDirectory {
	sum := sha512.Sum384(env)
	n := proto.CloneOf(d)
	n.Generation++
	n.WriterToken = bytes.Repeat([]byte{8}, 16)
	n.EventId = id(30)
	n.Mutation = m
	n.PreviousSha384 = sum[:]
	n.Parent = nil
	if m == bind {
		insert(n, "alina", 12, 30)
	}
	if m == setClients {
		n.Clients = &margitv1.AccountClients{Browser: "web2", Cli: "cli"}
	}
	return n
}

// insert adds a binding in subject order.
func insert(d *margitv1.AccountDirectory, sub string, account, event int) {
	i := 0
	for i < len(d.GetBindings()) && d.GetBindings()[i].GetSubject() < sub {
		i++
	}
	d.Bindings = slices.Insert(d.GetBindings(), i, &margitv1.AccountBinding{Subject: sub, AccountId: id(account), EventId: id(event)})
}

func TestVerifySuccessor(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, from := range mutations {
		d := directory(from)
		prev := signed(t, d)
		for _, m := range []margitv1.AccountMutation{bind, setClients, resign} {
			want := successor(d, prev.Envelope, m)
			next := signed(t, want)
			next.Config.StartGeneration = prev.Config.StartGeneration
			got, err := accounts.VerifySuccessor(t.Context(), v, prev, next)
			if err != nil {
				t.Errorf("%s after %s: %v", m, from, err)
				continue
			}
			if !proto.Equal(got, want) {
				t.Errorf("%s after %s: got %v, want %v", m, from, got, want)
			}
		}
	}
}

// Each next directory is valid and signed on its own.
func TestVerifySuccessorRejects(t *testing.T) {
	type dir = margitv1.AccountDirectory
	v := signingtest.Verifier(t, fake.New(now))
	d := directory(resign)
	prev := signed(t, d)
	payloadSum := sha512.Sum384(marshal(t, d))

	tests := map[string]struct {
		mutation margitv1.AccountMutation
		change   func(n *dir)
	}{
		"other directory":         {resign, func(n *dir) { n.DirectoryId = id(90) }},
		"other epoch":             {resign, func(n *dir) { n.Epoch = id(90) }},
		"other issuer":            {resign, func(n *dir) { n.Issuer += "/" }},
		"other init event":        {resign, func(n *dir) { n.InitEventId = id(90) }},
		"same generation":         {resign, func(n *dir) { n.Generation-- }},
		"generation gap":          {resign, func(n *dir) { n.Generation++ }},
		"other digest":            {resign, func(n *dir) { n.PreviousSha384 = make([]byte, 48) }},
		"digest of the payload":   {resign, func(n *dir) { n.PreviousSha384 = payloadSum[:] }},
		"writer token reused":     {resign, func(n *dir) { n.WriterToken = d.GetWriterToken() }},
		"event reused":            {resign, func(n *dir) { n.EventId = d.GetEventId() }},
		"event reused by bind":    {bind, func(n *dir) { n.EventId = d.GetEventId(); n.Bindings[1].EventId = d.GetEventId() }},
		"bind changes clients":    {bind, func(n *dir) { n.Clients.Cli = "cli2" }},
		"resign changes clients":  {resign, func(n *dir) { n.Clients.Forge = "" }},
		"bind adds two":           {bind, func(n *dir) { insert(n, "carol", 13, 31) }},
		"bind adds none":          {bind, func(n *dir) { n.Bindings = d.GetBindings(); n.EventId = id(21) }},
		"bind replaces a binding": {bind, func(n *dir) { n.Bindings = n.GetBindings()[1:] }},
		"bind changes a subject":  {bind, func(n *dir) { n.Bindings[0].Subject = "Alice" }},
		"bind changes an account": {bind, func(n *dir) { n.Bindings[0].AccountId = id(13) }},
		"bind changes an event":   {bind, func(n *dir) { n.Bindings[0].EventId = id(31) }},
		"resign adds":             {resign, func(n *dir) { insert(n, "carol", 13, 31) }},
		"resign drops":            {resign, func(n *dir) { n.Bindings = n.GetBindings()[1:] }},
		"set clients adds":        {setClients, func(n *dir) { insert(n, "carol", 13, 31) }},
		"set clients rebinds":     {setClients, func(n *dir) { n.Bindings[1].AccountId = id(13) }},
	}
	reject := func(name string, next accounts.Signed) {
		t.Helper()
		if _, err := accounts.Decode(t.Context(), v, next.Config, next.Envelope); err != nil {
			t.Errorf("%s: next isn't valid on its own: %v", name, err)
		}
		if _, err := accounts.VerifySuccessor(t.Context(), v, prev, next); !errors.Is(err, accounts.ErrSuccessor) {
			t.Errorf("%s: got %v, want ErrSuccessor", name, err)
		}
	}
	for name, tt := range tests {
		n := successor(d, prev.Envelope, tt.mutation)
		tt.change(n)
		reject(name, signed(t, n))
	}

	next := signed(t, successor(d, prev.Envelope, resign))
	next.Config.StartGeneration = 2
	reject("other starting generation", next)

	n := directory(initialize)
	n.WriterToken = bytes.Repeat([]byte{8}, 16)
	reject("initialization", signed(t, n))

	// Recovery into the same epoch, at the next generation.
	n = successor(d, prev.Envelope, recovery)
	n.PreviousSha384 = nil
	n.Parent = &margitv1.AccountEpochParent{Epoch: id(5), Generation: d.GetGeneration(), Sha384: make([]byte, 48)}
	reject("recovery", signed(t, n))
}

// An epoch start with the pin of prev reaches the mutation check.
func TestVerifySuccessorRejectsEpochStart(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, m := range []margitv1.AccountMutation{initialize, recovery} {
		d := directory(m)
		prev := signed(t, d)
		n := proto.CloneOf(d)
		n.WriterToken = bytes.Repeat([]byte{8}, 16)
		if _, err := accounts.VerifySuccessor(t.Context(), v, prev, signed(t, n)); !errors.Is(err, accounts.ErrSuccessor) {
			t.Errorf("%s: got %v, want ErrSuccessor", m, err)
		}
	}
}

func TestVerifySuccessorLastGeneration(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	d := directory(resign)
	d.Generation = math.MaxUint64 - 1
	prev := signed(t, d)
	last := successor(d, prev.Envelope, resign)
	next := signed(t, last)
	if _, err := accounts.VerifySuccessor(t.Context(), v, prev, next); err != nil {
		t.Fatal(err)
	}

	wrapped := successor(last, next.Envelope, resign)
	wrapped.WriterToken = bytes.Repeat([]byte{9}, 16)
	wrapped.EventId = id(31)
	if _, err := accounts.VerifySuccessor(t.Context(), v, next, signed(t, wrapped)); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("generation %d: got %v, want ErrCorrupt", wrapped.GetGeneration(), err)
	}
}

// Both envelopes are verified, each against its own configuration.
func TestVerifySuccessorDecodes(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	d := directory(resign)
	prev := signed(t, d)
	next := signed(t, successor(d, prev.Envelope, setClients))

	// The last byte belongs to the ECDSA signature.
	tamper := func(s accounts.Signed) accounts.Signed {
		s.Envelope = bytes.Clone(s.Envelope)
		s.Envelope[len(s.Envelope)-1] ^= 1
		return s
	}
	for name, tt := range map[string]struct {
		prev, next accounts.Signed
		want       error
	}{
		"previous tampered":        {tamper(prev), next, signing.ErrSignature},
		"next tampered":            {prev, tamper(next), signing.ErrSignature},
		"previous with new config": {accounts.Signed{Config: next.Config, Envelope: prev.Envelope}, next, accounts.ErrMismatch},
		"next with old config":     {prev, accounts.Signed{Config: prev.Config, Envelope: next.Envelope}, accounts.ErrMismatch},
	} {
		if _, err := accounts.VerifySuccessor(t.Context(), v, tt.prev, tt.next); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
}
