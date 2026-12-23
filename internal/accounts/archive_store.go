package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"math"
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

// ErrRecordLost means the archive has no record at a key that is known to have
// had one. Either the archive refused an export with a 412, or ClientChanges
// lists the record or a later one, or the Repository or Recovery.Publish knew the
// record, or a later one, before the read. The records of an epoch have no gaps.
// An error without it doesn't show that no record existed.
var ErrRecordLost = errors.New("accounts: archive record lost")

// ClientChange is a past change of the client set within the pinned epoch.
type ClientChange struct {
	// Generation is the first generation with Clients.
	Generation uint64
	Clients    *margitv1.AccountClients
}

// ArchiveOptions are the dependencies of an ArchiveStore.
type ArchiveOptions struct {
	// Store is the backup bucket, with credentials of its own. It must not be
	// the live bucket, and it must not retry a Put. A Get that does more after the
	// bucket returned the object must call RecordFound first.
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
// Repository from NewV2 needs such an archive, and one from New refuses it.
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
	return archiveOutcome(a.extend(ctx, r, g))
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

	b, err := a.readHistory(ctx, start, g)
	if err != nil {
		return err
	}
	r, err := newReplayVersion(ctx, a.o.Verifier, a.o.Config, b, a.version)
	if err != nil {
		return fmt.Errorf("archive record of generation %d: %w", start, err)
	}
	return a.extend(ctx, r, g)
}

// readHistory checks the predecessor digest before a key lookup can fail in
// either the first snapshot or a later delta.
func (a *ArchiveStore) readHistory(ctx context.Context, gen uint64, live Generation) ([]byte, error) {
	b, err := a.read(ctx, gen)
	if err != nil {
		return nil, err
	}
	if err := a.checkBytes(gen, b, []Generation{live}); err != nil {
		return nil, err
	}
	return b, nil
}

