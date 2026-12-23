package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrArchiveConflict means the archive holds other bytes at the key of a
// generation.
var ErrArchiveConflict = errors.New("accounts: archive holds another record")

// ErrRetention means the archive returned a record without showing an unexpired
// COMPLIANCE retention for it, or hides the record behind a delete marker. A
// Store wraps it when its Get refuses such a record, but not when it failed to
// look up the retention.
var ErrRetention = errors.New("accounts: archive record not under retention")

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

	// version is the schema version of every directory and record in the epoch.
	version uint32

	// final is the client set of the last generation, if its Generation is set. It
	// comes after every listed change. A replay checks a record there against it,
	// but unlike a listed change it doesn't show that the record exists.
	final ClientChange
}

var _ Archive = (*ArchiveStore)(nil)

// NewArchiveStore returns an ArchiveStore for an epoch of version 1 directories,
// or ErrConfig if the pin is invalid or the client changes are invalid or out of
// order. Its methods refuse a generation or record of another version.
func NewArchiveStore(o ArchiveOptions) (*ArchiveStore, error) {
	return newArchiveStoreVersion(o, RecordSchemaVersion)
}

// NewArchiveStoreV2 is NewArchiveStore for an epoch of version 2 directories.
// The caller selects the version, and no method infers it from the buckets. A
// Repository still reads and writes version 1, so the result only serves direct
// calls and ReconcileFenced until a recovery can start a version 2 epoch.
func NewArchiveStoreV2(o ArchiveOptions) (*ArchiveStore, error) {
	return newArchiveStoreVersion(o, schemaVersion2)
}

