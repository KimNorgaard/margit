package decide

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

// ErrOtherForge means that Forge.Authorize returned another client than the request
// started with.
var ErrOtherForge = errors.New("decide: authorization returned another forge client")

// Forge is the forge client that sends a merge or its cancellation.
type Forge struct {
	// ClientID comes from the forge credential.
	ClientID string

	// Authorize checks the forge credential again, and that the client may act on the
	// repository. It returns whose credential it is, which must equal ClientID. It is
	// called as often as Caller.Authorize, and an error ends the request too.
	Authorize func(ctx context.Context) (string, error)
}

func (f Forge) check() error {
	if f.ClientID == "" || f.Authorize == nil {
		return errors.New("decide: nothing authorizes the forge client")
	}
	return nil
}

func (f Forge) authorize(ctx context.Context) error {
	id, err := f.Authorize(ctx)
	if err != nil {
		return fmt.Errorf("decide: authorize the forge client: %w", err)
	}
	if id != f.ClientID {
		return ErrOtherForge
	}
	return nil
}

// Merger commits merges.
type Merger struct {
	Decider Decider
	Admit   admission.Admitter
	Refs    admission.RefChecker

	// CountApprovals returns how many approvals count by the state of the accounts,
	// as accounts.CredentialChecker.CountApprovals does.
	CountApprovals func(ctx context.Context, review reviewindex.MergeReview) (int, error)
}

// MergeRequest is a merge that a person sends through a forge.
type MergeRequest struct {
	By Caller

	// Principal is who authentication found for By, and only admission reads it.
	Principal authn.Principal
	Forge     Forge

	// Org, Repo and RepoID are the repository in the request's path.
	Org, Repo, RepoID string

	// OrgID is the permanent ID of Org from storage's own records, or empty if the
	// caller doesn't know it. Only admission reads it.
	OrgID string

	// Binding is what the forge asked for, with its digest.
	Binding *margitv1.MergeBinding
}

// Merge commits the fast-forward merge in r for a person with Write and a forge client
// that may act on the repository.
//
// The same request returns its receipt, even if a branch has moved or an approval is
// withdrawn since. The receipt can be that of a cancellation, so the caller must look
// at its outcome. A binding that is malformed or doesn't fit the request gives
// ErrInvalid. A merge that a rule doesn't allow gives reviewindex.ErrMergeRefused, or
// admission.ErrDenied from admission and the ref policy. The other outcomes are those
// of wal.Writer.Merge, but wal.ErrConflict comes only after the last retry.
//
// Only a receipt ends the merge for the forge. After any error, another send of the
// same merge can still commit.
func (m Merger) Merge(ctx context.Context, r MergeRequest) (got wal.ReviewReceipt, err error) {
	ctx, obs := m.Decider.start(ctx, opMerge)
	defer func() { m.Decider.record(obs, got, err) }()
	if err := m.ready(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if err := r.By.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if err := r.Forge.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if r.Principal.Subject != r.By.Actor.Subject || r.Principal.TokenID != r.By.Actor.TokenID {
		return wal.ReviewReceipt{}, ErrOtherCaller
	}
	if err := CheckBinding(r.Binding, r.Forge.ClientID, r.RepoID); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if r.Binding.GetActorAccountId() != r.By.Actor.AccountID || r.Binding.GetActorSubject() != r.By.Actor.Subject {
		return wal.ReviewReceipt{}, fmt.Errorf("%w: the merge is for another person", ErrInvalid)
	}

	// Authorize can change the caller's message after a check. The check bounds its
	// size, so the copy comes after it.
	r.Binding = proto.CloneOf(r.Binding)

	d, reads := m.Decider, m.Decider.WAL.ReviewReads()
	authorize := func(ctx context.Context) error {
		if err := r.By.authorize(ctx, authz.Write); err != nil {
			return err
		}
		return r.Forge.authorize(ctx)
	}
	return d.decide(ctx, authorize, r.RepoID, func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		return nil, m.check(ctx, r, snap, reads)
	}, func(snap manifest.Snapshot, _ []string) (wal.ReviewReceipt, error) {
		return d.WAL.Merge(ctx, r.By.Actor, r.Forge.ClientID, r.RepoID, snap, r.Binding, reads)
	})
}

func (m Merger) ready() error {
	if m.Admit == nil || m.Refs == nil || m.CountApprovals == nil {
		return errors.New("decide: a check of merges is missing")
	}
	return nil
}

// check makes the checks of a merge on snap that wal.Writer.Merge leaves to its caller.
// If the index has a receipt for the merge, only those before the lookup apply, and the
// writer answers from it.
func (m Merger) check(ctx context.Context, r MergeRequest, snap manifest.Snapshot, reads *wal.ReviewReads) error {
	key, err := reviewindex.ForgeOperationKey(r.Binding.GetForgeClientId(), r.Binding.GetOperationId())
	if err != nil {
		return err
	}
	if found, err := m.Decider.hasReceipt(ctx, r.RepoID, r.Binding.GetMarker(), snap.Manifest, key, reads); err != nil || found {
		return err
	}
	return m.checkRules(ctx, r, snap, reads)
}

