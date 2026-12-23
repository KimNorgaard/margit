package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/KimNorgaard/margit/internal/audit"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrArchiveConflict means the archive holds other bytes at the key of a
// generation.
var ErrArchiveConflict = errors.New("accounts: archive holds another record")

// ClientChange is a past change of the client set within the pinned epoch.
type ClientChange struct {
	// Generation is the first generation with Clients.
	Generation uint64
	Clients    *margitv1.AccountClients
}

// ArchiveOptions are the dependencies of an ArchiveStore.
type ArchiveOptions struct {
	// Store is the backup bucket, with credentials of its own. It must not be
	// the live bucket, and it must not retry a Put.
	Store interface {
		objectstore.Getter
		objectstore.Putter
	}

	// Online verification uses the current trust set. Retired keys are
	// only for offline recovery with independent evidence under ADR 0079.
	Verifier interface {
		Verifier
		audit.Verifier
	}

	// Config is the pin of the epoch, with the clients of its first generation.
	Config Config

	// ClientChanges lists every later client set of the epoch, in order of
	// generation.
	ClientChanges []ClientChange
}

// ArchiveStore is the Archive in a backup bucket. It is safe for concurrent
// use. The caller sets the deadline of every call.
type ArchiveStore struct {
	o ArchiveOptions
}

var _ Archive = (*ArchiveStore)(nil)

// NewArchiveStore returns an ArchiveStore, or ErrConfig if the pin is invalid or
// the client changes are invalid or out of order.
func NewArchiveStore(o ArchiveOptions) (*ArchiveStore, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	last := o.Config.StartGeneration
	for _, ch := range o.ClientChanges {
		if ch.Generation <= last {
			return nil, fmt.Errorf("%w: client change at generation %d, after %d", ErrConfig, ch.Generation, last)
		}
		if err := ch.apply(o.Config).Validate(); err != nil {
			return nil, fmt.Errorf("client change at generation %d: %w", ch.Generation, err)
		}
		last = ch.Generation
	}
	return &ArchiveStore{o: o}, nil
}

func (ch ClientChange) apply(c Config) Config {
	c.BrowserClientID, c.CLIClientID, c.ForgeClientID = ch.Clients.GetBrowser(), ch.Clients.GetCli(), ch.Clients.GetForge()
	return c
}

// configAt returns the configuration that generation gen must match.
func (a *ArchiveStore) configAt(gen uint64) Config {
	c := a.o.Config
	for _, ch := range a.o.ClientChanges {
		if ch.Generation > gen {
			break
		}
		c = ch.apply(c)
	}
	return c
}

// CheckHistory implements Archive. It also verifies the signatures of every
// record, so a record by a key that the archive's Verifier doesn't trust fails
// even if its digest matches.
func (a *ArchiveStore) CheckHistory(ctx context.Context, g Generation, startGeneration uint64) error {
	return archiveOutcome(a.replay(ctx, g, startGeneration))
}

// confirmTrusted verifies a predecessor. The Repository verified g with its own
// trust set and clients, and either can differ from those of the archive.
func (a *ArchiveStore) confirmTrusted(ctx context.Context, g Generation) error {
	// The record must still match exactly, so a pod never extends an archive that
	// lost or changed it.
	if err := a.Confirm(ctx, g); err != nil {
		return err
	}
	d, err := Decode(ctx, a.o.Verifier, a.configAt(g.Directory.GetGeneration()), g.Envelope)
	if err == nil {
		err = verifyIntent(ctx, a.o.Verifier, g.Intent, d)
	}
	return archiveOutcome(err)
}

// Preflight rejects a proposed change that would contradict the archive
// configuration before a live CAS can make the directory unusable.
func (a *ArchiveStore) Preflight(ctx context.Context, g Generation, next *margitv1.AccountDirectory) error {
	if err := a.successorConfig(g.Directory.GetGeneration(), next).match(next); err != nil {
		return fmt.Errorf("%w: %w", errProposal, err)
	}
	return a.confirmTrusted(ctx, g)
}

func (a *ArchiveStore) successorConfig(prev uint64, live *margitv1.AccountDirectory) Config {
	gen := live.GetGeneration()
	c := a.configAt(gen)

	// A client change is checked here right after its write, before the archive
	// gets the new ClientChanges. A listed change at gen or later means the list
	// already covers gen, so live must match it.
	changes := a.o.ClientChanges
	unlisted := len(changes) == 0 || changes[len(changes)-1].Generation < gen
	if unlisted && live.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS && gen-1 == prev {
		c = ClientChange{Clients: live.GetClients()}.apply(c)
	}
	return c
}

// CheckGap implements Archive.
func (a *ArchiveStore) CheckGap(ctx context.Context, from, g Generation, startGeneration uint64) error {
	prev, live := from.Directory.GetGeneration(), g.Directory
	c := a.successorConfig(prev, live)
	if err := a.checkPin(c, live, startGeneration); err != nil {
		return err
	}
	if err := a.confirmTrusted(ctx, from); err != nil {
		return err
	}
	r := &Replay{v: a.o.Verifier, c: a.configAt(prev), gen: from}
	return archiveOutcome(a.extend(ctx, r, live))
}

// checkPin checks live against c, and start against the pin.
func (a *ArchiveStore) checkPin(c Config, live *margitv1.AccountDirectory, start uint64) error {
	if start != a.o.Config.StartGeneration {
		return fmt.Errorf("%w: archive starts at generation %d, not %d", ErrConfig, a.o.Config.StartGeneration, start)
	}
	return c.match(live)
}

