package register

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrSourceSeqAhead means that the manifest has no move of the source branch as
	// late as the one that the request names. It isn't final, because a newer manifest
	// can have it.
	ErrSourceSeqAhead = errors.New("register: the source branch has no move that late")

	// ErrSuperseded means that the move that the request names isn't the last one of the
	// source branch, isn't later than the previous version, or already has an automatic
	// version. It is final, because sequences only grow.
	ErrSuperseded = errors.New("register: the source move is superseded")
)

// AutomaticRequest is a forge client's request for a version of its own. See
// docs/adr/0112-automatic-pull-request-versions.md.
type AutomaticRequest struct {
	// ClientID comes from authentication, never from the request's body.
	ClientID string

	// ID names the new version.
	ID

	PreviousVersionID string

	// SourceSeq is the last move of the source branch that the client observed.
	SourceSeq uint64
}

// AutomaticDecision is what the index says about an AutomaticRequest that it doesn't
// refuse.
type AutomaticDecision struct {
	// Registered is true if the same client already registered the same request.
	Registered bool

	// Comparison holds the registered commits if Registered is true. Otherwise it holds
	// the current tips, which git has yet to compare, and MergeBase is empty.
	Comparison Comparison
}

// Automatic registers the version that req asks for, and returns its commits. The caller
// has checked the credential of req.ClientID and its permission for repoID, the ID of the
// repository in the request's path. requestID is the ULID of the HTTP request.
//
// If the same client already registered req, it returns the commits of that version and
// writes nothing, even if a branch has moved since. The refusals are those of
// CheckAutomatic. It also gives ErrRefused if the tips have no merge base or the version
// is over a limit.
//
// It makes one attempt. After wal.ErrConflict or wal.ErrManifestTooLarge this call
// registered nothing, but another call for the same request still can. After
// wal.ErrUnknownOutcome the version can exist or still appear. The same request can be
// sent again after all three, and is then checked against the newer manifest. Any other
// error decides nothing and can name a commit, so it is for the log only.
func (r Registrar) Automatic(ctx context.Context, requestID, repoID string, req AutomaticRequest) (Comparison, error) {
	// The server makes the request ID, so a malformed one isn't ErrInvalid.
	if !ulid.Valid(requestID) {
		return Comparison{}, errors.New("register: the request ID isn't a ULID")
	}
	if err := req.check(); err != nil {
		return Comparison{}, err
	}
	if err := checkRepository(repoID, req.ID); err != nil {
		return Comparison{}, err
	}

	pctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	snap, err := r.Guard.Read(pctx, repoID)
	if err != nil {
		return Comparison{}, err
	}
	reads := r.WAL.ReviewReads()
	d, err := r.eligibleAutomatic(pctx, reads, repoID, snap, req)
	if err != nil || d.Registered {
		return d.Comparison, err
	}
	if err := checkPrepared(pctx); err != nil {
		return Comparison{}, err
	}

	// The commit has a deadline of its own.
	c := d.Comparison
	_, err = r.WAL.RegisterAutomaticVersion(ctx, req.ClientID, requestID, repoID, snap, &margitv1.RegisterAutomaticVersion{
		PullRequestId: req.PullRequestID, VersionId: req.VersionID,
		Version: &margitv1.ReviewAutomaticVersion{
			ForgeClientId: req.ClientID, PreviousVersionId: req.PreviousVersionID, SourceSeq: req.SourceSeq,
			SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
		},
	}, reads)
	if err != nil {
		return Comparison{}, err
	}
	return c, nil
}