// checkRules is check for a merge without a receipt. Of r.By it reads only the account,
// which admission gets.
func (m Merger) checkRules(ctx context.Context, r MergeRequest, snap manifest.Snapshot, reads *wal.ReviewReads) error {
	d, b := m.Decider, r.Binding

	// The writer commits the update in b, so admission and the policy each get a copy
	// that they can change without changing what the other judges or what commits.
	update := func() *margitv1.RefUpdate {
		return &margitv1.RefUpdate{Ref: bytes.Clone(b.GetTargetRef()), OldOid: b.GetTargetOid(), NewOid: b.GetSourceOid()}
	}
	if err := push.Admit(ctx, push.Request{
		Admit: m.Admit, Principal: r.Principal, AccountID: r.By.Actor.AccountID,
		Org: r.Org, Repo: r.Repo, OrgID: r.OrgID, RepoID: r.RepoID, Snapshot: snap,
	}, []*margitv1.RefUpdate{update()}); err != nil {
		return fmt.Errorf("decide: %w", err)
	}

	// Git must not run on commits that the repository may lack.
	c := merged(b)
	if err := checkTips(snap.Manifest, c, reviewindex.ErrMergeRefused); err != nil {
		return err
	}
	tree := reviewindex.Tree{RepoID: r.RepoID, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: snap.Manifest.GetReview()}
	succeeded := func(ctx context.Context, oid string, c *margitv1.RequiredCheck) (bool, error) {
		key, err := reviewindex.CheckResultKey(oid, c.GetContext(), c.GetReporter())
		if err != nil {
			return false, err
		}

		// Not reads.Lookup, because its extra room is for the nodes that the commit
		// changes.
		rec, found, err := reviewindex.Lookup(ctx, reads, tree, key)
		if err != nil || !found {
			return false, err
		}
		result, err := reviewindex.DecodeCheckResult(rec)
		if err != nil {
			return false, err
		}
		return result.GetState() == margitv1.CheckState_CHECK_STATE_SUCCESS, nil
	}
	approvals := func(ctx context.Context) (int, error) {
		commits, err := d.listProposed(ctx, r.RepoID, snap, c, reviewindex.ErrMergeRefused)
		if err != nil {
			return 0, err
		}
		review, err := reviewindex.EvaluateMerge(ctx, reads, tree, b, commits)
		if err != nil {
			return 0, err
		}
		return m.CountApprovals(ctx, review)
	}
	if err := m.Refs.CheckMerge(ctx, snap.Manifest.GetRefPolicy(), update(), d.gitChecks(r.RepoID, snap), succeeded, approvals); err != nil {
		return fmt.Errorf("decide: %w", err)
	}
	return nil
}

func (d Decider) gitChecks(repoID string, snap manifest.Snapshot) admission.GitChecks {
	isAncestor := func(ctx context.Context, old, next string) (ok bool, err error) {
		err = d.withGit(ctx, repoID, snap, func(ctx context.Context, gitDir string, _ *margitv1.Manifest) error {
			var err error
			ok, err = push.Ancestry(d.Git, gitDir, nil)(ctx, old, next)
			return err
		})
		return ok, err
	}
	signatures := func(ctx context.Context, moves []*margitv1.RefUpdate) (batch []admission.CommitSignature, err error) {
		err = d.withGit(ctx, repoID, snap, func(ctx context.Context, gitDir string, cached *margitv1.Manifest) error {
			// A newer cache may have repacked the same commits. Check the
			// packs held under the lock, keeping the reviewed ref update.
			req := push.Request{Git: d.Git, GitDir: gitDir, Snapshot: manifest.Snapshot{Manifest: cached}}
			var err error
			batch, err = push.CommitSignatures(ctx, req, moves)
			return err
		})
		return batch, err
	}
	return admission.GitChecks{IsAncestor: isAncestor, Signatures: signatures}
}

// CancelMerge cancels the merge that b describes, for the forge client alone. No person
// takes part, and the one in b is only the forge's claim. requestID is the ULID of the
// HTTP request. See docs/adr/0101-forge-cancellation-actor.md.
//
// It returns the receipt, whose outcome says whether the merge was canceled or had
// committed first. It doesn't check that storage would allow the merge, or ever got it.
// The errors are as for Merge, and none holds a value of b or the client ID. An error
// of f.Authorize is wrapped as it is.
func (d Decider) CancelMerge(ctx context.Context, f Forge, requestID, repoID string, b *margitv1.MergeBinding) (got wal.ReviewReceipt, err error) {
	ctx, obs := d.start(ctx, opMergeCancellation)
	defer func() { d.record(obs, got, err) }()
	if err := f.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if err := CheckBinding(b, f.ClientID, repoID); err != nil {
		return wal.ReviewReceipt{}, err
	}

	// As in Merge, the check bounds the size of the copy.
	b = proto.CloneOf(b)
	reads := d.WAL.ReviewReads()
	return d.decide(ctx, f.authorize, repoID, func(context.Context, manifest.Snapshot) ([]string, error) {
		return nil, nil
	}, func(snap manifest.Snapshot, _ []string) (wal.ReviewReceipt, error) {
		return d.WAL.CancelMergeWithReads(ctx, f.ClientID, requestID, repoID, snap, b, reads)
	})
}

// CheckBinding returns nil only if b is a valid binding of clientID for repoID with the
// digest of its values. Otherwise it returns ErrInvalid or ErrOtherRepository, and
// neither holds a value of b. The writer checks this too, but not before the caller's own
// lookup of the receipt.
func CheckBinding(b *margitv1.MergeBinding, clientID, repoID string) error {
	if _, err := reviewindex.EncodeMergeBinding(b); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	switch {
	case b.GetRepoId() != repoID:
		return ErrOtherRepository
	case b.GetForgeClientId() != clientID:
		return fmt.Errorf("%w: the merge is of another forge client", ErrInvalid)
	case !bytes.Equal(b.GetRequestDigest(), reviewdigest.Merge(b)):
		return fmt.Errorf("%w: the digest isn't that of the values", ErrInvalid)
	}
	return nil
}
