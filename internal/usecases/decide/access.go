package decide

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrNoAccess means that the repository is missing, has another ID or isn't open to
// the person. The error doesn't say which, and neither may the answer.
var ErrNoAccess = errors.New("decide: no such repository, or no access to it")

// ErrAccountRefused means that the person's account is suspended, or that their
// sign-in is older than its cutoff. It wraps authn.ErrUnauthenticated, which alone
// means a revoked or expired credential. The callback answers the two differently, so
// test for this one first.
var ErrAccountRefused = fmt.Errorf("decide: refused by the account: %w", authn.ErrUnauthenticated)

// BrowserVersion is the pull request version that a person signs in to approve or merge.
// The caller has checked the form of the names.
type BrowserVersion struct {
	Org, Repo                              string
	RepositoryID, PullRequestID, VersionID string
}

// BrowserAccess checks who may approve in the browser. LatestWithdrawal is for the
// callback of the sign-in, before a credential exists, and Check for every use of the
// confirmation after that. CheckSignIn is for the callback of a sign-in for a merge.
// Every field is required. See docs/adr/0091-browser-approval.md and
// docs/adr/0109-review-grant-event.md.
type BrowserAccess struct {
	// Revoked is token.RevocationCache.Revoked. It gets only an ID and a subject.
	Revoked func(ctx context.Context, t *margitv1.AccessToken) (bool, error)

	// RevokedBefore is token.RevocationCache.SubjectBefore.
	RevokedBefore func(ctx context.Context, subject string) (time.Time, bool, error)

	// Accepts is accounts.CredentialChecker.Accepts.
	Accepts func(ctx context.Context, subject string, issued time.Time) (accountID string, accepted bool, err error)

	Names *names.Cache
	Guard *wal.Guard
	WAL   *wal.Writer
	Authz authz.Authorizer

	// Lifetime is token.ConfirmationLifetime. Check refuses every confirmation if it
	// isn't positive.
	Lifetime time.Duration
	Now      func() time.Time
}

// Check returns who p is and the manifest that their access was checked against. p
// holds the subject, token ID and scope of a confirmation that token.OpenConfirmation
// accepted. Check keeps no answer, so every request and every Caller.Authorize calls it
// again, before anything reads a registration or a diff.
//
// A confirmation that has expired since or is revoked gives authn.ErrUnauthenticated,
// one that its account refuses ErrAccountRefused, and a person without an account
// ErrNoAccount. ErrNoAccess covers the repository and all three actions. Any other error
// means that nothing was decided, and it denies access too.
func (b BrowserAccess) Check(ctx context.Context, p authn.Principal, v BrowserVersion) (wal.Actor, manifest.Snapshot, error) {
	if !ulid.Valid(p.TokenID) {
		return wal.Actor{}, manifest.Snapshot{}, ErrNoIssueTime
	}
	issued := ulid.Time(p.TokenID)

	// The issuing pod's clock can be ahead, so the comparison alone would let a
	// confirmation through without a lifetime.
	if b.Lifetime <= 0 || !b.Now().Before(issued.Add(b.Lifetime)) {
		return wal.Actor{}, manifest.Snapshot{}, refused(authn.ErrUnauthenticated, p, "is expired")
	}
	revoked, err := b.Revoked(ctx, &margitv1.AccessToken{Id: p.TokenID, Subject: p.Subject})
	if err != nil {
		return wal.Actor{}, manifest.Snapshot{}, fmt.Errorf("decide: check revocations: %w", err)
	}
	if revoked {
		return wal.Actor{}, manifest.Snapshot{}, refused(authn.ErrUnauthenticated, p, "is revoked")
	}
	accountID, snap, err := b.access(ctx, p, issued, v)
	if err != nil {
		return wal.Actor{}, manifest.Snapshot{}, err
	}
	return wal.Actor{Subject: p.Subject, TokenID: p.TokenID, RequestID: requestid.FromContext(ctx), AccountID: accountID}, snap, nil
}

// LatestWithdrawal is the access check of the callback. The callback calls it after
// admission and before it creates the token ID. p holds the subject, groups and scopes
// of the verified ID token and no token ID, and idTokenIssued is the token's iat, which
// stands in for the issue time of a credential.
//
// After every check has passed, it looks up the latest withdrawal of the person's
// approval of v. It returns the sequence for Approve.LatestWithdrawalSeq, 0 if there is
// none. It doesn't say whether v is registered.
//
// Besides the errors of Check, a repository that takes no review operation gives
// wal.ErrReviewUnavailable. An index that can't be read or holds an invalid record is
// an error too, never a missing withdrawal.
func (b BrowserAccess) LatestWithdrawal(ctx context.Context, p authn.Principal, idTokenIssued time.Time, v BrowserVersion) (uint64, error) {
	accountID, snap, err := b.signIn(ctx, p, idTokenIssued, v)
	if err != nil {
		return 0, err
	}
	m := snap.Manifest
	if err := b.WAL.CheckReview(v.RepositoryID, m, m.GetReview().GetMarker()); err != nil {
		return 0, err
	}
	key, err := reviewindex.WithdrawalKey(v.PullRequestID, v.VersionID, accountID)
	if err != nil {
		return 0, err
	}
	rec, found, err := b.WAL.ReviewReads().Lookup(ctx, v.RepositoryID, m, key)
	if err != nil {
		return 0, fmt.Errorf("decide: look up the latest withdrawal: %w", err)
	}
	if !found {
		return 0, nil
	}
	if _, err := reviewindex.DecodeWithdrawal(rec); err != nil {
		return 0, err
	}
	return rec.Seq, nil
}