// CheckAutomatic decides what m says about req. m is as for Get, and the whole answer
// comes from it. It writes nothing and runs no git, so a request that isn't registered
// still needs the checks of eligibleAutomatic, and all of it again for each newer
// manifest. reads are as for GetWithReads.
//
// The first of these that applies is the answer.
//
//   - The registered version, if req is registered, even if a branch has moved since.
//   - ErrMismatch if the version ID is otherwise in use, or ErrNotRegistered if the pull
//     request or the previous version isn't registered.
//   - ErrSourceSeqAhead.
//   - ErrSuperseded.
//   - ErrRefused if a branch is gone.
//   - The current tips.
//
// A malformed value gives ErrInvalid and another repository ErrRefused, both before any
// read. Any other error means that nothing was decided, also if the index contradicts
// itself or m. No error names a ref, commit, person or client.
func (r Registrar) CheckAutomatic(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, req AutomaticRequest) (AutomaticDecision, error) {
	if err := req.check(); err != nil {
		return AutomaticDecision{}, err
	}
	if err := checkRepository(repoID, req.ID); err != nil {
		return AutomaticDecision{}, err
	}
	got, err := r.lookUp(ctx, reads, repoID, m, req.ID)
	if err != nil {
		return AutomaticDecision{}, err
	}
	registered, err := req.match(got)
	if err != nil {
		return AutomaticDecision{}, err
	}
	previous, err := r.previous(ctx, reads, repoID, m, req, registered)
	if err != nil {
		return AutomaticDecision{}, err
	}
	moved, err := movementSince(ctx, reads, repoID, m, previous)
	if err != nil {
		return AutomaticDecision{}, err
	}
	last, err := lastSourceMove(ctx, reads, repoID, m, req.PullRequestID)
	if err != nil {
		return AutomaticDecision{}, err
	}
	if err := last.check(previous, moved); err != nil {
		return AutomaticDecision{}, err
	}
	tips := Comparison{SourceOID: tip(m, got.PullRequest.GetSourceRef()), TargetOID: tip(m, got.PullRequest.GetTargetRef())}
	if err := last.checkTips(tips, moved); err != nil {
		return AutomaticDecision{}, err
	}

	// Every automatic version follows the first version or a later one, so its move is
	// later than the first version.
	if req.PreviousVersionID == got.PullRequest.GetFirstVersionId() && last.seq != 0 && last.sourceSeq < previous.seq {
		return AutomaticDecision{}, errors.New("register: the index has an automatic version for a move from before the pull request")
	}

	if registered {
		if _, err := movementSince(ctx, reads, repoID, m, got); err != nil {
			return AutomaticDecision{}, err
		}
		if err := last.check(got, moved); err != nil {
			return AutomaticDecision{}, err
		}
		if req.SourceSeq <= previous.seq {
			return AutomaticDecision{}, errors.New("register: the index has an automatic version for a move from before its previous version")
		}
		return AutomaticDecision{Registered: true, Comparison: got.Comparison()}, nil
	}

	switch {
	case req.SourceSeq > moved.Source.Seq:
		return AutomaticDecision{}, ErrSourceSeqAhead

	// Past the first of these, the request names the last move, so Moved compares it with
	// the previous version.
	case req.SourceSeq < moved.Source.Seq, !moved.Source.Moved, req.SourceSeq == last.sourceSeq:
		return AutomaticDecision{}, ErrSuperseded
	}
	if tips.SourceOID == "" || tips.TargetOID == "" {
		return AutomaticDecision{}, refused("a branch of the pull request is gone")
	}
	return AutomaticDecision{Comparison: tips}, nil
}

// eligibleAutomatic is CheckAutomatic on the manifest of snap, followed by the merge base
// of the current tips and the limits of a version. The Comparison is then complete. It
// writes nothing, and runs git only if CheckAutomatic returns the current tips.
//
// It also gives ErrRefused if the tips have no merge base or the version is over a limit.
// Any other error of these checks means that nothing was decided, and can name a commit,
// so it is for the log only. Git can walk the whole history of the target branch, so the
// caller sets a deadline on ctx.
func (r Registrar) eligibleAutomatic(ctx context.Context, reads *wal.ReviewReads, repoID string, snap manifest.Snapshot, req AutomaticRequest) (AutomaticDecision, error) {
	d, err := r.CheckAutomatic(ctx, reads, repoID, snap.Manifest, req)
	if err != nil || d.Registered {
		return d, err
	}
	mergeBase, commits, err := r.compare(ctx, repoID, snap, d.Comparison.SourceOID, d.Comparison.TargetOID)
	if err != nil {
		return AutomaticDecision{}, err
	}
	if mergeBase == "" {
		return AutomaticDecision{}, refused("the branches have no merge base")
	}
	if err := checkIntroducers(ctx, reads, repoID, snap.Manifest, commits); err != nil {
		return AutomaticDecision{}, err
	}
	d.Comparison.MergeBase = mergeBase
	return d, nil
}

// check returns ErrInvalid unless a record can hold the values of q.
func (q AutomaticRequest) check() error {
	_, versionErr := reviewindex.VersionKey(q.PullRequestID, q.VersionID)
	_, previousErr := reviewindex.VersionKey(q.PullRequestID, q.PreviousVersionID)
	switch err := cmp.Or(versionErr, previousErr); {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	case !reviewindex.ValidClientID(q.ClientID):
		return fmt.Errorf("%w: forge client ID", ErrInvalid)
	case q.PreviousVersionID == q.VersionID:
		return fmt.Errorf("%w: the version follows itself", ErrInvalid)

	// Sequence 1 always creates the repository and moves no branch.
	case q.SourceSeq < 2:
		return fmt.Errorf("%w: source sequence", ErrInvalid)
	}
	return nil
}

// match compares q with got, what lookUp found under its IDs, and returns whether got
// is the version that q registered.
func (q AutomaticRequest) match(got Registration) (registered bool, err error) {
	a := got.Automatic
	switch {
	case got.PullRequest == nil:
		return false, ErrNotRegistered
	case a != nil && a.GetSourceSeq() < minSourceSeq:
		return false, errEarlyMove
	case a != nil && a.GetForgeClientId() == q.ClientID && a.GetPreviousVersionId() == q.PreviousVersionID && a.GetSourceSeq() == q.SourceSeq:
		return true, nil
	case a != nil, got.Version != nil:
		return false, ErrMismatch
	case got.PullRequest.GetFirstVersionId() == q.VersionID:
		return false, errNoFirstVersion
	}
	return false, nil
}

