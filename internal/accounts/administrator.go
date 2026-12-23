package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// administerTimeout bounds every attempt of one suspension or reactivation
// together.
const administerTimeout = 30 * time.Second

var (
	// ErrActorRefused means the directory no longer accepts the credential of the
	// administrator, or its subject is neither a human of the directory's issuer
	// nor a service account.
	ErrActorRefused = errors.New("accounts: administrator refused")

	// ErrSelfReactivation means an administrator tried to reactivate their own
	// account.
	ErrSelfReactivation = errors.New("accounts: administrator can't reactivate their own account")
)

// AccountStatus is the state of an account in a confirmed generation.
type AccountStatus struct {
	AccountID string
	Suspended bool

	// NotBefore is zero until the first reactivation. Credentials issued before it
	// are refused.
	NotBefore time.Time

	// EventID is the audit event of the last suspension or reactivation. It is
	// empty for an account that was never suspended.
	EventID string
}

// Administrator suspends and reactivates accounts. It is safe for concurrent
// use. See docs/adr/0083-account-suspension.md.
//
// The caller has authenticated the actor and checked that it may administer the
// host. Subject, TokenID and RequestID are all required, and RequestID must be
// the ID that the pod gave this one request. Administrator then checks a human
// actor's account again, in the generation that each write replaces.
//
// Both methods select the account by the exact subject of a human's access
// token. They return these errors:
//
//   - ErrIntent or ErrMismatch for an invalid argument.
//   - ErrActorRefused if the actor's credential isn't good anymore.
//   - ErrUnbound if the subject has no account.
//   - ErrState if the change doesn't apply, or another one overtook it. Only this
//     error comes with a status, which is the confirmed current one.
//   - ErrUnknownOutcome if the change may have landed or may still land. It can
//     wrap ErrActorRefused, so check for it first.
//
// After any other error this call changed nothing. A call takes at most 30
// seconds, which can be too short for the first load of a process.
type Administrator struct{ repo *Repository }

// NewAdministrator returns an Administrator that writes through r, the
// Repository that the whole process shares. With a Repository from New every
// call fails with ErrSchemaVersion.
func NewAdministrator(r *Repository) *Administrator { return &Administrator{repo: r} }

// Suspend suspends the account of subject. If it is already suspended, Suspend
// writes nothing and returns the status with the existing event ID.
func (a *Administrator) Suspend(ctx context.Context, actor wal.Actor, subject string) (AccountStatus, error) {
	return a.administer(ctx, stateRequest{actor: actor, subject: subject, change: Change{
		Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND,
	}})
}

// Reactivate lifts the suspension of the account of subject that has the event
// ID suspension. If that isn't the current state, it writes nothing and returns
// ErrState, so a delayed or repeated call never lifts a later suspension. An
// actor can't reactivate their own account, which is ErrSelfReactivation.
func (a *Administrator) Reactivate(ctx context.Context, actor wal.Actor, subject, suspension string) (AccountStatus, error) {
	if !ulid.Valid(suspension) {
		return AccountStatus{}, fmt.Errorf("%w: suspension event ID %q", ErrIntent, suspension)
	}
	return a.administer(ctx, stateRequest{actor: actor, subject: subject, change: Change{
		Mutation:   margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE,
		Suspension: suspension,
	}})
}

// stateRequest is one call of Suspend or Reactivate.
type stateRequest struct {
	actor   wal.Actor
	subject string
	change  Change
}

// failedWrite is the last write of a call, or the zero value before the first.
type failedWrite struct {
	err error

	// gen is the confirmed generation it was to replace, and before the EventID of
	// the account there.
	gen    uint64
	before string

	// event is the EventID the account has if the write landed. An empty one proves
	// that no write was sent.
	event string
}

func (a *Administrator) administer(ctx context.Context, rq stateRequest) (AccountStatus, error) {
	if !ulid.Valid(rq.actor.TokenID) || !ulid.Valid(rq.actor.RequestID) {
		return AccountStatus{}, fmt.Errorf("%w: token ID %q, request ID %q", ErrIntent, rq.actor.TokenID, rq.actor.RequestID)
	}
	if !authn.IsHuman(rq.subject) {
		return AccountStatus{}, fmt.Errorf("%w: not a human subject", ErrMismatch)
	}
	ctx, cancel := context.WithTimeout(ctx, administerTimeout)
	defer cancel()

	var last failedWrite
	for attempt := 0; ; attempt++ {
		if attempt > 1 {
			if err := wal.WaitResend(ctx, attempt-2); err != nil {
				return AccountStatus{}, last.uncertain(err)
			}
		}
		cur, err := a.repo.Load(ctx)
		if err != nil {
			return AccountStatus{}, last.uncertain(err)
		}

		// While the replaced generation is live, the write either was never sent or
		// may still land, and its error says which. Once a later one is live it can't
		// land.
		gen := cur.Directory().GetGeneration()
		if last.err != nil && gen <= last.gen {
			return AccountStatus{}, last.err
		}
		now, done, err := decide(rq, cur.Directory(), last)
		if done || err != nil {
			return now, err
		}

		ch := rq.change
		ch.AccountID = now.AccountID
		next, event, err := a.repo.replaceWithEvent(ctx, rq.actor, cur, ch)
		if err == nil {
			now, _ = statusOf(next.Directory(), rq.subject)
			return now, nil
		}
		last = failedWrite{err: err, gen: gen, before: now.EventID, event: event}
	}
}

