package signerkeys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// requestTimeout bounds each request, so a hung one leaves time for another.
	requestTimeout = 10 * time.Second

	// changeTimeout bounds every attempt of one change together.
	changeTimeout = 30 * time.Second
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Options are the parts of a Repository. All are required.
type Options struct {
	Store    store
	Signer   Signer
	Verifier Verifier
	Audit    *audit.Writer

	// DirectoryID is the ID of the account directory that account IDs are from.
	DirectoryID string

	Now func() time.Time
}

// Repository reads and changes the signer keys. It is safe for concurrent use.
//
// Every write is recorded in the audit log first. A change goes on when ctx ends,
// so that a client that leaves doesn't separate the two.
type Repository struct {
	o Options

	// highest is the highest generation this process has seen.
	highest atomic.Uint64

	owners ownersCache
}

// New returns a Repository.
func New(o Options) *Repository { return &Repository{o: o} }

// Ready reports whether this pod can read and verify the live registry now.
// An advertisement must not rely on the cached owners during an outage.
func (r *Repository) Ready(ctx context.Context) bool {
	_, _, err := r.load(ctx, "")
	return err == nil && ctx.Err() == nil
}

// ByAccount returns the keys of an account, removed ones included.
func (r *Repository) ByAccount(ctx context.Context, accountID string) ([]*margitv1.SignerKey, error) {
	keys, _, err := r.load(ctx, "")
	if err != nil {
		return nil, err
	}
	return ownedBy(keys, accountID), nil
}

func ownedBy(keys *margitv1.SignerKeys, accountID string) []*margitv1.SignerKey {
	return slices.DeleteFunc(slices.Clone(keys.GetKeys()), func(k *margitv1.SignerKey) bool { return k.GetAccountId() != accountID })
}

// Add registers key for an account, or registers it again after it was removed.
// added is false if the account already had it, and then its title stays. The
// caller has checked that the person holds the private key. Errors are ErrOwned,
// ErrLimit, ErrUnavailable, ErrUnknownOutcome, or an error after which nothing
// has changed.
func (r *Repository) Add(ctx context.Context, a wal.Actor, accountID string, key sshsig.Key, title string) (k *margitv1.SignerKey, added bool, err error) {
	return r.change(ctx, a, key.Fingerprint, func(next *margitv1.SignerKeys) (*margitv1.SignerKey, *margitv1.AuditEvent, error) {
		k := find(next, key.Fingerprint)
		switch {
		case k == nil:
			k = &margitv1.SignerKey{Fingerprint: key.Fingerprint[:], Algorithm: key.Algorithm, AccountId: accountID}
			next.Keys = append(next.Keys, k)
		case k.GetAccountId() != accountID:
			return nil, nil, ErrOwned
		case k.GetRemovedAt() == nil:
			return k, nil, nil
		}
		k.Title, k.AddedAt, k.RemovedAt, k.RemovedByAdmin = title, timestamppb.New(r.o.Now()), nil, false

		active, ever := 0, 0
		for _, k := range ownedBy(next, accountID) {
			if k.GetRemovedAt() == nil {
				active++
			}
			if !k.GetRemovedByAdmin() {
				ever++
			}
		}
		if active > maxKeys || ever > maxKeysEver || proto.Size(next) > maxAddSize {
			return nil, nil, ErrLimit
		}
		return k, &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeyAdded{SignerKeyAdded: &margitv1.SignerKeyAdded{
			Fingerprint: k.GetFingerprint(), Algorithm: k.GetAlgorithm(), AccountId: accountID,
			DirectoryId: next.GetDirectoryId(), Generation: next.GetGeneration(),
		}}}, nil
	})
}