// previous returns the version that q follows. If the index must hold it, a missing one
// is damage and not ErrNotRegistered. So is one that follows the version of q, which it
// can do only if that version was registered before it.
func (r Registrar) previous(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, q AutomaticRequest, registered bool) (Registration, error) { //nolint:revive // argument-limit: as GetWithReads, with what match found.
	id := q.ID
	id.VersionID = q.PreviousVersionID
	got, err := r.lookUp(ctx, reads, repoID, m, id)
	switch {
	case err != nil:
		return Registration{}, err
	case got.Automatic.GetPreviousVersionId() == q.VersionID:
		return Registration{}, errors.New("register: the index holds an automatic version that follows the requested one")
	case got.Automatic != nil && got.Automatic.GetSourceSeq() < minSourceSeq:
		return Registration{}, errEarlyMove
	case got.Version != nil || got.Automatic != nil:
		return got, nil
	case registered:
		return Registration{}, errors.New("register: the index holds an automatic version without its previous version")
	case got.PullRequest.GetFirstVersionId() == id.VersionID:
		return Registration{}, errNoFirstVersion
	}
	return Registration{}, ErrNotRegistered
}

// minSourceSeq is the lowest sequence of a source move that can have an automatic
// version. The creation of the repository, a push of the branches, the commit that
// enabled review and the first version all come before it.
const minSourceSeq = 5

// errEarlyMove means that the index is damaged, because an automatic version or the
// source move record names a move before minSourceSeq.
var errEarlyMove = errors.New("register: the index has an automatic version for a move from before any pull request")

// sourceMove is the last source move of a pull request with an automatic version, which
// the commit seq registered. Both are 0 if it has none.
type sourceMove struct {
	sourceSeq, seq uint64
}

func lastSourceMove(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, pullRequestID string) (sourceMove, error) {
	// The index of an older manifest can't hold one, and Lookup refuses the key.
	if m.GetSchemaVersion() < 5 {
		return sourceMove{}, nil
	}
	key, err := reviewindex.SourceMoveKey(pullRequestID)
	if err != nil {
		return sourceMove{}, err
	}
	rec, found, err := reads.Lookup(ctx, repoID, m, key)
	if err != nil {
		return sourceMove{}, fmt.Errorf("register: look up the source move: %w", err)
	}
	if !found {
		return sourceMove{}, nil
	}
	v, err := reviewindex.DecodeSourceMove(rec)
	if err != nil {
		return sourceMove{}, fmt.Errorf("register: look up the source move: %w", err)
	}
	return sourceMove{sourceSeq: v.GetSourceSeq(), seq: rec.Seq}, nil
}

// check returns an error if s contradicts got, a version of the same pull request, or
// moved, the movement of its branches.
func (s sourceMove) check(got Registration, moved Movement) error {
	if s.seq != 0 && s.sourceSeq < minSourceSeq {
		return errEarlyMove
	}

	// The commit seq moved no branch, and named the last source move before it.
	if s.seq == moved.Target.Seq {
		return errors.New("register: the index has the target branch moving in the commit that registered an automatic version")
	}
	if last := moved.Source.Seq; s.seq == last || s.seq > last && s.sourceSeq != last {
		return errors.New("register: the index has an automatic version for a move that the source branch didn't make")
	}

	// A person's registration moved no branch and is no automatic version. It can fall
	// between the two sequences, because an automatic version can follow an older one.
	// CheckAutomatic refuses that for the first version, which has no older one.
	if got.Automatic == nil && (s.sourceSeq == got.seq || s.seq == got.seq) {
		return errors.New("register: the index has the last source move in the commit that registered a person's version")
	}

	// The record is that of got or of a later version. got named the last move before its
	// own commit, which moved no branch, so a later version names a move after that commit.
	if a := got.Automatic; a != nil && s.sourceSeq <= got.seq && s != (sourceMove{sourceSeq: a.GetSourceSeq(), seq: got.seq}) {
		return errors.New("register: the index has another last source move than its automatic version")
	}
	return nil
}

// checkTips returns an error if s was registered while a branch was gone. tips are the
// current ones, and a branch that hasn't moved since the commit seq had the same one then.
func (s sourceMove) checkTips(tips Comparison, moved Movement) error {
	if tips.SourceOID == "" && s.seq > moved.Source.Seq || tips.TargetOID == "" && s.seq > moved.Target.Seq {
		return errors.New("register: the index has an automatic version from when a branch was gone")
	}
	return nil
}
