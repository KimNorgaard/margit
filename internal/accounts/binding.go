package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// bindTimeout bounds every attempt of one GetOrBind together. It leaves time
// for a reread after one hung write.
const bindTimeout = 30 * time.Second

// ErrUnbound means the live directory has no binding for the subject.
var ErrUnbound = errors.New("accounts: subject has no account")

// Lookup returns the ID of the account bound to subject, the verified sub of an
// ID token. issuer is the configured issuer that verified it, not the token's
// iss, and anything but the exact issuer of the directory is ErrMismatch. It
// returns ErrUnbound if the live directory has no binding. On any other error
// the account is unknown.
func (r *Repository) Lookup(ctx context.Context, issuer, subject string) (string, error) {
	if err := r.checkIssuer(issuer); err != nil {
		return "", err
	}
	cur, err := r.Load(ctx)
	if err != nil {
		return "", err
	}
	return cur.account(subject)
}

// LookupHuman returns the ID of the account bound to principal, the verified
// subject of a human's access token. It returns ErrUnbound for a human that the
// live directory has no binding for, which every human of another issuer is,
// whatever their sub. On any other error the account is unknown.
//
// The directory is read for another issuer's human too, so ErrUnbound always
// comes from a confirmed directory.
//
// Until a process has confirmed a generation, each call replays the complete
// history and keeps nothing if ctx ends first.
func (r *Repository) LookupHuman(ctx context.Context, principal string) (string, error) {
	if !authn.IsHuman(principal) {
		return "", fmt.Errorf("%w: not a human subject", ErrMismatch)
	}
	cur, err := r.Load(ctx)
	if err != nil {
		return "", err
	}
	subject, ok := strings.CutPrefix(principal, authn.HumanSubject(r.o.Config.Issuer, ""))
	if !ok {
		return "", ErrUnbound
	}
	return cur.account(subject)
}

// ActorAccount returns the ID of the account of a human actor, if the live
// directory still accepts the actor's credential. It returns ErrUnbound for an
// actor without an account, which a service account is too, and ErrActorRefused
// for a suspended account and a credential from before its cutoff. On any other
// error the account is unknown.
func (r *Repository) ActorAccount(ctx context.Context, a wal.Actor) (string, error) {
	if !ulid.Valid(a.TokenID) {
		return "", fmt.Errorf("%w: token ID %q", ErrIntent, a.TokenID)
	}
	cur, err := r.Load(ctx)
	if err != nil {
		return "", err
	}
	d := cur.Directory()
	if err := checkHoldsStates(d); err != nil {
		return "", err
	}
	id, err := checkActor(d, a)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", ErrUnbound
	}
	return id, nil
}

// GetOrBind returns the account ID that Lookup would, and binds subject to a new
// account if it has none. It doesn't decide who may have an account, so the
// caller calls it only after provisioning policy allowed one.
//
// The ID always comes from a generation the archive confirmed, whichever pod
// wrote it. When another write wins, GetOrBind tries again from the new
// generation, for at most 30 seconds or until ctx ends. After any error the
// caller must not issue a credential. The binding may still exist then, and a
// later call finds it.
func (r *Repository) GetOrBind(ctx context.Context, a wal.Actor, issuer, subject string) (string, error) {
	if err := r.checkIssuer(issuer); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, bindTimeout)
	defer cancel()

	// failed is the error of the last write, which was to replace generation
	// base.
	var (
		failed error
		base   uint64
	)
	for attempt := 0; ; attempt++ {
		cur, err := r.Load(ctx)
		if err != nil {
			return "", errors.Join(failed, err)
		}
		if id, err := cur.account(subject); err == nil {
			return id, nil
		}

		// While base is live, the failed write may still land. Once a later
		// generation is live it can't, and had it landed before, its binding
		// would be there.
		gen := cur.Directory().GetGeneration()
		if failed != nil && gen <= base {
			return "", failed
		}

		// Read the winner immediately, even under contention. Only another
		// write needs backoff, and the first retry gets a chance right away.
		if attempt > 1 {
			if err := wal.WaitResend(ctx, attempt-2); err != nil {
				return "", errors.Join(failed, err)
			}
			// A pod may have won during the wait. Never spend the next
			// audit intent and CAS on a snapshot from before the delay.
			cur, err = r.Load(ctx)
			if err != nil {
				return "", errors.Join(failed, err)
			}
			if id, err := cur.account(subject); err == nil {
				return id, nil
			}
			gen = cur.Directory().GetGeneration()
			if gen <= base {
				return "", failed
			}
		}
		next, err := r.Replace(ctx, a, cur, Change{
			Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_BIND,
			Subject:  subject,
		})
		if err == nil {
			return next.account(subject)
		}
		if !errors.Is(err, ErrConflict) && !errors.Is(err, ErrUnknownOutcome) {
			return "", err
		}
		failed, base = err, gen
	}
}

// checkIssuer returns ErrMismatch unless issuer is the configured one, byte for
// byte. Load checks that the directory has the same one.
func (r *Repository) checkIssuer(issuer string) error {
	if issuer != r.o.Config.Issuer {
		return fmt.Errorf("%w: issuer of the subject", ErrMismatch)
	}
	return nil
}

// account returns the ID of the account bound to subject, or ErrUnbound.
func (s Snapshot) account(subject string) (string, error) {
	bindings := s.gen.Directory.GetBindings()
	i, found := findBinding(bindings, subject)
	if !found {
		return "", ErrUnbound
	}
	return bindings[i].GetAccountId(), nil
}

// findBinding returns the index of subject in bindings, which are sorted, or the
// index to insert it at.
func findBinding(bindings []*margitv1.AccountBinding, subject string) (int, bool) {
	return slices.BinarySearchFunc(bindings, subject, func(b *margitv1.AccountBinding, sub string) int {
		return strings.Compare(b.GetSubject(), sub)
	})
}
