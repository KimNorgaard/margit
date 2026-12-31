package policy

import (
	"context"
	"fmt"
	"slices"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SignerChecker checks the live trust behind verified commit signatures.
// One checker serves all pushes and merges on a storage pod (ADR 0134).
type SignerChecker struct {
	keys      *signerkeys.Repository
	directory *accounts.Repository
	formats   []string
	slots     chan struct{}
}

// NewSignerChecker allows only the configured SSH signature formats.
func NewSignerChecker(keys *signerkeys.Repository, directory *accounts.Repository, formats []string) *SignerChecker {
	return &SignerChecker{keys: keys, directory: directory, formats: slices.Clone(formats), slots: make(chan struct{}, 4)}
}

// SignerPins maps each selected branch in the ref policy to the account ID
// required for each permitted key fingerprint.
type SignerPins map[string]map[sshsig.Fingerprint]string

type signer struct {
	id, algorithm string
}

// Check requires every newly reachable commit to match a pin on its branch.
// pins covers exactly the moving branches with signer rules. The caller passes
// the complete verified batch and the deadline shared with verification.
func (c *SignerChecker) Check(ctx context.Context, pins SignerPins, batch []admission.CommitSignature) error {
	refusal := fmt.Errorf("%w: could not verify required SSH signatures", admission.ErrDenied)
	if _, ok := ctx.Deadline(); !ok || c == nil || c.keys == nil || c.directory == nil || len(pins) == 0 || ctx.Err() != nil {
		return refusal
	}
	seen := make(map[string]bool)
	want := make(map[sshsig.Fingerprint]signer)
	for _, s := range batch {
		fp := s.Key.Fingerprint
		id := pins[s.Ref][fp]
		if id == "" || s.OID == "" || s.Format == "" || !slices.Contains(c.formats, s.Format) {
			return refusal
		}
		who := signer{id, s.Key.Algorithm}
		if prev, ok := want[fp]; ok && prev != who {
			return refusal
		}
		want[fp], seen[s.Ref] = who, true
	}
	if len(seen) != len(pins) {
		return refusal
	}

	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return refusal
	}
	if !c.keys.Confirm(ctx, func(keys *margitv1.SignerKeys) bool {
		ids := registeredSigners(keys, want)
		if len(ids) != len(want) {
			return false
		}
		s, err := c.directory.Load(ctx)
		return err == nil && s.Directory().GetDirectoryId() == keys.GetDirectoryId() && s.AllActive(ids)
	}) {
		return refusal
	}
	return nil
}

func registeredSigners(keys *margitv1.SignerKeys, want map[sshsig.Fingerprint]signer) []string {
	// Registry validation guarantees unique fingerprints, so one pass
	// accounts for each key at most once, even during rotation.
	ids := make([]string, 0, len(want))
	for _, k := range keys.GetKeys() {
		owner, ok := want[sshsig.Fingerprint(k.GetFingerprint())]
		if ok && k.GetRemovedAt() == nil && owner.id == k.GetAccountId() && owner.algorithm == k.GetAlgorithm() {
			ids = append(ids, owner.id)
		}
	}
	return ids
}
