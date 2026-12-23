package accounts_test

import (
	"bytes"
	"context"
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

// verifyRecovery calls the function for the version of the parent directory p.
func verifyRecovery(ctx context.Context, v accounts.Verifier, p *margitv1.AccountDirectory, parent, next accounts.Signed) (*margitv1.AccountDirectory, error) {
	if p.GetSchemaVersion() == accounts.SchemaVersion2 {
		return accounts.VerifyRecoveryFromV2(ctx, v, parent, next)
	}
	return accounts.VerifyRecoveryFromV1(ctx, v, parent, next)
}

// recoveredFrom returns a valid version 2 directory that continues p, which env
// holds, in a new epoch.
func recoveredFrom(p *margitv1.AccountDirectory, env []byte) *margitv1.AccountDirectory {
	sum := sha512.Sum384(env)
	n := proto.CloneOf(p)
	n.SchemaVersion = accounts.SchemaVersion2
	n.Epoch = id(6)
	n.Generation++
	n.WriterToken = bytes.Repeat([]byte{8}, 16)
	n.EventId = id(30)
	n.Mutation = recovery
	n.PreviousSha384 = nil
	n.Parent = &margitv1.AccountEpochParent{Epoch: p.GetEpoch(), Generation: p.GetGeneration(), Sha384: sum[:]}
	return n
}

// Every kind of generation can be the last one of the parent epoch.
func TestVerifyRecovery(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	parents := make([]*margitv1.AccountDirectory, 0, len(mutations)+len(mutationsV2))
	for _, m := range mutations {
		parents = append(parents, directory(m))
	}
	for _, m := range mutationsV2 {
		parents = append(parents, directoryV2(m))
	}
	for _, p := range parents {
		parent := signed(t, p)
		want := recoveredFrom(p, parent.Envelope)
		got, err := verifyRecovery(t.Context(), v, p, parent, signed(t, want))
		if err != nil {
			t.Errorf("version %d, %s: %v", p.GetSchemaVersion(), p.GetMutation(), err)
			continue
		}
		if !proto.Equal(got, want) {
			t.Errorf("version %d, %s: got %v, want %v", p.GetSchemaVersion(), p.GetMutation(), got, want)
		}
	}
}

// Each recovered directory is valid and signed on its own.
func TestVerifyRecoveryRejects(t *testing.T) {
	type (
		dir    = margitv1.AccountDirectory
		states = []*margitv1.AccountState
	)
	v := signingtest.Verifier(t, fake.New(now))
	reject := func(name string, p *dir, change func(n *dir)) {
		t.Helper()
		parent := signed(t, p)
		n := recoveredFrom(p, parent.Envelope)
		change(n)
		next := signed(t, n)
		if _, err := accounts.DecodeV2(t.Context(), v, next.Config, next.Envelope); err != nil {
			t.Errorf("version %d, %s: next isn't valid on its own: %v", p.GetSchemaVersion(), name, err)
		}
		if got, err := verifyRecovery(t.Context(), v, p, parent, next); got != nil || !errors.Is(err, accounts.ErrRecovery) {
			t.Errorf("version %d, %s: got %v, %v, want ErrRecovery", p.GetSchemaVersion(), name, got, err)
		}
	}

	// The parent has no state records, so a changed binding is the only
	// difference. It started its own epoch by a recovery from epoch 5.
	for _, p := range []*dir{directory(recovery), withStates(directoryV2(recovery))} {
		payloadSum := sha512.Sum384(marshal(t, p))
		for name, change := range map[string]func(n *dir){
			"other directory":        func(n *dir) { n.DirectoryId = id(90) },
			"other issuer":           func(n *dir) { n.Issuer += "/" },
			"other init event":       func(n *dir) { n.InitEventId = id(90) },
			"other browser client":   func(n *dir) { n.Clients.Browser = "web2" },
			"other CLI client":       func(n *dir) { n.Clients.Cli = "cli2" },
			"no forge client":        func(n *dir) { n.Clients.Forge = "" },
			"link to another epoch":  func(n *dir) { n.Parent.Epoch = id(90) },
			"link to a later one":    func(n *dir) { n.Generation++; n.Parent.Generation++ },
			"link to an earlier one": func(n *dir) { n.Generation--; n.Parent.Generation-- },
			"link to other bytes":    func(n *dir) { n.Parent.Sha384 = make([]byte, 48) },
			"digest of the payload":  func(n *dir) { n.Parent.Sha384 = payloadSum[:] },
			"epoch reused":           func(n *dir) { n.Epoch = p.GetParent().GetEpoch() },
			"writer token reused":    func(n *dir) { n.WriterToken = p.GetWriterToken() },
			"event reused":           func(n *dir) { n.EventId = p.GetEventId() },
			"binding dropped":        func(n *dir) { n.Bindings = n.GetBindings()[1:] },
			"all bindings dropped":   func(n *dir) { n.Bindings = nil },
			"binding added":          func(n *dir) { insert(n, "carol", 13, 31) },
			"subject changed":        func(n *dir) { n.Bindings[0].Subject = "Alice" },
			"account changed":        func(n *dir) { n.Bindings[0].AccountId = id(13) },
			"binding event changed":  func(n *dir) { n.Bindings[0].EventId = id(31) },
			"state added":            func(n *dir) { n.States = states{state(10, true, 0, 50)} },
			"re-sign in a new epoch": func(n *dir) {
				n.Mutation, n.PreviousSha384, n.Parent = resign, n.GetParent().GetSha384(), nil
			},
		} {
			reject(name, p, change)
		}
	}

	// Account 10 is suspended, and 11 is active with a cutoff.
	p := directoryV2(resign)
	suspended, active := p.GetStates()[0], p.GetStates()[1]
	for name, changed := range map[string]states{
		"all states dropped":  nil,
		"suspension dropped":  {active},
		"cutoff dropped":      {suspended},
		"suspension lifted":   {state(10, false, 100, 50), active},
		"cutoff moved back":   {suspended, state(11, false, 99, 51)},
		"cutoff moved ahead":  {suspended, state(11, false, 101, 51)},
		"state event changed": {state(10, true, 0, 52), active},
	} {
		reject(name, p, func(n *dir) { n.States = changed })
	}
}

// The caller states the version of the parent, and a recovery always writes
// version 2.
func TestVerifyRecoveryVersions(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, tt := range []struct {
		parent, next uint32
		fromV1       error
		fromV2       error
	}{
		{1, 1, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
		{1, 2, nil, accounts.ErrSchemaVersion},
		{2, 1, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
		{2, 2, accounts.ErrSchemaVersion, nil},
		{1, 3, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
		{3, 2, accounts.ErrSchemaVersion, accounts.ErrSchemaVersion},
	} {
		p := directory(resign)
		p.SchemaVersion = tt.parent
		parent := signed(t, p)
		n := recoveredFrom(p, parent.Envelope)
		n.SchemaVersion = tt.next
		next := signed(t, n)
		if _, err := accounts.VerifyRecoveryFromV1(t.Context(), v, parent, next); !errors.Is(err, tt.fromV1) {
			t.Errorf("%d to %d: VerifyRecoveryFromV1: got %v, want %v", tt.parent, tt.next, err, tt.fromV1)
		}
		if _, err := accounts.VerifyRecoveryFromV2(t.Context(), v, parent, next); !errors.Is(err, tt.fromV2) {
			t.Errorf("%d to %d: VerifyRecoveryFromV2: got %v, want %v", tt.parent, tt.next, err, tt.fromV2)
		}
	}
}

// Both envelopes are verified, each against its own configuration.
func TestVerifyRecoveryDecodes(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for _, p := range []*margitv1.AccountDirectory{directory(resign), directoryV2(resign)} {
		parent := signed(t, p)
		next := signed(t, recoveredFrom(p, parent.Envelope))

		// The last byte belongs to the ECDSA signature.
		tamper := func(s accounts.Signed) accounts.Signed {
			s.Envelope = bytes.Clone(s.Envelope)
			s.Envelope[len(s.Envelope)-1] ^= 1
			return s
		}
		early := next
		early.Config.StartGeneration--
		for name, tt := range map[string]struct {
			parent, next accounts.Signed
			want         error
		}{
			"parent tampered":         {tamper(parent), next, signing.ErrSignature},
			"next tampered":           {parent, tamper(next), signing.ErrSignature},
			"parent with next config": {accounts.Signed{Config: next.Config, Envelope: parent.Envelope}, next, accounts.ErrMismatch},
			"next with parent config": {parent, accounts.Signed{Config: parent.Config, Envelope: next.Envelope}, accounts.ErrMismatch},
			"epoch pinned too early":  {parent, early, accounts.ErrMismatch},
			"no parent pin":           {accounts.Signed{Envelope: parent.Envelope}, next, accounts.ErrConfig},
			"no next envelope":        {parent, accounts.Signed{Config: next.Config}, accounts.ErrCorrupt},
		} {
			if got, err := verifyRecovery(t.Context(), v, p, tt.parent, tt.next); got != nil || !errors.Is(err, tt.want) {
				t.Errorf("version %d, %s: got %v, %v, want %v", p.GetSchemaVersion(), name, got, err, tt.want)
			}
		}
	}
}

// A retired or revoked key counts on neither side.
func TestVerifyRecoveryKeys(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	ks := fake.New(now)
	oldIDs, curIDs := publishKeys(t, ks, old), publishKeys(t, ks, cur)
	both := slices.Concat(oldIDs, curIDs)
	sign := func(s accounts.Signer, d *margitv1.AccountDirectory) accounts.Signed {
		return accounts.Signed{Config: config(d), Envelope: archiveGeneration(t, s, d).Envelope}
	}
	for _, p := range []*margitv1.AccountDirectory{directory(resign), directoryV2(resign)} {
		for name, signers := range map[string]struct{ parent, next accounts.Signer }{
			"old parent key": {old, cur},
			"old next key":   {cur, old},
		} {
			parent := sign(signers.parent, p)
			next := sign(signers.next, recoveredFrom(p, parent.Envelope))
			for state, tt := range map[string]struct {
				v    accounts.Verifier
				want error
			}{
				"trusted": {signing.NewVerifier(ks, both, nil), nil},
				"retired": {signing.NewVerifier(ks, curIDs, nil), signing.ErrSignature},
				"revoked": {signing.NewVerifier(ks, both, oldIDs), signing.ErrSignature},
			} {
				if _, err := verifyRecovery(t.Context(), tt.v, p, parent, next); !errors.Is(err, tt.want) {
					t.Errorf("version %d, %s, %s: got %v, want %v", p.GetSchemaVersion(), name, state, err, tt.want)
				}
			}
		}
	}
}

// Version 2 reserves room for a state record of every account, so the largest
// version 1 directories can't move to it.
func TestVerifyRecoveryCapacity(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	full, states := fullV2(t)
	n := len(states)

	v1, v2 := directory(resign), directoryV2(resign)
	v1.Bindings = full[:n]
	v2.Bindings, v2.States = full[:n], states
	for _, p := range []*margitv1.AccountDirectory{v1, v2} {
		parent := signed(t, p)
		got, err := verifyRecovery(t.Context(), v, p, parent, signed(t, recoveredFrom(p, parent.Envelope)))
		if err != nil {
			t.Fatalf("version %d: %v", p.GetSchemaVersion(), err)
		}
		if len(got.GetBindings()) != n || len(got.GetStates()) != len(p.GetStates()) {
			t.Errorf("version %d: got %d bindings and %d states", p.GetSchemaVersion(), len(got.GetBindings()), len(got.GetStates()))
		}
	}

	v1.Bindings = full[:n+1]
	parent := signed(t, v1)
	if _, err := accounts.Decode(t.Context(), v, parent.Config, parent.Envelope); err != nil {
		t.Fatalf("parent isn't valid on its own: %v", err)
	}
	over := recoveredFrom(v1, parent.Envelope)
	dropped := proto.CloneOf(over)
	dropped.Bindings = dropped.GetBindings()[:n]
	for name, d := range map[string]*margitv1.AccountDirectory{"one binding over": over, "dropped to fit": dropped} {
		if _, err := accounts.VerifyRecoveryFromV1(t.Context(), v, parent, signed(t, d)); !errors.Is(err, accounts.ErrFull) {
			t.Errorf("%s: got %v, want ErrFull", name, err)
		}
	}
}

func TestVerifyRecoveryLastGeneration(t *testing.T) {
	v := signingtest.Verifier(t, fake.New(now))
	for gen, want := range map[uint64]error{math.MaxUint64 - 1: nil, math.MaxUint64: accounts.ErrCorrupt} {
		p := directory(resign)
		p.Generation = gen
		parent := signed(t, p)
		next := signed(t, recoveredFrom(p, parent.Envelope))

		// The generation after the last one wraps to 0, which no pin allows.
		next.Config.StartGeneration = max(next.Config.StartGeneration, 1)
		if _, err := accounts.VerifyRecoveryFromV1(t.Context(), v, parent, next); !errors.Is(err, want) {
			t.Errorf("parent generation %d: got %v, want %v", gen, err, want)
		}
	}
}