// Remove removes the key with this fingerprint. allowed decides from the ID of
// its owner whether the caller may, and its error is returned. byAdmin says that
// the caller isn't the owner. removed is false if there was nothing to change. The
// other errors are ErrNotFound, ErrUnavailable, ErrUnknownOutcome, or an error
// after which nothing has changed.
func (r *Repository) Remove(ctx context.Context, a wal.Actor, f sshsig.Fingerprint, allowed func(accountID string) (byAdmin bool, err error)) (k *margitv1.SignerKey, removed bool, err error) {
	k, removed, err = r.change(ctx, a, f, func(next *margitv1.SignerKeys) (*margitv1.SignerKey, *margitv1.AuditEvent, error) {
		k := find(next, f)
		if k == nil {
			return nil, nil, ErrNotFound
		}
		byAdmin, err := allowed(k.GetAccountId())
		if err != nil {
			return nil, nil, err
		}
		if k.GetRemovedAt() == nil {
			k.RemovedAt = timestamppb.New(r.o.Now())
		} else if !byAdmin || k.GetRemovedByAdmin() {
			return k, nil, nil
		}

		// This also marks a key that was removed before. A thief with the owner's
		// token could otherwise fill the account for good by removing keys again.
		k.RemovedByAdmin = byAdmin
		return k, &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeyRemoved{SignerKeyRemoved: &margitv1.SignerKeyRemoved{
			Fingerprint: k.GetFingerprint(), Algorithm: k.GetAlgorithm(), AccountId: k.GetAccountId(),
			DirectoryId: next.GetDirectoryId(), Generation: next.GetGeneration(),
		}}}, nil
	})
	if err == nil && k.GetRemovedAt() == nil {
		return nil, false, fmt.Errorf("%w: the key was added again in the meantime", ErrUnknownOutcome)
	}
	return k, removed, err
}

// Sign signs the object again with the current signing keys and changes no signer
// key.
func (r *Repository) Sign(ctx context.Context, a wal.Actor) error {
	_, _, err := r.change(ctx, a, sshsig.Fingerprint{}, func(next *margitv1.SignerKeys) (*margitv1.SignerKey, *margitv1.AuditEvent, error) {
		return nil, &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysSigned{SignerKeysSigned: &margitv1.SignerKeysSigned{
			DirectoryId: next.GetDirectoryId(), Generation: next.GetGeneration(),
		}}}, nil
	})
	return err
}

// edit changes next, a copy of the live keys with the next generation. It returns
// the changed key, if there is one, and the event that records the change, or no
// event if next needs no write.
type edit func(next *margitv1.SignerKeys) (*margitv1.SignerKey, *margitv1.AuditEvent, error)

// change writes what f makes of the live keys. When another write wins or a reply
// is lost, it reads the object again and starts over. It recognizes its own write
// by the writer token, and by the event of the key f if a later write replaced it.
// It never writes over a change that somebody else made to f in the meantime.
func (r *Repository) change(ctx context.Context, a wal.Actor, f sshsig.Fingerprint, apply edit) (k *margitv1.SignerKey, changed bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changeTimeout)
	defer cancel()

	var (
		token   []byte
		first   string // the event of f before any attempt
		events  []string
		pending error // set while an earlier write may still have landed
	)
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := wal.WaitResend(ctx, attempt-1); err != nil {
				return nil, false, errors.Join(pending, err)
			}
		}
		keys, version, err := r.load(ctx, "")
		if err != nil {
			return nil, false, errors.Join(pending, err)
		}
		live := find(keys, f)
		if attempt == 0 {
			first = live.GetEventId()
		} else if bytes.Equal(keys.GetWriterToken(), token) || slices.Contains(events, live.GetEventId()) {
			return live, true, nil
		}

		// The clone keeps unknown fields.
		next := proto.CloneOf(keys)
		next.Generation++
		next.WriterToken = newWriterToken()
		k, event, err := apply(next)
		if err != nil || event == nil {
			return k, false, err
		}
		if live.GetEventId() != first {
			return live, true, nil
		}
		if err := r.record(ctx, a, event); err != nil {
			return nil, false, errors.Join(pending, err)
		}
		if k != nil {
			k.EventId = event.GetId()
		}
		b, err := r.encode(ctx, next)
		if err != nil {
			return nil, false, errors.Join(pending, err)
		}
		err = r.put(ctx, b, objectstore.IfMatch(version))
		if err == nil {
			r.saw(next.GetGeneration())
			return k, true, nil
		}
		token, events = next.GetWriterToken(), append(events, event.GetId())

		if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
			return nil, false, errors.Join(pending, fmt.Errorf("signerkeys: %w", err))
		}

		// A proxy that sends a write twice turns its success into a 412, so only the
		// next read tells.
		pending = fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
	}
}

