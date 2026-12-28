package register

import (
	"context"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Movement says whether the branches of a registered version have moved since its
// registration. It names no ref, commit or person, because its reader may know none
// of them. See docs/adr/0112-automatic-pull-request-versions.md.
type Movement struct {
	PullRequestID, VersionID string
	Source, Target           RefMovement
}

// RefMovement is the last update or deletion of a branch.
type RefMovement struct {
	// Moved is also true if the branch is back at the commit of the version.
	Moved bool

	// Seq is the sequence of that update or deletion, or of the commit that enabled
	// review if there has been none since.
	Seq uint64
}

// Movements returns the movement of each version in ids, in that order. m is as for
// Get, and all answers come from it. It runs no git.
//
// An empty ids gives ErrInvalid, because it names no repository or marker to check.
// If it can't answer for one version, it returns only an error, which is as for Get.
// An index that contradicts itself or m is an error too, and never looks like a
// branch that hasn't moved. The caller bounds ids.
func (r Registrar) Movements(ctx context.Context, repoID string, m *margitv1.Manifest, ids []ID) ([]Movement, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: no versions", ErrInvalid)
	}
	reads := r.WAL.ReviewReads()
	out := make([]Movement, len(ids))
	for i, id := range ids {
		got, err := r.GetWithReads(ctx, reads, repoID, m, id)
		if err != nil {
			return nil, err
		}
		if out[i], err = movementSince(ctx, reads, repoID, m, got); err != nil {
			return nil, err
		}
		out[i].PullRequestID, out[i].VersionID = id.PullRequestID, id.VersionID
	}
	return out, nil
}

// movementSince returns the movement of both branches since the registration of got,
// which came from m. It leaves the IDs empty, because got doesn't hold them.
func movementSince(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, got Registration) (Movement, error) {
	var out Movement
	var err error
	c := got.Comparison()
	if out.Source, err = movement(ctx, reads, repoID, m, got.PullRequest.GetSourceRef(), c.SourceOID, got.seq); err != nil {
		return Movement{}, fmt.Errorf("register: movement of the source branch: %w", err)
	}

	// An automatic version commits only if it names the last move of its source.
	if a := got.Automatic; a != nil && !out.Source.Moved && out.Source.Seq != a.GetSourceSeq() {
		return Movement{}, errors.New("register: the index has another last move of the source branch than its automatic version")
	}
	if out.Target, err = movement(ctx, reads, repoID, m, got.PullRequest.GetTargetRef(), c.TargetOID, got.seq); err != nil {
		return Movement{}, fmt.Errorf("register: movement of the target branch: %w", err)
	}
	return out, nil
}

// movement returns the movement of ref since the commit versionSeq, which registered
// a version with ref at oid.
func movement(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, ref []byte, oid string, versionSeq uint64) (RefMovement, error) { //nolint:revive // argument-limit: the arguments of Lookup with the values of the version.
	key, err := reviewindex.RefKey(ref)
	if err != nil {
		return RefMovement{}, err
	}
	rec, found, err := reads.Lookup(ctx, repoID, m, key)
	switch {
	case err != nil:
		return RefMovement{}, err
	case !found:
		return RefMovement{}, errors.New("the index has no record of the branch")
	case rec.Seq < 2:
		return RefMovement{}, errors.New("the index has the branch moving in the commit that created the repository")
	case rec.Seq == versionSeq:
		return RefMovement{}, errors.New("the index has the branch moving in the commit that registered the version")
	case rec.Seq < versionSeq && tip(m, ref) != oid:
		// A registration commits only with both branches at its commits.
		return RefMovement{}, errors.New("the branch is at another commit, and the index has no move")
	}
	return RefMovement{Moved: rec.Seq > versionSeq, Seq: rec.Seq}, nil
}
