package sshlogin

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrRefused does not distinguish an absent key from another owner's key.
var ErrRefused = errors.New("sshlogin: key change refused")

// Owner carries the verified sign-in and confirmed form. Recheck must check
// cookie expiry, ManageSSHKeys, revocations and the same active account.
// The grant is required for add and renewal only.
type Owner struct {
	Actor   wal.Actor
	Epoch   string
	Grant   *margitv1.SSHGrant
	Recheck func(context.Context) error
}

// Reader shares the pod's read slots, epoch and generation floor.
// Once the reader is in use, the writer can no longer initialize.
func (w *Writer) Reader() *Reader {
	w.mu.Lock()
	w.used = true
	w.mu.Unlock()
	return w.reader
}

// Add registers an absent key after the caller has checked its proof
// with VerifyProof and bound that key to the confirmation.
func (w *Writer) Add(ctx context.Context, owner Owner, key sshsig.Key) error {
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD, key.Fingerprint,
		&ownerChange{owner: owner, algorithm: key.Algorithm})
}

// Renew replaces the grant only after a newer sign-in.
func (w *Writer) Renew(ctx context.Context, owner Owner, fp sshsig.Fingerprint, eventID string) error {
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RENEW, fp,
		&ownerChange{owner: owner, eventID: eventID})
}

// Revoke permanently bars the owner's key even if the sign-in grants no Git scopes.
func (w *Writer) Revoke(ctx context.Context, owner Owner, fp sshsig.Fingerprint, eventID string) error {
	owner.Grant = nil
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE, fp,
		&ownerChange{owner: owner, eventID: eventID})
}

type ownerChange struct {
	owner     Owner
	algorithm string
	eventID   string
	attempts  []*margitv1.SSHLoginKey
}

// Owner revocations must not wait behind registrations or renewals.
func (c *ownerChange) caller(op margitv1.SSHLoginOperation) (*Owner, Purpose) {
	if c == nil {
		return nil, Command
	}
	if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE {
		return &c.owner, Revocation
	}
	return &c.owner, Browser
}

// An unrelated change can replace the writer token, and an earlier
// attempt can land late. Compare the whole entry, including the event ID.
func (c *ownerChange) confirmed(next *margitv1.SSHLoginKeys, fp sshsig.Fingerprint) bool {
	if c == nil {
		return false
	}
	live := find(next, fp)
	for _, attempted := range c.attempts {
		if proto.Equal(live, attempted) {
			return true
		}
	}
	return false
}

// A stale form on retry says nothing about the previous write.
func changeError(pending, err error) error {
	if pending != nil && errors.Is(err, ErrRefused) {
		return pending
	}
	return errors.Join(pending, err)
}

func (o *Owner) check(ctx context.Context, r *Reader) error {
	if o.Recheck == nil || !authn.IsHuman(o.Actor.Subject) || !ulid.Valid(o.Actor.AccountID) ||
		!ulid.Valid(o.Actor.TokenID) || !ulid.Valid(o.Actor.RequestID) {
		return ErrRefused
	}
	if err := o.Recheck(ctx); err != nil {
		return fmt.Errorf("sshlogin: recheck owner: %w", err)
	}
	if o.Epoch == "" || r.Epoch() != o.Epoch || o.Grant != nil && !time.Now().Before(o.Grant.GetExpiresAt().AsTime()) {
		return ErrRefused
	}
	return ctx.Err()
}

func (c *ownerChange) apply(next *margitv1.SSHLoginKeys, op margitv1.SSHLoginOperation, fp sshsig.Fingerprint) (*margitv1.SSHLoginKey, error) {
	o := c.owner
	if next.GetEpoch() != o.Epoch {
		return nil, ErrRefused
	}
	k := find(next, fp)
	if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD {
		if k != nil {
			return nil, ErrRefused
		}
		// Use a valid ID for the capacity check. The audit write supplies
		// the actual event ID before the registry can be signed.
		k = &margitv1.SSHLoginKey{Fingerprint: fp[:], Algorithm: c.algorithm, AccountId: o.Actor.AccountID, EventId: o.Actor.RequestID}
		next.Keys = append(next.Keys, k)
	} else if k == nil || k.GetRevoked() || k.GetAccountId() != o.Actor.AccountID || k.GetEventId() != c.eventID {
		return nil, ErrRefused
	}
	if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE {
		return k, nil // record the old grant before clearing it
	}
	g := o.Grant
	if g == nil || g.GetTokenId() != o.Actor.TokenID || g.GetSubject() != o.Actor.Subject ||
		k.GetGrant() != nil && !g.GetSignedInAt().AsTime().After(k.GetGrant().GetSignedInAt().AsTime()) {
		return nil, ErrRefused
	}
	k.Grant = proto.CloneOf(g)
	if Validate(next.GetDirectoryId(), next) != nil {
		return nil, ErrRefused
	}
	return k, nil
}
