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
	rc.SchemaVersion = ConfirmationSchemaVersion
	rc.OperationId = ulid.New(now)
	rc.TokenId = id
	rc.IssuedAt = timestamppb.New(issued)
	rc.FormToken = newFormToken()
	rc.Scope = rc.GetOrg() + "/" + rc.GetRepo() + ":write"
	cookie, err = SealConfirmation(k, rc)
	if err != nil {
		return "", "", err
	}
	expires := timestamppb.New(issued.Add(ConfirmationLifetime))
	if err := recordGrant(ctx, aw, rc, expires, margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_APPROVAL); err != nil {
		return "", "", err
	}
	return cookie, id, nil
}

// IssueMergeConfirmation is IssueConfirmation for the merge that mt asks for, by the
// person subject. The confirmation and the ReviewGrant end at the deadline of mt. It
// fails with ErrInvalid and writes no event if the deadline has passed at now. The
// caller has opened the login state that holds mt, and checked the person's access and
// the forge client's repositories. See docs/adr/0092-browser-merge.md.
func IssueMergeConfirmation(ctx context.Context, aw *audit.Writer, k Key, mt *margitv1.MergeTicket, subject string, now time.Time) (cookie, id string, err error) { //nolint:revive // argument-limit: the merge, the person and what signs and records it.
	// The time in the token ID is rounded down, so it can be before a deadline that has
	// just passed.
	if !now.Before(mt.GetDeadline().AsTime()) {
		return "", "", fmt.Errorf("%w: merge deadline passed", ErrInvalid)
	}
	id = ulid.New(now)
	mc := &margitv1.MergeConfirmation{
		SchemaVersion: MergeConfirmationSchemaVersion,
		MergeTicket:   mt,
		Subject:       subject,
		TokenId:       id,
		IssuedAt:      timestamppb.New(ulid.Time(id)),
		FormToken:     newFormToken(),
		Scope:         mt.GetOrg() + "/" + mt.GetRepo() + ":write",
	}
	cookie, err = SealMergeConfirmation(k, mc)
	if err != nil {
		return "", "", err
	}
	if err := recordGrant(ctx, aw, mc, mt.GetDeadline(), margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE); err != nil {
		return "", "", err
	}
	return cookie, id, nil
}

func newFormToken() string {
	b := make([]byte, formTokenSize)
	_, _ = rand.Read(b) // It never returns an error.
	return encoding.EncodeToString(b)
}

// recordGrant writes the ReviewGrant of the confirmation g.
func recordGrant(ctx context.Context, aw *audit.Writer, g grant, expires *timestamppb.Timestamp, purpose margitv1.ReviewGrantPurpose) error {
	err := aw.Write(ctx, &margitv1.AuditEvent{
		Actor: g.GetSubject(), RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_ReviewGrant{ReviewGrant: &margitv1.ReviewGrant{
			TokenId: g.GetTokenId(), Subject: g.GetSubject(), Scopes: []string{g.GetScope()},
			Expires: expires, Purpose: purpose,
		}},
	})
	if err != nil {
		return fmt.Errorf("record review grant: %w", err)
	}
	return nil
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

// IssueSSHLoginConfirmation reduces the scopes from sign-in, seals c and
// records the result before the final account check. The token ID dates
// from callback arrival, even when the exchange or audit takes time.
func IssueSSHLoginConfirmation(ctx context.Context, aw *audit.Writer, k Key, c *margitv1.SSHLoginConfirmation) (string, error) {
	c.Scopes = SSHScopes(c.GetScopes())
	cookie, err := SealSSHLoginConfirmation(k, c)
	if err != nil {
		return "", err
	}
	err = aw.Write(ctx, &margitv1.AuditEvent{
		Actor: c.GetSubject(), RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_SshLoginIssued{SshLoginIssued: &margitv1.SSHLoginIssued{
			TokenId: c.GetTokenId(), Subject: c.GetSubject(), Scopes: c.GetScopes(),
			Expires: timestamppb.New(ulid.Time(c.GetTokenId()).Add(SSHConfirmationLifetime)),
		}},
	})
	if err != nil {
		return "", fmt.Errorf("record SSH login: %w", err)
	}
	return cookie, nil
}