func (r *Repository) put(ctx context.Context, b []byte, cond objectstore.Condition) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if _, err := r.o.Store.Put(ctx, Key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		return fmt.Errorf("write %s: %w", Key, err)
	}
	return nil
}

func (r *Repository) record(ctx context.Context, a wal.Actor, e *margitv1.AuditEvent) error {
	e.Actor, e.ActorTokenId, e.RequestId = a.Subject, a.TokenID, a.RequestID
	if err := r.o.Audit.Write(ctx, e); err != nil {
		return fmt.Errorf("signerkeys: record change: %w", err)
	}
	return nil
}

// Initialize creates the object without a key. The caller knows that the
// deployment never had one, because this can't tell a lost object from one that
// never was.
func (r *Repository) Initialize(ctx context.Context, a wal.Actor) error {
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	if _, _, err := r.get(ctx, ""); !errors.Is(err, objectstore.ErrNotFound) {
		if err == nil {
			return ErrExists
		}
		return err
	}
	b, err := r.encode(ctx, &margitv1.SignerKeys{
		SchemaVersion: SchemaVersion, WriterToken: newWriterToken(), DirectoryId: r.o.DirectoryID, Generation: 1,
	})
	if err != nil {
		return err
	}
	err = r.record(ctx, a, &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysInitialized{
		SignerKeysInitialized: &margitv1.SignerKeysInitialized{DirectoryId: r.o.DirectoryID},
	}})
	if err != nil {
		return err
	}
	return r.replace(ctx, b, objectstore.CreateOnly())
}

// Restore replaces the object, if there is one, by the copy, whose SHA-256 digest
// is sum. That digest is all that makes the copy trusted, because its signature
// can be from a stolen key. It marks the keys in removed as removed, and returns
// those that the copy doesn't have. No storage pod may run meanwhile, because pods
// refuse a generation below one they have seen.
func (r *Repository) Restore(ctx context.Context, a wal.Actor, backup []byte, sum [sha256.Size]byte, removed []sshsig.Fingerprint) (missing []sshsig.Fingerprint, err error) {
	if sha256.Sum256(backup) != sum {
		return nil, fmt.Errorf("%w: the copy has another SHA-256 digest", ErrCorrupt)
	}
	next, err := decode(backup, r.o.DirectoryID, func([]byte, []*margitv1.Signature) error { return nil })
	if err != nil {
		return nil, err
	}
	next.Generation++
	next.WriterToken = newWriterToken()

	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	cond := objectstore.CreateOnly()
	switch _, version, err := r.get(ctx, ""); {
	case err == nil:
		cond = objectstore.IfMatch(version)
	case !errors.Is(err, objectstore.ErrNotFound):
		return nil, err
	}

	event := &margitv1.SignerKeysRestored{DirectoryId: r.o.DirectoryID, Generation: next.GetGeneration(), CopySha256: sum[:]}
	var marked []*margitv1.SignerKey
	for _, f := range removed {
		event.RemovedFingerprints = append(event.RemovedFingerprints, f[:])
		switch k := find(next, f); {
		case k == nil:
			missing = append(missing, f)
		case k.GetRemovedAt() == nil:
			k.RemovedAt, k.RemovedByAdmin = timestamppb.New(r.o.Now()), true
			marked = append(marked, k)
		}
	}
	e := &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysRestored{SignerKeysRestored: event}}
	if err := r.record(ctx, a, e); err != nil {
		return nil, err
	}
	for _, k := range marked {
		k.EventId = e.GetId()
	}
	b, err := r.encode(ctx, next)
	if err != nil {
		return nil, err
	}
	return missing, r.replace(ctx, b, cond)
}

// replace writes b once, for an operator who runs the command again after an
// error. It looks for its own write after any error.
func (r *Repository) replace(ctx context.Context, b []byte, cond objectstore.Condition) error {
	if cond.IsCreateOnly() {
		err := createonly.Put(ctx, r.o.Store, Key, b, func(stored []byte) (bool, error) { return bytes.Equal(stored, b), nil })
		if errors.Is(err, createonly.ErrExists) {
			return fmt.Errorf("%w: %w", ErrExists, err)
		}
		return err
	}
	err := r.put(ctx, b, cond)
	if err == nil {
		return nil
	}
	if stored, _, readErr := r.get(ctx, ""); readErr == nil && bytes.Equal(stored, b) {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
}