// decide returns the status in the confirmed directory d of the account that rq
// names, and whether that already is the outcome of rq. Without an outcome or an
// error, rq may replace d.
func decide(rq stateRequest, d *margitv1.AccountDirectory, last failedWrite) (AccountStatus, bool, error) {
	if err := checkHoldsStates(d); err != nil {
		return AccountStatus{}, false, err
	}
	now, bound := statusOf(d, rq.subject)

	// Every change gives the record a new event, so the same event proves that the
	// last write didn't land.
	moved := last.err != nil && now.EventID != last.before

	// Only the last write can have set its own fresh event ID, and later changes of
	// other accounts keep it. An intent read now could name anyone. This comes before
	// the check of the actor, who may have suspended themselves.
	if moved && now.EventID == last.event {
		return now, true, nil
	}

	account, err := checkActor(d, rq.actor)
	if err != nil {
		if moved && last.event != "" {
			err = last.uncertain(err)
		}
		return AccountStatus{}, false, err
	}
	if !bound {
		return AccountStatus{}, false, ErrUnbound
	}

	if rq.change.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE {
		if account == now.AccountID {
			return AccountStatus{}, false, ErrSelfReactivation
		}
		if !now.Suspended || now.EventID != rq.change.Suspension {
			return now, false, fmt.Errorf("%w: the suspension to lift isn't in effect", ErrState)
		}
		return now, false, nil
	}
	if moved && !now.Suspended {
		// Another administrator reactivated the account during this call. Another
		// write would undo that.
		return now, false, fmt.Errorf("%w: reactivated during the suspension", ErrState)
	}
	return now, now.Suspended, nil
}

// uncertain returns the error of a call that err stopped after w. If w was sent,
// its outcome is unknown. If it wasn't, nothing changed, and the error that
// stopped w is the answer. An earlier write of the call doesn't matter, because w
// follows only once that one can't land.
func (w failedWrite) uncertain(err error) error {
	switch {
	case w.event != "":
		return fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, w.err, err)
	case w.err != nil:
		return w.err
	}
	return err
}

// checkActor returns ErrActorRefused unless d still accepts the credential of
// actor. It returns the actor's account ID, which is empty for a service account
// and for a human without a binding. Neither can be suspended. d must have passed
// checkHoldsStates.
func checkActor(d *margitv1.AccountDirectory, actor wal.Actor) (string, error) {
	if name, ok := strings.CutPrefix(actor.Subject, "serviceaccount:"); ok && names.CheckOrg(name) == nil {
		return "", nil
	}
	sub, ok := strings.CutPrefix(actor.Subject, authn.HumanSubject(d.GetIssuer(), ""))
	if !ok || sub == "" {
		return "", fmt.Errorf("%w: neither a human of the directory's issuer nor a service account", ErrActorRefused)
	}
	bound, active := accountAccepts(d, sub, ulid.Time(actor.TokenID))
	if !bound {
		return "", nil
	}
	if !active {
		return "", fmt.Errorf("%w: account is suspended, or the credential is older than its cutoff", ErrActorRefused)
	}
	status, _ := statusOf(d, actor.Subject)
	return status.AccountID, nil
}

// statusOf returns the status of the account that d binds to subject, which
// names its issuer, and whether there is one.
func statusOf(d *margitv1.AccountDirectory, subject string) (AccountStatus, bool) {
	sub, ok := strings.CutPrefix(subject, authn.HumanSubject(d.GetIssuer(), ""))
	if !ok {
		return AccountStatus{}, false
	}
	i, bound := findBinding(d.GetBindings(), sub)
	if !bound {
		return AccountStatus{}, false
	}
	account := d.GetBindings()[i].GetAccountId()
	s := FindState(d.GetStates(), account)
	out := AccountStatus{AccountID: account, Suspended: s.GetSuspended(), EventID: s.GetEventId()}
	if nb := s.GetNotBefore(); nb != nil {
		out.NotBefore = nb.AsTime()
	}
	return out, true
}
