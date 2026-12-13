// Package createrepo creates repositories.
// See docs/adr/0013-orgs-and-repositories.md.
package createrepo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrNoOrg means the organization doesn't exist.
	ErrNoOrg = errors.New("createrepo: organization doesn't exist")

	// ErrExists means the name is taken.
	ErrExists = errors.New("createrepo: repository exists")

	// ErrUnknownOutcome means the name claim was sent and its outcome is
	// unknown. Looking up the name tells the caller.
	ErrUnknownOutcome = errors.New("createrepo: outcome unknown")
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

var mainBranch = []byte("refs/heads/main")

// Create creates orgName/repoName with branch as its default branch, and
// returns its ID. A nil branch means refs/heads/main. It doesn't authorize the
// caller.
//
// The name claim is written last, so a name always resolves to a manifest.
// Any error before the claim leaves at most an unnamed repos/<id>/, which GC
// removes.
func Create(ctx context.Context, s store, w *wal.Writer, a wal.Actor, orgName, repoName string, branch []byte) (string, error) { //nolint:revive // argument-limit: ADR 0013 sets this signature, and ADR 0026 adds the actor.
	if err := errors.Join(names.CheckOrg(orgName), names.CheckRepo(repoName)); err != nil {
		return "", err
	}
	if branch == nil {
		branch = mainBranch
	}
	if err := refname.CheckBranch(branch); err != nil {
		return "", fmt.Errorf("createrepo: %w", err)
	}
	if _, err := org.Read(ctx, s, orgName); errors.Is(err, objectstore.ErrNotFound) {
		return "", fmt.Errorf("%w: %s", ErrNoOrg, orgName)
	} else if err != nil {
		return "", fmt.Errorf("createrepo: %w", err)
	}

	// The claim below decides, and this read saves the writes when the name is
	// taken.
	switch _, err := names.Read(ctx, s, orgName, repoName); {
	case err == nil:
		return "", fmt.Errorf("%w: %s/%s", ErrExists, orgName, repoName)
	case !errors.Is(err, objectstore.ErrNotFound):
		return "", fmt.Errorf("createrepo: %w", err)
	}

	start := w.Now()
	id := ulid.New(time.Now())
	if _, err := w.Create(ctx, a, id, orgName, repoName, branch); err != nil {
		// No claim was sent, so the repository can't become visible, and an
		// unknown outcome of these writes is a definite failure.
		if errors.Is(err, wal.ErrUnknownOutcome) || errors.Is(err, objectstore.ErrUnknownOutcome) {
			return "", fmt.Errorf("createrepo: %s/%s: %v", orgName, repoName, err) //nolint:errorlint // Callers must not see an unknown outcome.
		}
		return "", fmt.Errorf("createrepo: %s/%s: %w", orgName, repoName, err)
	}

	token := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(token)
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, WriterToken: token, RepoId: id})
	if err != nil {
		return "", err
	}
	// The claim is the commit point, and GC may already have judged an
	// unnamed repository older than MaxCommitDelay. The deadline ends at the
	// bound, so no send or resend goes out after it. now is read before the
	// writer's clock, so a stall between the two readings only shortens the
	// deadline.
	now := time.Now()
	left := wal.MaxCommitDelay - wal.Elapsed(start, w.Now())
	if left <= 0 {
		return "", fmt.Errorf("createrepo: %s/%s: %w", orgName, repoName, wal.ErrCommitDelay)
	}
	ctx, cancel := context.WithDeadline(ctx, now.Add(min(wal.CommitTimeout, left)))
	defer cancel()
	err = createonly.Put(ctx, s, names.Key(orgName, repoName), b, func(stored []byte) (bool, error) {
		c, err := names.Decode(stored)
		return c.GetRepoId() == id, err
	})
	switch {
	case errors.Is(err, createonly.ErrExists):
		return "", fmt.Errorf("%w: %s/%s", ErrExists, orgName, repoName)
	case errors.Is(err, createonly.ErrUnknownOutcome):
		return "", fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
	case err != nil:
		return "", fmt.Errorf("createrepo: %s/%s: %w", orgName, repoName, err)
	}
	return id, nil
}
