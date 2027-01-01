package policy

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var errSignatures = fmt.Errorf("%w: could not verify required SSH signatures", admission.ErrDenied)

// signedUpdates collects every signer rule for one attempt so that the
// branches share the limits on time, commits and bytes.
type signedUpdates struct {
	moves []*margitv1.RefUpdate
	pins  SignerPins
}

func (s *signedUpdates) add(u *margitv1.RefUpdate, rule *margitv1.RefPolicyRule) {
	if len(rule.GetRequiredSshSigners()) == 0 {
		return
	}
	if s.pins == nil {
		s.pins = make(SignerPins)
	}
	keys := make(map[sshsig.Fingerprint]string, len(rule.GetRequiredSshSigners()))
	for _, p := range rule.GetRequiredSshSigners() {
		keys[sshsig.Fingerprint(p.GetFingerprint())] = p.GetAccountId()
	}
	s.pins[string(rule.GetRef())] = keys
	s.moves = append(s.moves, u)
}

func (s *signedUpdates) check(ctx context.Context, checker *SignerChecker, git admission.GitChecks) error {
	if len(s.moves) == 0 {
		return nil
	}
	if git.Signatures == nil {
		return errSignatures
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	batch, err := git.Signatures(ctx, s.moves)
	if err != nil {
		return errSignatures
	}
	return checker.Check(ctx, s.pins, batch)
}

// SignerChecker checks the live trust behind verified commit and push signatures.
// One checker serves all pushes and merges on a storage pod (ADRs 0134 and 0139).
type SignerChecker struct {
	keys      *signerkeys.Repository
	directory *accounts.Repository
	formats   []string
	slots     chan struct{}
}

// NewSignerChecker uses formats for branch rules. Push certificates have
// their own format list and share the same slots for live trust reads.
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
	if len(pins) == 0 || !c.ready(ctx) {
		return errSignatures
	}
	seen := make(map[string]bool)
	want := make(map[sshsig.Fingerprint]signer)
	for _, s := range batch {
		fp := s.Key.Fingerprint
		id := pins[s.Ref][fp]
		if id == "" || s.OID == "" || s.Format == "" || !slices.Contains(c.formats, s.Format) {
			return errSignatures
		}
		who := signer{id, s.Key.Algorithm}
		if prev, ok := want[fp]; ok && prev != who {
			return errSignatures
		}
		want[fp], seen[s.Ref] = who, true
	}
	if len(seen) != len(pins) || !c.confirm(ctx, want) {
		return errSignatures
	}
	return nil
}

// Owns checks whether accountID is active and still owns the verified push
// signing key. The caller supplies the deadline shared with verification.
func (c *SignerChecker) Owns(ctx context.Context, accountID string, key sshsig.Key) bool {
	return c.ready(ctx) && c.confirm(ctx, map[sshsig.Fingerprint]signer{key.Fingerprint: {accountID, key.Algorithm}})
}

func (c *SignerChecker) ready(ctx context.Context) bool {
	_, bounded := ctx.Deadline()
	return bounded && c != nil && c.keys != nil && c.directory != nil && ctx.Err() == nil
}

func (c *SignerChecker) confirm(ctx context.Context, want map[sshsig.Fingerprint]signer) bool {
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return false
	}
	return c.keys.Confirm(ctx, func(keys *margitv1.SignerKeys) bool {
		ids := registeredSigners(keys, want)
		if len(ids) != len(want) {
			return false
		}
		s, err := c.directory.Load(ctx)
		return err == nil && s.Directory().GetDirectoryId() == keys.GetDirectoryId() && s.AllActive(ids)
	})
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