func newArchiveStoreVersion(o ArchiveOptions, version uint32) (*ArchiveStore, error) {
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
	return &ArchiveStore{o: o, version: version}, nil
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
	if ch := a.final; ch.Generation > 0 && ch.Generation <= gen {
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
	d, err := decodeVersion(ctx, a.o.Verifier, a.configAt(g.Directory.GetGeneration()), g.Envelope, a.version)
	if err == nil {
		err = verifyIntent(ctx, a.o.Verifier, g.Intent, d)
	}
	return archiveOutcome(err)
}

// Preflight rejects a proposed change that would contradict the archive
// configuration before a live CAS can make the directory unusable.
func (a *ArchiveStore) Preflight(ctx context.Context, g Generation, next *margitv1.AccountDirectory) error {
	if err := a.match(a.successorConfig(g.Directory.GetGeneration(), next), next); err != nil {
		return fmt.Errorf("%w: %w", errProposal, err)
	}
	return a.confirmTrusted(ctx, g)
}

// match checks d against c and the version of the epoch.
func (a *ArchiveStore) match(c Config, d *margitv1.AccountDirectory) error {
	if err := c.match(d); err != nil {
		return err
	}
	if v := d.GetSchemaVersion(); v != a.version {
		return fmt.Errorf("%w: %d, archive has version %d", ErrSchemaVersion, v, a.version)
	}
	return nil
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
	r := &Replay{v: a.o.Verifier, c: a.configAt(prev), gen: from, version: a.version}
	return archiveOutcome(a.extend(ctx, r, live))
}

// checkPin checks live against c and the version of the epoch, and start against
// the pin.
func (a *ArchiveStore) checkPin(c Config, live *margitv1.AccountDirectory, start uint64) error {
	if start != a.o.Config.StartGeneration {
		return fmt.Errorf("%w: archive starts at generation %d, not %d", ErrConfig, a.o.Config.StartGeneration, start)
	}
	return a.match(c, live)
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
	r, err := newReplayVersion(ctx, a.o.Verifier, a.o.Config, b, a.version)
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

// retentionReporter is a Store whose Get refuses an object without an unexpired
// COMPLIANCE retention.
type retentionReporter interface {
	// RetainedUntil returns the end of the retention of the object that the last
	// successful Get returned.
	RetainedUntil() time.Time
}

// currentKeys refuses an intent signed by a revoked key even if an endorsement
// lists it, which Verify accepts.
type currentKeys struct{ Verifier }

// Verify implements audit.Verifier.
func (v currentKeys) Verify(ctx context.Context, _ string, msg []byte, sigs []*margitv1.Signature) error {
	return v.VerifyTrusted(ctx, msg, sigs)
}

// ReplayFenced replays the pinned epoch offline, from its start through the
// first generation without a record, and returns the last one before that. It
// only reads the archive. After any error it returns no generation.
//
// The caller must fence every writer of the directory and the archive first,
// and make no other call on the archive's Store meanwhile. The Store's Get must
// refuse an object without an unexpired COMPLIANCE retention. A Store without a
// RetainedUntil() time.Time method, which reports that retention, is ErrConfig.
// Every signature must be by a key that the Verifier trusts now.
//
// The result alone never permits a restore or new bindings. A lost or hidden
// last record looks like the end of the epoch, a live generation can be missing
// its export, and the parent of a recovered epoch isn't checked, which takes
// VerifyRecoveryFromV1 or VerifyRecoveryFromV2. The caller must still reconcile
// the result with the live directory and independently retained evidence, as ADR
// 0079 requires.
func (a *ArchiveStore) ReplayFenced(ctx context.Context) (Generation, error) {
	r, err := a.replayEpoch(ctx)
	if err != nil {
		return Generation{}, archiveOutcome(err)
	}
	return r.Generation(), nil
}

// ReconcileFenced replays the pinned epoch as ReplayFenced does and compares the
// result with the live directory that repo reads. It succeeds in two cases and
// returns the live generation, which the archive then holds.
//
//   - The last record matches the live directory and its intent byte for byte.
//   - The live directory is the verified routine successor of the last record. It
//     exports that generation, then replays the epoch again to check the result.
//
// Every other state is an error and writes nothing. ErrMissing means there is no
// live directory, ErrSuccessor that it is older than the archive or doesn't
// follow it, and ErrArchiveConflict that the two differ at one generation. It
// never writes to the live bucket and never starts an epoch.
//
// The version of a decides how the live directory is decoded, although the other
// methods of repo use version 1. A live directory of another version is
// ErrSchemaVersion.
//
// The conditions of ReplayFenced apply until ReconcileFenced returns, and the
// archive bucket must put a COMPLIANCE retention on new records. repo must have
// the pin of a, or the result is ErrConfig or ErrMismatch, and the clients the
// operator confirmed for the live directory. If an unexported live generation
// changes the clients, ClientChanges must leave it out until ReconcileFenced has
// exported it, and list it from then on.
//
// Success alone doesn't permit new bindings. ReconcileFenced looks for records
// only at the two generations after the one it returns, so it misses one further
// on. If the archive lost its last records and the live directory was rolled
// back to match, the two still agree. Only evidence retained outside both
// buckets shows that the history is complete, as ADR 0079 requires.
func (a *ArchiveStore) ReconcileFenced(ctx context.Context, repo *Repository) (Generation, error) {
	live, _, err := repo.readLive(ctx, a.version)
	if err != nil {
		return Generation{}, err
	}
	return a.reconcile(ctx, repo, live)
}

// reconcile is ReconcileFenced for a live directory that the caller has read and
// verified with the configuration of repo and the version of a. live has no
// Intent yet.
func (a *ArchiveStore) reconcile(ctx context.Context, repo *Repository, live Generation) (Generation, error) {
	c := a.successorConfig(live.Directory.GetGeneration()-1, live.Directory)
	if err := a.checkPin(c, live.Directory, repo.o.Config.StartGeneration); err != nil {
		return Generation{}, err
	}
	var err error
	if live.Intent, err = repo.readIntent(ctx, live.Directory); err != nil {
		return Generation{}, err
	}
	r, err := a.replayEpoch(ctx)
	if err != nil {
		return Generation{}, archiveOutcome(err)
	}

	last := r.Generation()
	if live.Directory.GetGeneration()-1 == last.Directory.GetGeneration() {
		if last, err = a.exportSuccessor(ctx, r, c, live); err != nil {
			return Generation{}, err
		}
	}
	if err := a.checkSame(last, live); err != nil {
		return Generation{}, err
	}
	return last, nil
}

// exportSuccessor exports live if it is a valid successor of the last record in
// r, and returns the last generation of a new replay. c is the configuration that
// live must match.
func (a *ArchiveStore) exportSuccessor(ctx context.Context, r *Replay, c Config, live Generation) (Generation, error) {
	gen := live.Directory.GetGeneration()
	b, err := a.encode(live)
	if err != nil {
		return Generation{}, err
	}

	// The Repository also accepts an endorsed intent by a revoked key, which a
	// replay refuses, so the record must replay before it is written for good.
	if err := r.Next(ctx, c, b); err != nil {
		return Generation{}, archiveOutcome(fmt.Errorf("live generation %d after the archive: %w", gen, err))
	}

	// The first replay found no record at gen+1. This looks one further, as the
	// replay after the export will, while a refusal can still leave no record.
	if err := a.checkEnd(ctx, gen+1); err != nil {
		return Generation{}, archiveOutcome(err)
	}
	if err := a.Export(ctx, live); err != nil {
		return Generation{}, err
	}

	exported := *a
	if c != a.configAt(gen) {
		exported.o.ClientChanges = append(slices.Clip(a.o.ClientChanges), ClientChange{Generation: gen, Clients: live.Directory.GetClients()})
	}
	return exported.ReplayFenced(ctx)
}

// checkSame returns an error unless the archive's last generation is the live
// one, with the same record.
func (a *ArchiveStore) checkSame(last, live Generation) error {
	gen, liveGen := last.Directory.GetGeneration(), live.Directory.GetGeneration()
	if gen != liveGen {
		return fmt.Errorf("%w: the archive ends at generation %d, and generation %d is live", ErrSuccessor, gen, liveGen)
	}
	got, err := a.encode(last)
	if err != nil {
		return err
	}
	want, err := a.encode(live)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%w: %s differs from the live directory", ErrArchiveConflict, a.key(gen))
	}
	return nil
}

func (a *ArchiveStore) replayEpoch(ctx context.Context) (*Replay, error) {
	start := a.o.Config.StartGeneration
	b, err := a.readRetained(ctx, start)
	if err != nil {
		return nil, err
	}
	r, err := newReplayVersion(ctx, currentKeys{a.o.Verifier}, a.o.Config, b, a.version)
	if err != nil {
		return nil, fmt.Errorf("archive record of generation %d: %w", start, err)
	}
	for n := start + 1; ; n++ {
		b, err := a.readRetained(ctx, n)
		if errors.Is(err, objectstore.ErrNotFound) {
			return r, a.checkEnd(ctx, n)
		}
		if err != nil {
			return nil, err
		}
		if err := r.Next(ctx, a.configAt(n), b); err != nil {
			return nil, fmt.Errorf("archive record of generation %d: %w", n, err)
		}
	}
}

// checkEnd refuses an epoch that ends before generation gen, which has no
// record, if there is evidence of a later one. It finds a gap of one record. A
// longer gap or a lost tail needs evidence from outside the archive.
func (a *ArchiveStore) checkEnd(ctx context.Context, gen uint64) error {
	if ch := a.o.ClientChanges; len(ch) > 0 && ch[len(ch)-1].Generation >= gen {
		return fmt.Errorf("%w: archive ends before generation %d, but the clients changed at %d", ErrMismatch, gen, ch[len(ch)-1].Generation)
	}
	_, err := a.readRetained(ctx, gen+1)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: archive record of generation %d, but %d exists", objectstore.ErrNotFound, gen, gen+1)
}

// readRetained is read for a record that must still be under retention.
func (a *ArchiveStore) readRetained(ctx context.Context, gen uint64) ([]byte, error) {
	st, ok := a.o.Store.(retentionReporter)
	if !ok {
		return nil, fmt.Errorf("%w: archive store doesn't report retention", ErrConfig)
	}
	b, err := a.read(ctx, gen)
	if err != nil {
		return nil, err
	}
	if until := st.RetainedUntil(); !until.After(time.Now()) {
		return nil, fmt.Errorf("%w: generation %d, retained until %s", ErrRetention, gen, until.UTC().Format(time.RFC3339))
	}
	return b, nil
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

// encode returns the record of g, which must belong to the pinned epoch and have
// its version. It doesn't check the clients, because the generation that changes
// them is exported before the archive gets its new ClientChanges.
func (a *ArchiveStore) encode(g Generation) ([]byte, error) {
	d, c := g.Directory, a.o.Config
	if d.GetDirectoryId() != c.DirectoryID || d.GetEpoch() != c.Epoch || d.GetGeneration() < c.StartGeneration {
		return nil, fmt.Errorf("%w: directory %q, epoch %q, generation %d", ErrMismatch, d.GetDirectoryId(), d.GetEpoch(), d.GetGeneration())
	}
	return encodeRecordVersion(g, a.version)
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
		ErrRecord, ErrCorrupt, ErrSchemaVersion, ErrFull, ErrSuccessor, ErrIntentMismatch, ErrRetention,
	} {
		if errors.Is(err, target) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrArchiveUnavailable, err)
}
