package decide

import (
	"context"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ConfirmMerge commits the merge in r, which a person confirmed on the page of MergePage.
// access shares the Decider's Guard and WAL. The caller has compared the submitted form
// with the confirmation. See docs/adr/0092-browser-merge.md.
//
// Every attempt checks the forge client, the person and the deadline before it reads the
// registration and again before its commit. It compares the digest in the ticket with
// that of the registered values, and then makes every check of MergePage, also that the
// page can show the patch.
//
// The same confirmation returns its receipt, even if a rule would refuse the merge by
// now. The receipt can be that of a cancellation, so the caller must look at its outcome.
//
// r is copied before the first check, so a later change of its ticket or principal has no
// effect on any attempt.
//
// The refusals are those of MergePage.Refusal except ErrMergeEnded, and the other errors
// of the checks are those that MergePage returns. The rest are those of wal.Writer.Merge,
// but wal.ErrConflict comes only after the last retry. As for Merge, only a receipt ends
// the merge for the forge.
func (m Merger) ConfirmMerge(ctx context.Context, access BrowserAccess, r BrowserMerge) (got wal.ReviewReceipt, err error) {
	ctx, obs := m.Decider.start(ctx, opMerge)
	defer func() { m.Decider.record(obs, got, err) }()
	if err := m.ready(); err != nil {
		return wal.ReviewReceipt{}, err
	}
	if err := r.check(); err != nil {
		return wal.ReviewReceipt{}, err
	}

	// The checks call out between the attempts, and the ticket names what commits.
	r.Ticket = proto.CloneOf(r.Ticket)
	r.Principal.Groups, r.Principal.Scopes = slices.Clone(r.Principal.Groups), slices.Clone(r.Principal.Scopes)

	var by wal.Actor
	var b *margitv1.MergeBinding
	d, reads, repoID := m.Decider, m.Decider.WAL.ReviewReads(), r.Ticket.GetRepoId()
	authorize := samePerson(&by, func(ctx context.Context) (wal.Actor, error) { return r.authorize(ctx, access) })
	return d.decide(ctx, authorize, repoID, func(ctx context.Context, snap manifest.Snapshot) ([]string, error) {
		var err error
		if b, err = d.mergeBinding(ctx, snap, by, r, reads); err != nil {
			return nil, err
		}

		// If the merge has ended, the writer answers from the receipt.
		if ended, err := m.checkMerge(ctx, by, r, snap, b, reads); err != nil || ended {
			return nil, err
		}
		_, err = d.approvalPatch(ctx, repoID, snap, merged(b), b.GetMergeBase(), reviewindex.ErrMergeRefused)
		return nil, err
	}, func(snap manifest.Snapshot, _ []string) (wal.ReviewReceipt, error) {
		return d.WAL.Merge(ctx, by, r.Ticket.GetForgeClientId(), repoID, snap, b, reads)
	})
}
