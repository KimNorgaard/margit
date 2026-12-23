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

// ErrRecovery means a valid directory doesn't start an epoch that continues its
// parent.
var ErrRecovery = errors.New("accounts: not a recovery of the parent epoch")

// VerifyRecoveryFromV1 verifies parent, a version 1 directory, and next, the
// first generation of the version 2 epoch that continues it. It returns the
// directory of next, or ErrRecovery unless next links to parent and preserves
// its identity, clients, bindings and state records. It returns ErrFull if the
// bindings of parent don't fit in version 2.
//
// The caller fences every writer, gets parent from ReconcileFenced and compares
// it with independently retained evidence first, as ADR 0079 requires. v must
// trust the keys of both directories now.
//
// Success doesn't show that parent is the last generation of its epoch, or that
// next was published. The audit intents aren't checked. Only parent is compared,
// so an epoch, writer token or event ID reused from an older generation can go
// unnoticed.
func VerifyRecoveryFromV1(ctx context.Context, v Verifier, parent, next Signed) (*margitv1.AccountDirectory, error) {
	return verifyRecoveryVersion(ctx, v, parent, next, SchemaVersion)
}

// VerifyRecoveryFromV2 is VerifyRecoveryFromV1 for a version 2 parent.
func VerifyRecoveryFromV2(ctx context.Context, v Verifier, parent, next Signed) (*margitv1.AccountDirectory, error) {
	return verifyRecoveryVersion(ctx, v, parent, next, schemaVersion2)
}

func verifyRecoveryVersion(ctx context.Context, v Verifier, parent, next Signed, parentVersion uint32) (*margitv1.AccountDirectory, error) {
	p, err := decodeVersion(ctx, v, parent.Config, parent.Envelope, parentVersion)
	if err != nil {
		return nil, fmt.Errorf("parent generation: %w", err)
	}

	// Checked before next, so a next that dropped bindings to fit doesn't hide
	// that the parent can't move to version 2.
	if err := CheckStateCapacity(p.GetBindings()); err != nil {
		return nil, fmt.Errorf("parent generation: %w", err)
	}
	n, err := decodeVersion(ctx, v, next.Config, next.Envelope, schemaVersion2)
	if err != nil {
		return nil, fmt.Errorf("recovered generation: %w", err)
	}
	if err := checkRecovery(p, n, sha512.Sum384(parent.Envelope)); err != nil {
		return nil, err
	}
	return n, nil
}

// checkRecovery compares two decoded directories. digest is the SHA-384 of the
// whole envelope of p.
func checkRecovery(p, n *margitv1.AccountDirectory, digest [sha512.Size384]byte) error {
	// Only a recovery has a parent, so this refuses every other mutation. The
	// decoder checked that n has another epoch than its parent and the generation
	// after it.
	link := &margitv1.AccountEpochParent{Epoch: p.GetEpoch(), Generation: p.GetGeneration(), Sha384: digest[:]}
	if !proto.Equal(n.GetParent(), link) {
		return fmt.Errorf("%w: %s doesn't link to generation %d of epoch %s", ErrRecovery, n.GetMutation(), p.GetGeneration(), p.GetEpoch())
	}

	// Set if p started its own epoch by recovery.
	if n.GetEpoch() == p.GetParent().GetEpoch() {
		return fmt.Errorf("%w: epoch %s reused", ErrRecovery, n.GetEpoch())
	}
	if n.GetDirectoryId() != p.GetDirectoryId() || n.GetInitEventId() != p.GetInitEventId() || n.GetIssuer() != p.GetIssuer() {
		return fmt.Errorf("%w: directory ID, initialization event or issuer changed", ErrRecovery)
	}
	if !proto.Equal(n.GetClients(), p.GetClients()) {
		return fmt.Errorf("%w: clients changed", ErrRecovery)
	}
	if bytes.Equal(n.GetWriterToken(), p.GetWriterToken()) || n.GetEventId() == p.GetEventId() {
		return fmt.Errorf("%w: writer token or event reused", ErrRecovery)
	}
	if !slices.EqualFunc(n.GetBindings(), p.GetBindings(), func(a, b *margitv1.AccountBinding) bool { return proto.Equal(a, b) }) {
		return fmt.Errorf("%w: bindings changed", ErrRecovery)
	}

	// A version 1 parent has no state records, so n can't have any either.
	if !slices.EqualFunc(n.GetStates(), p.GetStates(), func(a, b *margitv1.AccountState) bool { return proto.Equal(a, b) }) {
		return fmt.Errorf("%w: state records changed", ErrRecovery)
	}
	return nil
}