// replay replays the epoch from its start, with one GET and three envelope
// verifications per generation. Verified checkpoints would bound that for a new
// process, but they need a decision of their own.
func (a *ArchiveStore) replay(ctx context.Context, g Generation, start uint64) error {
	if err := a.checkPin(a.configAt(g.Directory.GetGeneration()), g.Directory, start); err != nil {
		return err
	}
	if g.Directory.GetGeneration() == start {
		return nil
	}

	b, err := a.read(ctx, start)
	if err != nil {
		return err
	}
	r, err := NewReplay(ctx, a.o.Verifier, a.o.Config, b)
	if err != nil {
		return fmt.Errorf("archive record of generation %d: %w", start, err)
	}
	return a.extend(ctx, r, g.Directory)
}

// extend moves r through the predecessor of live and checks that live follows
// it.
func (a *ArchiveStore) extend(ctx context.Context, r *Replay, live *margitv1.AccountDirectory) error {
	gen := live.GetGeneration()
	for n := r.Generation().Directory.GetGeneration() + 1; n < gen; n++ {
		b, err := a.read(ctx, n)
		if err != nil {
			return err
		}
		if err := r.Next(ctx, a.configAt(n), b); err != nil {
			return fmt.Errorf("archive record of generation %d: %w", n, err)
		}
	}

	// Until here the chain is only consistent with itself. The digest in the
	// verified live directory proves that it is the history of that directory.
	last := r.Generation()
	if err := checkSuccessor(last.Directory, live, sha512.Sum384(last.Envelope)); err != nil {
		return fmt.Errorf("live generation %d after the archive: %w", gen, err)
	}
	return nil
}

// Export implements Archive.
func (a *ArchiveStore) Export(ctx context.Context, g Generation) error {
	want, err := a.encode(g)
	if err != nil {
		return err
	}
	gen := g.Directory.GetGeneration()
	if err := ctx.Err(); err != nil {
		return archiveOutcome(err)
	}
	pctx, cancel := context.WithTimeout(ctx, requestTimeout)
	_, err = a.o.Store.Put(pctx, a.key(gen), bytes.NewReader(want), int64(len(want)), objectstore.CreateOnly())
	cancel()
	if err == nil {
		return nil
	}
	conflict := errors.Is(err, objectstore.ErrPreconditionFailed)
	if !conflict && !errors.Is(err, objectstore.ErrUnknownOutcome) {
		return fmt.Errorf("%w: export generation %d: %w", ErrArchiveUnavailable, gen, err)
	}
	// S3 maps both 409 and 412 to ErrPreconditionFailed. A competing
	// writer may still be uploading its record when we read after a 409.
	var response interface{ HTTPStatusCode() int }
	racing := errors.As(err, &response) && response.HTTPStatusCode() == http.StatusConflict
	got, readErr := a.read(ctx, gen)
	if readErr != nil {
		if (!conflict || racing) && errors.Is(readErr, objectstore.ErrNotFound) {
			return fmt.Errorf("%w: export generation %d: %w", ErrArchiveUnavailable, gen, err)
		}
		return archiveOutcome(readErr)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%w: %s", ErrArchiveConflict, a.key(gen))
	}
	return nil
}

// Confirm implements Archive.
func (a *ArchiveStore) Confirm(ctx context.Context, g Generation) error {
	want, err := a.encode(g)
	if err != nil {
		return err
	}
	gen := g.Directory.GetGeneration()
	got, err := a.read(ctx, gen)
	if err != nil {
		return archiveOutcome(err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%w: %s", ErrArchiveConflict, a.key(gen))
	}
	return nil
}

// encode returns the record of g, which must belong to the pinned epoch. It
// doesn't check the clients, because the generation that changes them is
// exported before the archive gets its new ClientChanges.
func (a *ArchiveStore) encode(g Generation) ([]byte, error) {
	d, c := g.Directory, a.o.Config
	if d.GetDirectoryId() != c.DirectoryID || d.GetEpoch() != c.Epoch || d.GetGeneration() < c.StartGeneration {
		return nil, fmt.Errorf("%w: directory %q, epoch %q, generation %d", ErrMismatch, d.GetDirectoryId(), d.GetEpoch(), d.GetGeneration())
	}
	return EncodeRecord(g)
}

// key returns the key of generation gen in the pinned epoch.
func (a *ArchiveStore) key(gen uint64) string {
	return fmt.Sprintf("accounts/%s/%s/%020d", a.o.Config.DirectoryID, a.o.Config.Epoch, gen)
}

// read returns the record of generation gen, unverified and at most one byte
// over MaxRecordSize.
func (a *ArchiveStore) read(ctx context.Context, gen uint64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	key := a.key(gen)
	o, err := a.o.Store.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("accounts: read archive record %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, MaxRecordSize+1))
	if err != nil {
		return nil, fmt.Errorf("accounts: read archive record %s: %w", key, err)
	}
	return b, nil
}

// archiveOutcome wraps err in ErrArchiveUnavailable unless err shows that a
// record is missing or wrong. An error it doesn't know, such as a failed read of
// the key set, proves nothing about a record.
func archiveOutcome(err error) error {
	if err == nil {
		return nil
	}
	for _, target := range []error{
		objectstore.ErrNotFound, signing.ErrSignature, ErrConfig, ErrMismatch,
		ErrRecord, ErrCorrupt, ErrSchemaVersion, ErrFull, ErrSuccessor, ErrIntentMismatch,
	} {
		if errors.Is(err, target) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrArchiveUnavailable, err)
}
