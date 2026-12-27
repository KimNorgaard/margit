package token

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// revokeTimeout bounds a revocation's audit event and store write.
const revokeTimeout = 30 * time.Second

// IssueAudited issues a token for c, signed with k, and records it in aw by
// a. It returns the token only after the event is written. It doesn't limit
// scopes, so callers decide which ones a caller may issue.
func IssueAudited(ctx context.Context, aw *audit.Writer, a wal.Actor, k Key, c Claims, ttl time.Duration, now time.Time) (tok, id string, expires time.Time, err error) { //nolint:revive // argument-limit: the event needs every one.
	tok, id, err = Issue(k, c, now, ttl)
	if err != nil {
		return "", "", time.Time{}, err
	}
	// The token counts its expiry from the time in its ID.
	expires = ulid.Time(id).Add(ttl)
	err = aw.Write(ctx, &margitv1.AuditEvent{
		Actor: a.Subject, ActorTokenId: a.TokenID, RequestId: a.RequestID,
		Body: &margitv1.AuditEvent_TokenIssued{TokenIssued: &margitv1.TokenIssued{
			TokenId: id, Subject: c.Subject, Scopes: c.Scopes, Expires: timestamppb.New(expires),
		}},
	})
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("record token: %w", err)
	}
	return tok, id, expires, nil
}

// IssueConfirmation returns the cookie value of a new confirmation, signed with k,
// and its token ID, after it has written one ReviewGrant to aw. The caller has
// checked the person's access, and sets the version, the subject and the latest
// withdrawal in rc. IssueConfirmation sets every other field. It writes no event for
// a confirmation that SealConfirmation refuses. See
// docs/adr/0109-review-grant-event.md.
func IssueConfirmation(ctx context.Context, aw *audit.Writer, k Key, rc *margitv1.ReviewConfirmation, now time.Time) (cookie, id string, err error) {
	id = ulid.New(now)
	issued := ulid.Time(id)
	formToken := make([]byte, formTokenSize)
	_, _ = rand.Read(formToken) // It never returns an error.

	rc.SchemaVersion = ConfirmationSchemaVersion
	rc.OperationId = ulid.New(now)
	rc.TokenId = id
	rc.IssuedAt = timestamppb.New(issued)
	rc.FormToken = encoding.EncodeToString(formToken)
	rc.Scope = rc.GetOrg() + "/" + rc.GetRepo() + ":write"
	cookie, err = SealConfirmation(k, rc)
	if err != nil {
		return "", "", err
	}
	err = aw.Write(ctx, &margitv1.AuditEvent{
		Actor: rc.GetSubject(), RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_ReviewGrant{ReviewGrant: &margitv1.ReviewGrant{
			TokenId: id, Subject: rc.GetSubject(), Scopes: []string{rc.GetScope()},
			Expires: timestamppb.New(issued.Add(ConfirmationLifetime)),
			Purpose: margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_APPROVAL,
		}},
	})
	if err != nil {
		return "", "", fmt.Errorf("record review grant: %w", err)
	}
	return cookie, id, nil
}

// RevokeAudited records the revocation of the token id, or of every token of
// subject, in aw by a, then revokes in st. Exactly one of id and subject is
// set. For a subject, it returns the time before which its tokens are
// revoked.
func RevokeAudited(ctx context.Context, st getPutter, aw *audit.Writer, a wal.Actor, id, subject string, now time.Time) (time.Time, error) { //nolint:revive // argument-limit: the event needs every one.
	if (id == "") == (subject == "") {
		return time.Time{}, fmt.Errorf("%w: revoke exactly one of a token ID and a subject", ErrInvalid)
	}

	// Once the event is written, a client that disconnects must not stop the
	// revocation it records.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeTimeout)
	defer cancel()
	if id != "" {
		if err := record(ctx, aw, a, &margitv1.TokenRevoked{TokenId: id}); err != nil {
			return time.Time{}, err
		}
		return time.Time{}, RevokeID(ctx, st, id, now)
	}

	// A verifier accepts tokens issued up to MaxSkew ahead, so the
	// revocation covers tokens from an issuer whose clock runs ahead. It is
	// rounded up to the second.
	before := now.Add(MaxSkew)
	if s := before.Truncate(time.Second); !s.Equal(before) {
		before = s.Add(time.Second)
	}
	if err := record(ctx, aw, a, &margitv1.TokenRevoked{Subject: subject, Before: timestamppb.New(before)}); err != nil {
		return time.Time{}, err
	}
	return before, RevokeSubject(ctx, st, subject, before, now)
}

func record(ctx context.Context, aw *audit.Writer, a wal.Actor, r *margitv1.TokenRevoked) error {
	err := aw.Write(ctx, &margitv1.AuditEvent{
		Actor: a.Subject, ActorTokenId: a.TokenID, RequestId: a.RequestID,
		Body: &margitv1.AuditEvent_TokenRevoked{TokenRevoked: r},
	})
	if err != nil {
		return fmt.Errorf("record revocation: %w", err)
	}
	return nil
}

// ValidSubject checks only the shape of a subject, so a revocation for a sub
// or issuer key that matches nothing still goes through. oidc:<sub> stays
// valid for tokens from pods that run a version before ADR 0025.
func ValidSubject(s string) bool {
	if name, ok := strings.CutPrefix(s, "serviceaccount:"); ok {
		return names.CheckOrg(name) == nil
	}
	sub, ok := strings.CutPrefix(s, "oidc:")
	return authn.IsHuman(s) || ok && sub != ""
}
