package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrSuccessor means a valid directory isn't a routine successor of another.
var ErrSuccessor = errors.New("accounts: not a routine successor")

// Signed is an encoded SignedAccountDirectory and the configuration it must
// match.
type Signed struct {
	Config   Config
	Envelope []byte
}

// VerifySuccessor decodes prev and next with Decode and returns the directory
// of next. It returns ErrSuccessor unless next is one bind, client change or
// re-sign after prev in the same epoch. It compares only these two generations,
// so it can't see a writer token or event ID reused from an older one.
func VerifySuccessor(ctx context.Context, v Verifier, prev, next Signed) (*margitv1.AccountDirectory, error) {
	p, err := Decode(ctx, v, prev.Config, prev.Envelope)
	if err != nil {
		return nil, fmt.Errorf("previous generation: %w", err)
	}
	n, err := Decode(ctx, v, next.Config, next.Envelope)
	if err != nil {
		return nil, fmt.Errorf("next generation: %w", err)
	}

	// Decode matched each directory to its own configuration.
	pc, nc := prev.Config, next.Config
	if nc.DirectoryID != pc.DirectoryID || nc.Epoch != pc.Epoch || nc.StartGeneration != pc.StartGeneration || nc.Issuer != pc.Issuer {
		return nil, fmt.Errorf("%w: pin or issuer differs", ErrSuccessor)
	}
	if err := checkSuccessor(p, n, sha512.Sum384(prev.Envelope)); err != nil {
		return nil, err
	}
	return n, nil
}

// checkSuccessor compares two decoded directories of one epoch. digest is the
// SHA-384 of the whole envelope of p.
func checkSuccessor(p, n *margitv1.AccountDirectory, digest [sha512.Size384]byte) error {
	m := n.GetMutation()
	if m == margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE || m == margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER {
		return fmt.Errorf("%w: %s starts an epoch", ErrSuccessor, m)
	}

	// Every other mutation has a generation above 1, so this can't wrap.
	if n.GetGeneration()-1 != p.GetGeneration() {
		return fmt.Errorf("%w: generation %d after %d", ErrSuccessor, n.GetGeneration(), p.GetGeneration())
	}
	if !bytes.Equal(n.GetPreviousSha384(), digest[:]) {
		return fmt.Errorf("%w: digest of the previous envelope", ErrSuccessor)
	}
	if n.GetInitEventId() != p.GetInitEventId() {
		return fmt.Errorf("%w: initialization event changed", ErrSuccessor)
	}
	if bytes.Equal(n.GetWriterToken(), p.GetWriterToken()) || n.GetEventId() == p.GetEventId() {
		return fmt.Errorf("%w: writer token or event reused", ErrSuccessor)
	}
	if m != margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS && !proto.Equal(n.GetClients(), p.GetClients()) {
		return fmt.Errorf("%w: %s changes the clients", ErrSuccessor, m)
	}

	// Decode allows the latest event on exactly one binding of a bind and on
	// none otherwise. Without that binding, the two sets must be the same.
	kept := slices.DeleteFunc(slices.Clone(n.GetBindings()), func(b *margitv1.AccountBinding) bool {
		return b.GetEventId() == n.GetEventId()
	})
	if !slices.EqualFunc(kept, p.GetBindings(), func(a, b *margitv1.AccountBinding) bool { return proto.Equal(a, b) }) {
		return fmt.Errorf("%w: %s changes existing bindings or adds others", ErrSuccessor, m)
	}
	return nil
}