// CheckSignIn is LatestWithdrawal for a sign-in that ends in a merge. It makes the same
// checks of the person and reads no review index. It checks neither the merge ticket's
// deadline nor its forge client. See docs/adr/0092-browser-merge.md.
func (b BrowserAccess) CheckSignIn(ctx context.Context, p authn.Principal, idTokenIssued time.Time, v BrowserVersion) error {
	_, _, err := b.signIn(ctx, p, idTokenIssued, v)
	return err
}

// signIn checks a person at a callback, who has no token ID yet.
func (b BrowserAccess) signIn(ctx context.Context, p authn.Principal, idTokenIssued time.Time, v BrowserVersion) (string, manifest.Snapshot, error) {
	before, ok, err := b.RevokedBefore(ctx, p.Subject)
	if err != nil {
		return "", manifest.Snapshot{}, fmt.Errorf("decide: check revocations: %w", err)
	}

	// The iat can be ahead of this pod's clock, which gives the token ID its time. A
	// cutoff between the two would yield a confirmation revoked from the start.
	if ok && (before.After(idTokenIssued) || before.After(b.Now())) {
		return "", manifest.Snapshot{}, refused(authn.ErrUnauthenticated, p, "is revoked")
	}
	return b.access(ctx, p, idTokenIssued, v)
}

// access makes the checks that follow the revocations. It returns the active human
// account of p, whose sign-in or confirmation is from issued, and the manifest of v's
// repository.
func (b BrowserAccess) access(ctx context.Context, p authn.Principal, issued time.Time, v BrowserVersion) (string, manifest.Snapshot, error) {
	if !authn.IsHuman(p.Subject) {
		return "", manifest.Snapshot{}, ErrNoAccount
	}
	accountID, accepted, err := b.Accepts(ctx, p.Subject, issued)
	switch {
	case err != nil:
		return "", manifest.Snapshot{}, fmt.Errorf("decide: check account: %w", err)
	case !accepted:
		return "", manifest.Snapshot{}, refused(ErrAccountRefused, p, "is refused by its account")
	case accountID == "":
		return "", manifest.Snapshot{}, ErrNoAccount
	}
	snap, err := b.repository(ctx, p, accountID, v)
	if err == nil {
		// Caches can answer after ctx has ended.
		err = ctx.Err()
	}
	if err != nil {
		return "", manifest.Snapshot{}, err
	}
	return accountID, snap, nil
}

// refused joins kind, which is or wraps authn.ErrUnauthenticated, to the reason for the
// log.
func refused(kind error, p authn.Principal, reason string) error {
	return fmt.Errorf("%w: %w", kind, &authn.RefusedError{Subject: p.Subject, TokenID: p.TokenID, Reason: reason})
}

// repository returns the manifest of v's repository if p has Read and Write on it and
// ReadSelf on the host.
//
// The authorizer decides before any answer about the repository, and a repository that
// is missing, has another ID or can't be read is private to it. So no failure tells
// someone without access that the repository exists.
func (b BrowserAccess) repository(ctx context.Context, p authn.Principal, accountID string, v BrowserVersion) (manifest.Snapshot, error) {
	var snap manifest.Snapshot
	id, lookupErr := b.Names.Resolve(ctx, v.Org, v.Repo)
	missing := errors.Is(lookupErr, objectstore.ErrNotFound) || lookupErr == nil && id != v.RepositoryID
	if lookupErr == nil && !missing {
		snap, lookupErr = b.Guard.Read(ctx, id)
	}

	res := authz.Resource{Org: v.Org, Repo: v.Repo, RepoID: id, Public: manifest.Public(snap.Manifest.GetVisibility())}
	for _, c := range []struct {
		act authz.Action
		res authz.Resource
	}{{authz.Read, res}, {authz.Write, res}, {authz.ReadSelf, authz.Resource{}}} {
		allowed, err := b.Authz.Check(ctx, p, accountID, c.act, c.res)
		if err != nil {
			return manifest.Snapshot{}, fmt.Errorf("decide: check access: %w", err)
		}
		if !allowed {
			return manifest.Snapshot{}, ErrNoAccess
		}
	}
	switch {
	case missing:
		return manifest.Snapshot{}, ErrNoAccess
	case lookupErr != nil:
		return manifest.Snapshot{}, fmt.Errorf("decide: read the repository: %w", lookupErr)
	}
	return snap, nil
}