// extend moves r through the predecessor of live and checks that live follows
// it.
func (a *ArchiveStore) extend(ctx context.Context, r *Replay, live Generation) error {
	gen := live.Directory.GetGeneration()
	for n := r.Generation().Directory.GetGeneration() + 1; n < gen; n++ {
		b, err := a.readHistory(ctx, n, live)
		if err != nil {
			return err
		}
		if err := r.Next(ctx, a.configAt(n), b); err != nil {
			return fmt.Errorf("archive record of generation %d: %w", n, err)
		}
	}

	// A matching digest alone doesn't prove the live mutation was valid.
	last := r.Generation()
	if err := checkSuccessor(last.Directory, live.Directory, sha512.Sum384(last.Envelope)); err != nil {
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
	return a.replayToEnd(ctx, Generation{})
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
// What repo already knows counts too. ErrRollback means the live directory is
// older than a generation that repo confirmed or found, and objectstore.ErrNotFound
// that the archive lost such a generation. ErrArchiveConflict also means that the
// archive holds another record than the one repo confirmed.
//
// The version of a decides how the live directory is decoded, whichever version
// repo has. A live directory of another version is ErrSchemaVersion.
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
//
// repo remembers every record found on the way, even if ReconcileFenced fails, and
// from then on refuses an older live directory. Once the live directory and its
// intent are verified for the pin of a, any failure that isn't
// ErrArchiveUnavailable makes repo refuse every generation for good. The one
// exception is a live directory that is only old. Success counts as a
// confirmation by repo, which then refuses another envelope of that generation.
func (a *ArchiveStore) ReconcileFenced(ctx context.Context, repo *Repository) (Generation, error) {
	highest, err := repo.state()
	if err != nil {
		return Generation{}, err
	}
	live, _, err := repo.readLive(ctx, a.version)
	if err != nil {
		return Generation{}, err
	}
	return a.reconcile(ctx, repo, live, highest)
}

// reconcile is ReconcileFenced for a live directory that the caller has read,
// verified with the configuration of repo and the version of a, and passed to
// repo.checkLatest. live has no Intent yet. highest is what repo.state returned
// before that read.
func (a *ArchiveStore) reconcile(ctx context.Context, repo *Repository, live Generation, highest uint64) (Generation, error) {
	gen := live.Directory.GetGeneration()
	c := a.successorConfig(gen-1, live.Directory)
	if err := a.checkPin(c, live.Directory, repo.o.Config.StartGeneration); err != nil {
		return Generation{}, err
	}

	// Only after checkPin do the generations of a and repo mean the same.
	if err := checkRollback(live.Directory, highest); err != nil {
		return Generation{}, err
	}
	var err error
	if live.Intent, err = repo.readIntent(ctx, live, repo.checkLatest); err != nil {
		return Generation{}, err
	}
	last, err := a.reconcileArchive(withRepository(ctx, repo), repo, c, live)
	if err := repo.settle(gen, err); err != nil {
		return Generation{}, err
	}

	// An older live directory says nothing against the archive, so repo can use
	// the last generation once that is live again.
	if err := a.checkSame(last, live); err != nil {
		return Generation{}, err
	}
	if err := repo.remember(live, sha512.Sum384(live.Envelope)); err != nil {
		return Generation{}, err
	}
	return last, nil
}

// reconcileArchive compares the archive with live and with what repo knows, and
// exports live if only its record is missing. It returns the last archived
// generation, which is later than live if live is only old. c is the
// configuration that live must match.
func (a *ArchiveStore) reconcileArchive(ctx context.Context, repo *Repository, c Config, live Generation) (Generation, error) {
	// A replaced archive can agree with a replaced live directory. The replay
	// can't tell, and an outage in it would hide the difference, so this is first.
	repo.mu.Lock()
	confirmed := repo.latest
	repo.mu.Unlock()
	if confirmed.Directory != nil {
		if err := a.Confirm(ctx, confirmed); err != nil {
			return Generation{}, err
		}
	}

	r, err := a.replayEpoch(ctx, live)
	if err != nil {
		return Generation{}, archiveOutcome(err)
	}

	// The replay refused a live directory more than one generation ahead.
	last, gen := r.Generation(), live.Directory.GetGeneration()
	end := last.Directory.GetGeneration()
	if end < gen {
		last, err = a.exportSuccessor(ctx, repo, r, c, live)
	} else {
		err = archiveOutcome(a.checkEnd(ctx, end+1))
	}
	if err != nil {
		return Generation{}, err
	}
	if end > gen {
		return last, nil
	}
	if err := a.checkSame(last, live); err != nil {
		return Generation{}, err
	}
	return last, repo.checkArchiveEnd(gen)
}

// exportSuccessor exports live if it is a valid successor of the last record in
// r, and returns the last generation of a new replay. c is the configuration that
// live must match.
func (a *ArchiveStore) exportSuccessor(ctx context.Context, repo *Repository, r *Replay, c Config, live Generation) (Generation, error) {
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

	// The replay after the export looks for a record at gen+2, so this does too,
	// while a refusal can still leave no record.
	for _, n := range []uint64{gen, gen + 1} {
		if err := a.checkEnd(ctx, n); err != nil {
			return Generation{}, archiveOutcome(err)
		}
	}

	// Exporting a record that repo already knew about would hide that it was lost.
	if err := repo.checkArchiveEnd(gen - 1); err != nil {
		return Generation{}, err
	}
	if err := a.Export(ctx, live); err != nil {
		return Generation{}, err
	}

	exported := *a
	if c != a.configAt(gen) {
		exported.o.ClientChanges = append(slices.Clip(a.o.ClientChanges), ClientChange{Generation: gen, Clients: live.Directory.GetClients()})
	}
	return exported.replayToEnd(ctx, live)
}

// checkLive returns an error if the archived generation g contradicts the verified
// directory live, which must have the same record at the same generation, and
// follow the generation before it. A zero live contradicts nothing.
func (a *ArchiveStore) checkLive(g, live Generation) error {
	// The generation before that of a zero live would wrap to the largest one.
	if live.Directory == nil {
		return nil
	}
	switch gen := live.Directory.GetGeneration(); g.Directory.GetGeneration() {
	case gen:
		return a.checkSame(g, live)
	case gen - 1:
		if err := checkSuccessor(g.Directory, live.Directory, sha512.Sum384(g.Envelope)); err != nil {
			return fmt.Errorf("live generation %d after the archive: %w", gen, err)
		}
	}
	return nil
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

// replayToEnd replays the epoch, checks its end and returns the last generation.
// live is as in replayEpoch.
func (a *ArchiveStore) replayToEnd(ctx context.Context, live Generation) (Generation, error) {
	r, err := a.replayEpoch(ctx, live)
	if err != nil {
		return Generation{}, archiveOutcome(err)
	}
	last := r.Generation()
	if err := a.checkEnd(ctx, last.Directory.GetGeneration()+1); err != nil {
		return Generation{}, archiveOutcome(err)
	}
	return last, nil
}

// replayEpoch replays the epoch up to the first generation without a record. The
// caller checks with checkEnd that the epoch really ends there.
//
// It returns an error as soon as the records contradict the verified directory
// live, which is zero if there is none to compare, or the generation that the
// Repository of ctx confirmed last. The next read, of a record or of a
// verification key, can fail, and that would hide the contradiction.
func (a *ArchiveStore) replayEpoch(ctx context.Context, live Generation) (*Replay, error) {
	repo, hasRepo := ctx.Value(repositoryKey{}).(*Repository)
	known := []Generation{live}
	if hasRepo && repo != nil {
		repo.mu.Lock()
		known = append(known, repo.latest)
		repo.mu.Unlock()
	}
	start := a.o.Config.StartGeneration
	b, err := a.readRetained(ctx, start)
	if err != nil {
		return nil, err
	}
	if err := a.checkBytes(start, b, known); err != nil {
		return nil, err
	}
	r, err := newReplayVersion(ctx, currentKeys{a.o.Verifier}, a.o.Config, b, a.version)
	if err != nil {
		return nil, fmt.Errorf("archive record of generation %d: %w", start, err)
	}
	for n := start + 1; ; n++ {
		if err := a.checkLive(r.Generation(), live); err != nil {
			return nil, err
		}
		if hasRepo && repo != nil {
			if err := repo.checkLatest(r.Generation()); err != nil {
				return nil, err
			}
		}

		// n wrapped, so the last record has the largest generation.
		if n == 0 {
			return r, nil
		}
		b, err := a.readRetained(ctx, n)
		if absent(err) {
			// Only the record of the live generation itself can still be unexported.
			if gen := live.Directory.GetGeneration(); gen > n {
				return nil, fmt.Errorf("%w: the archive ends at generation %d, and generation %d is live: %w", ErrSuccessor, n-1, gen, objectstore.ErrNotFound)
			}
			// A listed change proves the record existed, even if a key outage
			// would prevent replay of the live generation before export.
			if ch := a.o.ClientChanges; len(ch) > 0 && ch[len(ch)-1].Generation >= n {
				return nil, fmt.Errorf("%w: %w: archive ends before generation %d, but the clients changed at %d", ErrRecordLost, ErrMismatch, n, ch[len(ch)-1].Generation)
			}
			return r, nil
		}
		if err != nil {
			return nil, err
		}
		if err := a.checkBytes(n, b, known); err != nil {
			return nil, err
		}
		if err := r.Next(ctx, a.configAt(n), b); err != nil {
			return nil, fmt.Errorf("archive record of generation %d: %w", n, err)
		}
	}
}

// checkBytes returns an error if b, the unverified record of generation gen,
// contradicts one of the verified generations in known. It needs no verification
// key, because b must have the exact bytes of a known generation, or the envelope
// digest that the generation after it names. Zero generations are skipped.
func (a *ArchiveStore) checkBytes(gen uint64, b []byte, known []Generation) error {
	for _, g := range known {
		if g.Directory == nil {
			continue
		}
		switch g.Directory.GetGeneration() {
		case gen:
			want, err := a.encode(g)
			if err != nil {
				return err
			}
			if !bytes.Equal(b, want) {
				return fmt.Errorf("%w: %s", ErrArchiveConflict, a.key(gen))
			}
		case gen + 1:
			rec, err := decodeRecord(b, a.version)
			if err != nil {
				return fmt.Errorf("archive record of generation %d: %w", gen, err)
			}

			// If a delta doesn't rebuild an envelope with the digest it states, the
			// replay refuses it before it reads a key.
			digest := rec.delta.GetSha384()
			if rec.delta == nil {
				sum := sha512.Sum384(rec.snapshot)
				digest = sum[:]
			}
			if !bytes.Equal(digest, g.Directory.GetPreviousSha384()) {
				return fmt.Errorf("%w: generation %d doesn't follow archive record %d", ErrSuccessor, gen+1, gen)
			}
		}
	}
	return nil
}

// checkEnd refuses an epoch that ends before generation gen, which has no
// record, if there is evidence of a later one. It finds a gap of one record. A
// longer gap or a lost tail needs evidence from outside the archive. gen is 0 if
// the last record has the largest generation, and nothing can follow that one.
//
// Every writer must be fenced since gen was found absent. Otherwise both records
// can land in between, and that is no gap.
func (a *ArchiveStore) checkEnd(ctx context.Context, gen uint64) error {
	if gen == 0 || gen == math.MaxUint64 {
		return nil
	}
	_, err := a.readRetained(ctx, gen+1)
	if absent(err) {
		return nil
	}
	if err != nil && !errors.Is(err, errFound) {
		return err
	}

	// The later record proves the gap even if the rest of its read failed.
	return errors.Join(fmt.Errorf("%w: archive record of generation %d, but %d exists", objectstore.ErrNotFound, gen, gen+1), err)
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
		reportFound(ctx, gen)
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
	if conflict && !racing {
		reportFound(ctx, gen)
	}
	got, readErr := a.read(ctx, gen)
	if readErr != nil {
		if (!conflict || racing) && absent(readErr) {
			return fmt.Errorf("%w: export generation %d: %w", ErrArchiveUnavailable, gen, err)
		}

		// Only a 412 is left here, and it proves that the record existed.
		if absent(readErr) {
			readErr = fmt.Errorf("%w: %w", ErrRecordLost, readErr)
		}
		return archiveOutcome(readErr)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%w: %s", ErrArchiveConflict, a.key(gen))
	}
	return nil
}

// ExportMissing is Export for a caller that must check the bucket before it adds a
// record. If the record exists, it compares it as Confirm does, and neither calls
// check nor writes. A write there could replace a record that is lost right after
// the read.
func (a *ArchiveStore) ExportMissing(ctx context.Context, g Generation, check func(context.Context) error) error {
	if err := a.Confirm(ctx, g); !absent(err) {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	// Another load can confirm the record while the bucket check runs.
	if err := a.Confirm(ctx, g); !absent(err) {
		return err
	}
	// If that load overtook the read itself, only a fresh read can tell
	// whether the record was lost.
	if isKnown(ctx, g.Directory.GetGeneration()) {
		return a.Confirm(ctx, g)
	}
	return a.Export(ctx, g)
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

// HasRecord reports whether the archive holds an object at the key of generation
// gen, without checking what it is. Its errors are those of Archive. A record that
// the Store refuses, such as one behind a delete marker, is an error and not an
// absence. So is a missing record that the calling Repository already knew, which
// is objectstore.ErrNotFound.
func (a *ArchiveStore) HasRecord(ctx context.Context, gen uint64) (bool, error) {
	_, err := a.read(ctx, gen)
	if absent(err) {
		return false, nil
	}
	return err == nil, archiveOutcome(err)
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
	// Another call can create and confirm the record while the request is in
	// flight, so only what was known before it makes an absence a loss.
	known := isKnown(ctx, gen)
	rec := &recordRead{gen: gen}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, recordKey{}, rec), requestTimeout)
	defer cancel()
	key := a.key(gen)
	o, err := a.o.Store.Get(ctx, key, "")
	if err != nil {
		if errors.Is(err, ErrRetention) {
			RecordFound(ctx)
		}
		switch {
		case rec.found:
			err = fmt.Errorf("%w: %w", errFound, err)
		case known && errors.Is(err, objectstore.ErrNotFound):
			err = fmt.Errorf("%w: %w", ErrRecordLost, err)
		}
		return nil, fmt.Errorf("accounts: read archive record %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()

	// The record exists even if its body can't be read or a later step fails.
	RecordFound(ctx)
	b, err := io.ReadAll(io.LimitReader(o.Body, MaxRecordSize+1))
	if err != nil {
		return nil, fmt.Errorf("accounts: read archive record %s: %w: %w", key, errFound, err)
	}
	return b, nil
}

// errFound means that a read of a record failed, but still proves that the record
// exists.
var errFound = errors.New("record exists")

// absent reports whether err, from read, says that there is no record and nothing
// shows that there ever was one.
func absent(err error) bool {
	return errors.Is(err, objectstore.ErrNotFound) && !errors.Is(err, ErrRecordLost) && !errors.Is(err, errFound)
}

type (
	repositoryKey struct{}
	recordKey     struct{}

	// recordRead is one request for the record of generation gen.
	recordRead struct {
		gen   uint64
		found bool
	}
)

// RecordFound reports that the bucket returned the record that an ArchiveStore
// asked for with ctx. A Store calls it from Get before any further step that can
// hang or fail, such as a lookup of the retention. The Repository then stops
// using earlier generations at once. It confirms nothing about the record, and
// does nothing with any other context.
func RecordFound(ctx context.Context) {
	if rec, ok := ctx.Value(recordKey{}).(*recordRead); ok {
		rec.found = true
		reportFound(ctx, rec.gen)
	}
}

// withRepository returns a context that shares what r knows about the archive with
// an ArchiveStore. r learns of each record as soon as the bucket shows that it
// exists. That is before the rest of the operation, which can fail or take long,
// and before the record is verified. The absence of a record that r already knew
// is a loss. A context passes through decorators of the Archive.
func withRepository(ctx context.Context, r *Repository) context.Context {
	return context.WithValue(ctx, repositoryKey{}, r)
}

func reportFound(ctx context.Context, gen uint64) {
	if r, ok := ctx.Value(repositoryKey{}).(*Repository); ok {
		r.raise(gen)
	}
}

// isKnown reports whether the Repository of ctx confirmed or found the record of
// generation gen or a later one.
func isKnown(ctx context.Context, gen uint64) bool {
	r, ok := ctx.Value(repositoryKey{}).(*Repository)
	if !ok {
		return false
	}
	highest, _ := r.state()
	return gen <= highest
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
		ErrArchiveConflict,
	} {
		if errors.Is(err, target) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrArchiveUnavailable, err)
}
