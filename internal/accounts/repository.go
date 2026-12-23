package accounts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Key is the key of the live directory.
const Key = "auth/accounts"

// requestTimeout bounds each request for the live directory, its audit intent or
// an archive record. A hung write leaves time for the reread, and a hung read
// ends even if the caller sets no deadline.
const requestTimeout = 10 * time.Second

var (
	// ErrMissing means there is no live directory. Only Initialize creates one.
	ErrMissing = errors.New("accounts: no directory")

	// ErrConflict means the live directory isn't the one the write was to
	// replace, so the write can no longer land. It may have landed before a
	// later one, so the caller looks for its binding with Load.
	ErrConflict = errors.New("accounts: directory changed")

	// ErrUnknownOutcome means a write was sent, and the reread couldn't show
	// whether it landed. It may still land.
	ErrUnknownOutcome = errors.New("accounts: outcome unknown")

	// ErrRollback means the live directory is older than a generation that the
	// Repository had already confirmed or found in the archive.
	// Initialize in version 2 also returns it for a missing directory whose first
	// generation is archived.
	ErrRollback = errors.New("accounts: directory generation went back")

	// ErrArchive means the archive didn't confirm the live generation, so
	// nothing may use or replace it. A write that returns it may have landed.
	ErrArchive = errors.New("accounts: generation not confirmed in the archive")

	// ErrArchiveUnavailable means a transient failure, such as an outage or a
	// done context, kept the archive from answering. An Archive never returns
	// it for a record that is missing or differs.
	ErrArchiveUnavailable = errors.New("accounts: archive unavailable")
)

// Generation is one verified generation of the directory and its verified audit
// intent.
type Generation struct {
	Directory *margitv1.AccountDirectory
	// Envelope is the exact live object that holds Directory.
	Envelope []byte
	Intent   *margitv1.SignedAuditEvent
}

// An invalid proposal says nothing about the health of committed evidence.
var errProposal = errors.New("accounts: proposed client set contradicts archive configuration")

// Archive keeps the recovery copy of each committed generation, outside the
// live bucket. Its methods wrap ErrArchiveUnavailable for a transient failure.
// After any other error the Repository refuses every generation until the
// process restarts.
//
// The Repository passes a context from withRepository to every method, so a
// decorator must pass its context on. An implementation that ignores it doesn't
// tell the Repository about the records it found before a failure, and can't tell
// a lost record from one that never existed.
type Archive interface {
	// CheckHistory reads the records from startGeneration through the
	// predecessor of g. It returns an error unless every one exists, the first
	// starts the epoch, and every step through g is a valid successor of
	// the preceding directory. The live directory anchors the digest chain.
	// This does not authorize retired keys for live use. The record of g
	// itself may be missing.
	//
	// Initialize calls it with a proposed first generation that has no Envelope or
	// Intent yet. It must refuse a directory that Export would refuse for its pin
	// or schema version.
	CheckHistory(ctx context.Context, g Generation, startGeneration uint64) error

	// CheckGap is CheckHistory for a caller that already checked the history of
	// from. That history excludes from itself, so CheckGap checks it as
	// Preflight does, then checks every step from there through g.
	CheckGap(ctx context.Context, from, g Generation, startGeneration uint64) error

	// Export creates the record of g and never overwrites one. It succeeds if
	// the archive already holds the same record.
	Export(ctx context.Context, g Generation) error

	// Confirm reads the record of g from the archive on every call, without a
	// cache. It returns an error unless the record matches g byte for byte. A
	// missing record is objectstore.ErrNotFound. That error is marked as a loss if
	// the Repository knew the record before the read, and as an existing record if
	// the read found one and failed later.
	Confirm(ctx context.Context, g Generation) error

	// Preflight confirms g and checks the proposed successor against the client history.
	// It also verifies g as CheckHistory verifies a predecessor.
	Preflight(ctx context.Context, g Generation, next *margitv1.AccountDirectory) error
}

// recordFinder is the extra method that NewV2 needs from an Archive.
type recordFinder interface {
	// HasRecord reports whether the archive holds anything at the key of
	// generation gen. It reads the archive on every call, and fails as the
	// methods of Archive do. A missing record that the Repository already knew is
	// an error.
	HasRecord(ctx context.Context, gen uint64) (bool, error)
}

// Options are the dependencies of a Repository. All are required.
type Options struct {
	// Store holds the live directory and the audit log. It must not retry a Put.
	Store interface {
		objectstore.Getter
		objectstore.Putter
	}
	Signer   Signer
	Verifier interface {
		Verifier
		audit.Verifier
	}
	Archive Archive
	Config  Config
	Now     func() time.Time
}

// Repository reads and writes the live directory. Initialize and Replace make
// one attempt, and the caller decides whether to try again from a new Load. The
// caller sets the deadline of every call, which GetOrBind also bounds itself. It
// is safe for concurrent use.
//
// A process shares one Repository, because the Repository remembers the highest
// generation it confirmed or found in the archive, and the archive's refusal, for
// all its callers.
type Repository struct {
	o     Options
	audit *audit.Writer

	// schema is the only directory version that the Repository reads or writes.
	schema uint32

	// finder is nil in version 1, which has no check for a later generation or for
	// a hidden record before an export.
	finder recordFinder

	mu sync.Mutex

	// latest is the latest generation this process saw confirmed in the archive.
	// The archive verified its predecessors, but only matched the bytes of its own
	// record. confirmed is the SHA-384 of its envelope, or zero once the archive
	// turned out to hold a later generation.
	confirmed [sha512.Size384]byte
	latest    Generation

	// generation is the highest one this process confirmed or found in the archive.
	// It never goes down, and it is above that of latest while the later one isn't
	// confirmed. No older live directory may be used or replaced.
	generation uint64

	// rejected is the first archive error that wasn't transient. It is never
	// cleared, because a new export would hide the loss of a record.
	rejected error

	// newEpoch remembers what Recovery.Publish learned about the epoch it starts.
	// Its generation is the highest one found or exported, so a retry can tell a lost
	// record from one that never existed. Its latest is the first generation once the
	// archive held that exact record, so a retry refuses another one. It is apart
	// because the fields of this Repository are about the parent epoch.
	newEpoch *Repository
}

// Snapshot is a live directory that the archive has confirmed.
type Snapshot struct {
	gen     Generation
	version objectstore.Version
}

// Directory returns the directory, which the caller must not change.
func (s Snapshot) Directory() *margitv1.AccountDirectory { return s.gen.Directory }

// Evidence names the generation in the form that Recovery.Parent takes. s must
// come from a successful call.
func (s Snapshot) Evidence() *margitv1.AccountEpochParent {
	sum := sha512.Sum384(s.gen.Envelope)
	return &margitv1.AccountEpochParent{Epoch: s.gen.Directory.GetEpoch(), Generation: s.gen.Directory.GetGeneration(), Sha384: sum[:]}
}

// Change is one routine mutation of the directory.
type Change struct {
	// Mutation is a bind, a client change or a re-sign, and in version 2 also a
	// suspension or a reactivation.
	Mutation margitv1.AccountMutation
	// Subject is the verified sub to bind, and empty for other mutations.
	Subject string
	// Clients is the new client set, and nil for other mutations.
	Clients *margitv1.AccountClients
	// AccountID is the account to suspend or reactivate, and empty for other
	// mutations.
	AccountID string
	// Suspension is the event ID of the suspension that a reactivation lifts, and
	// empty for other mutations.
	Suspension string
}

// New returns a Repository for version 1 directories, or ErrConfig for an invalid
// configuration or a missing archive.
func New(o Options) (*Repository, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if o.Archive == nil {
		return nil, fmt.Errorf("%w: no archive", ErrConfig)
	}
	return &Repository{
		o: o, audit: audit.NewWriter(o.Store, o.Signer, o.Now), schema: SchemaVersion, newEpoch: &Repository{},
	}, nil
}

// NewV2 is New for version 2 directories. The caller selects the version, and no
// method converts a directory or accepts one of the other version. The archive
// must come from NewArchiveStoreV2. One without a HasRecord method is ErrConfig.
//
// Only a suspension or a reactivation by Replace changes a state record. The
// Repository doesn't enforce a suspension, so Lookup and GetOrBind return the ID
// of a suspended account too.
func NewV2(o Options) (*Repository, error) {
	r, err := New(o)
	if err != nil {
		return nil, err
	}
	finder, ok := o.Archive.(recordFinder)
	if !ok {
		return nil, fmt.Errorf("%w: archive can't look for a later generation", ErrConfig)
	}
	r.schema, r.finder = schemaVersion2, finder
	return r, nil
}

// Load reads and verifies the live directory. It exports a generation that this
// process hasn't seen confirmed, which also finishes a write that stopped
// before its export. It returns ErrMissing if there is no directory, and
// ErrRollback if the directory is older than one that any call had confirmed or
// found in the archive before this one began.
//
// In version 2 it first looks in the archive for a generation after one that this
// process hasn't seen confirmed, and returns ErrRollback if the live directory
// doesn't catch up with it. If the archive lost the next generation but holds the
// one after it, r refuses every generation for good.
func (r *Repository) Load(ctx context.Context) (Snapshot, error) {
	ctx = withRepository(ctx, r)
	g, version, err := r.readCurrent(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	if r.finder != nil && !r.isConfirmed(g.Envelope) {
		// Each pass needs a later live generation, so this ends unless writers keep
		// overtaking it until ctx is done.
		for {
			later, v, err := r.findLater(ctx, g.Directory.GetGeneration())
			if err != nil {
				return Snapshot{}, err
			}
			if later == nil {
				break
			}
			g, version = *later, v
		}
	}
	return r.confirm(ctx, g.Directory, g.Envelope, version)
}

// readCurrent is readLive for the version of r. It returns ErrRollback if the
// directory is older than the highest generation that r knew before the read.
func (r *Repository) readCurrent(ctx context.Context) (Generation, objectstore.Version, error) {
	// A write that lands during the read makes its result old, but that is no
	// rollback. So the bound is taken before the read.
	highest, err := r.state()
	if err != nil {
		return Generation{}, "", err
	}
	g, version, err := r.readLive(ctx, r.schema)
	if err != nil {
		return Generation{}, "", err
	}
	if err := checkRollback(g.Directory, highest); err != nil {
		return Generation{}, "", err
	}
	return g, version, nil
}

// state returns the highest generation that this process confirmed or found in
// the archive, and the archive's permanent refusal if there is one.
func (r *Repository) state() (highest uint64, rejected error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.generation, r.rejected
}

func checkRollback(d *margitv1.AccountDirectory, highest uint64) error {
	if gen := d.GetGeneration(); gen < highest {
		return fmt.Errorf("%w: from %d to %d", ErrRollback, highest, gen)
	}
	return nil
}

// checkArchiveEnd returns an error if r knows a generation after end, the last one
// that the archive holds now. The archive then lost a record.
func (r *Repository) checkArchiveEnd(end uint64) error {
	highest, err := r.state()
	if err == nil && highest > end {
		err = fmt.Errorf("%w: the archive ends at generation %d, but it held generation %d before", objectstore.ErrNotFound, end, highest)
	}
	return err
}

// isConfirmed reports whether env is the envelope confirmed last.
func (r *Repository) isConfirmed(env []byte) bool {
	sum := sha512.Sum384(env)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.confirmed == sum
}

// findLater returns nil if the archive has no record at the two generations after
// gen. Otherwise it reads the live directory once more and returns it, or
// ErrRollback if it isn't later than gen or is older than another generation r
// knows. A record is written only after its generation was live, so an older live
// directory was put back. See docs/adr/0083-account-suspension.md.
func (r *Repository) findLater(ctx context.Context, gen uint64) (*Generation, objectstore.Version, error) {
	if r.finder == nil {
		return nil, "", nil
	}
	found, err := r.isArchived(ctx, gen+1)
	if err != nil || !found {
		return nil, "", err
	}

	// The record already proves that gen is old, so readCurrent refuses gen and
	// everything before it.
	live, version, err := r.readCurrent(ctx)
	if err != nil {
		return nil, "", err
	}
	return &live, version, nil
}

// isArchived reports whether the archive holds a record of generation gen. If it
// holds only the one after gen, the record of gen was lost, and r refuses every
// generation for good. A new record of gen would hide that loss.
//
// It misses a record further on, as ArchiveStore.checkEnd does. gen is 0 if the
// caller looks for a successor of the largest generation, which can't exist.
func (r *Repository) isArchived(ctx context.Context, gen uint64) (bool, error) {
	if gen == 0 {
		return false, nil
	}
	found, err := r.hasRecord(ctx, gen)
	if err != nil || found || gen == math.MaxUint64 {
		return found, err
	}
	next, err := r.hasRecord(ctx, gen+1)
	if err != nil || !next {
		return false, err
	}

	// Other writers may have archived both since the first lookup. A writer
	// archives gen before it replaces it, so a second absence is a loss. r knows
	// the later record by now, so hasRecord returns that loss as an error.
	if _, err := r.hasRecord(ctx, gen); err != nil {
		return false, err
	}
	return true, nil
}

// hasRecord reports whether the archive holds a record of generation gen, and
// raises the highest known generation to gen if it does. The record of the latest
// confirmed generation must also still match.
func (r *Repository) hasRecord(ctx context.Context, gen uint64) (bool, error) {
	r.mu.Lock()
	latest := r.latest
	r.mu.Unlock()

	var (
		found = true
		err   error
	)
	if latest.Directory != nil && latest.Directory.GetGeneration() == gen {
		err = r.o.Archive.Confirm(ctx, latest)
	} else {
		found, err = r.finder.HasRecord(ctx, gen)
	}
	if err := r.settle(gen, err); err != nil {
		return false, err
	}
	if found {
		r.raise(gen)
	}
	return found, nil
}

// raise raises the highest known generation to gen, which the archive holds, and
// drops the cached confirmation of an earlier one. The raised generation also
// keeps a confirmation still in progress from caching an earlier one again. It
// leaves latest alone, so checkHistory can still extend it.
//
// Archive methods call it through withRepository, so r.mu must not be held during
// an archive call.
func (r *Repository) raise(gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation < gen {
		r.confirmed, r.generation = [sha512.Size384]byte{}, gen
	}
}

// readLive reads and verifies the live directory, without its intent. It refuses
// a directory of another schema version, and one that contradicts the latest
// confirmed generation. Only ReconcileFenced may pass a schema other than
// r.schema.
func (r *Repository) readLive(ctx context.Context, schema uint32) (Generation, objectstore.Version, error) {
	b, version, err := r.get(ctx)
	if err != nil {
		return Generation{}, "", err
	}
	g, err := r.decodeLive(ctx, r.o.Config, Generation{Envelope: b}, schema)
	if err != nil {
		return Generation{}, "", err
	}
	return g, version, nil
}

// verifyUnpinned verifies either known version before the caller checks the pin.
// A signed replacement can contradict a confirmed envelope even when the
// version, starting mutation or clients would rule it out.
func (r *Repository) verifyUnpinned(ctx context.Context, env []byte) (*margitv1.AccountDirectory, error) {
	b, err := verifyEnvelope(ctx, r.o.Verifier, env)
	if err != nil {
		return nil, err
	}
	d, err := decodeUnpinned(b, r.schema)
	if errors.Is(err, ErrSchemaVersion) {
		other := uint32(schemaVersion2)
		if r.schema == schemaVersion2 {
			other = SchemaVersion
		}
		d, err = decodeUnpinned(b, other)
	}
	return d, err
}

// decodeLive returns a generation only if it verifies against c and schema.
// A contradiction also returns an error, but resolve still needs the verified
// generation to decide whether an outstanding write can land.
func (r *Repository) decodeLive(ctx context.Context, c Config, g Generation, schema uint32) (Generation, error) {
	d, err := r.verifyUnpinned(ctx, g.Envelope)
	if err != nil {
		return Generation{}, err
	}
	g.Directory = d
	var refused error
	if d.GetDirectoryId() == c.DirectoryID && d.GetEpoch() == c.Epoch {
		refused = r.checkLatest(g)
	}
	if v := d.GetSchemaVersion(); v != schema {
		return Generation{}, errors.Join(fmt.Errorf("%w: %d", ErrSchemaVersion, v), refused)
	}
	if err := c.match(d); err != nil {
		return Generation{}, errors.Join(err, refused)
	}
	return g, refused
}

// readIntent compares the signed event with the one confirmed in g's epoch
// before MatchIntent can reject it for proposing a different write.
func (r *Repository) readIntent(ctx context.Context, g Generation, check func(Generation) error) (*margitv1.SignedAuditEvent, error) {
	d := g.Directory
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	se, e, err := audit.Read(ctx, r.o.Store, r.o.Verifier, audit.Prefix+d.GetEventId())
	if err != nil {
		return nil, fmt.Errorf("accounts: intent of generation %d: %w", d.GetGeneration(), err)
	}
	g.Intent = se
	if err := check(g); err != nil {
		return nil, err
	}
	if err := MatchIntent(e, d); err != nil {
		return nil, err
	}
	return se, nil
}

// Initialize creates the empty first generation that the configuration pins. It
// returns ErrConflict if a directory exists.
// If the initial history check rejects the generation, Initialize writes
// nothing. A later archive error can leave the live directory committed,
// so retain the recovery pin until the outcome is confirmed.
//
// In version 2 it returns ErrRollback if the archive holds the first generation,
// because the live directory was then lost and needs a recovery. If the first
// record is gone, and r knew it or a later one or the archive holds the second, r
// refuses every generation for good.
func (r *Repository) Initialize(ctx context.Context, a wal.Actor) (Snapshot, error) {
	ctx = withRepository(ctx, r)

	// The create-only write decides. This read only keeps a repeated
	// initialization out of the audit log.
	switch _, _, err := r.get(ctx); {
	case err == nil:
		return Snapshot{}, fmt.Errorf("%w: already initialized", ErrConflict)
	case !errors.Is(err, ErrMissing):
		return Snapshot{}, err
	}

	c := r.o.Config
	event := ulid.New(r.o.Now())
	d := &margitv1.AccountDirectory{
		SchemaVersion: r.schema,
		WriterToken:   newWriterToken(),
		DirectoryId:   c.DirectoryID,
		Epoch:         c.Epoch,
		Generation:    1,
		InitEventId:   event,
		EventId:       event,
		Issuer:        c.Issuer,
		Clients:       &margitv1.AccountClients{Browser: c.BrowserClientID, Cli: c.CLIClientID, Forge: c.ForgeClientID},
		Mutation:      margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE,
	}

	// The next archive call comes after the live write, when a refusal would leave
	// a directory that can never be exported. r.checkHistory skips the first
	// generation, so this asks the archive itself.
	err := r.o.Archive.CheckHistory(ctx, Generation{Directory: d}, c.StartGeneration)
	if err := r.settle(d.GetGeneration(), err); err != nil {
		return Snapshot{}, err
	}
	if err := r.checkNeverArchived(ctx, d.GetGeneration()); err != nil {
		return Snapshot{}, err
	}
	env, err := r.sign(ctx, a, c, d)
	if err != nil {
		return Snapshot{}, err
	}

	// A signer that the verifier doesn't trust must not publish.
	d, err = decodeVersion(ctx, r.o.Verifier, c, env, r.schema)
	if err != nil {
		return Snapshot{}, err
	}
	s, _, err := r.publish(ctx, c, d, env, objectstore.CreateOnly())
	return s, err
}

// checkNeverArchived returns an error if the archive holds generation first, which
// Initialize is about to create after it found no live directory, or if the
// archive lost it.
func (r *Repository) checkNeverArchived(ctx context.Context, first uint64) error {
	if r.finder == nil {
		return nil
	}
	found, err := r.isArchived(ctx, first)
	if err != nil || !found {
		return err
	}

	// Another pod may have initialized since the first read.
	switch _, _, err := r.get(ctx); {
	case err == nil:
		return fmt.Errorf("%w: already initialized", ErrConflict)
	case !errors.Is(err, ErrMissing):
		return err
	}
	return fmt.Errorf("%w: no live directory, and generation %d is already archived", ErrRollback, first)
}

// Replace writes the successor of cur that ch describes. A bind gets a new
// account ID, and only provisioning policy may authorize it. After a client
// change the caller needs a Repository with the new configuration. An invalid
// change is ErrIntent, and a bind that doesn't fit is also ErrFull. If cur has
// another envelope or intent than r confirmed for its generation, r refuses every
// generation for good.
//
// A suspension or a reactivation needs a version 2 Repository and an actor with a
// token ID. It is also ErrState if the state of the account in cur isn't the one
// it changes. The caller authorizes the actor against cur, because Replace only
// records who acted.
//
// In version 2 it sends nothing if the archive holds the successor of cur. The
// result is then ErrConflict, or ErrRollback if the live directory is no later
// than cur or older than another generation r knows. If that successor is gone,
// and r knew it or a later generation or the archive holds the one after it, r
// refuses every generation for good. It does the same if the record of the latest
// generation it confirmed is that successor and has changed.
func (r *Repository) Replace(ctx context.Context, a wal.Actor, cur Snapshot, ch Change) (Snapshot, error) {
	next, _, err := r.replaceWithEvent(ctx, a, cur, ch)
	return next, err
}

// replaceWithEvent is Replace, and also returns the event ID of the proposed generation if
// it sent the write. An empty ID proves that it sent none, even if it recorded an
// intent.
func (r *Repository) replaceWithEvent(ctx context.Context, a wal.Actor, cur Snapshot, ch Change) (Snapshot, string, error) {
	ctx = withRepository(ctx, r)

	// Decoding again refuses a zero Snapshot and one of another directory, and
	// ignores changes the caller made to its copy.
	gen, err := r.decodeLive(ctx, r.o.Config, cur.gen, r.schema)
	if err != nil {
		return Snapshot{}, "", fmt.Errorf("current generation: %w", err)
	}
	next, err := r.propose(gen, ch)
	if err != nil {
		return Snapshot{}, "", err
	}
	c := r.o.Config
	if cl := ch.Clients; cl != nil {
		c.BrowserClientID, c.CLIClientID, c.ForgeClientID = cl.GetBrowser(), cl.GetCli(), cl.GetForge()
	}

	if err := r.preflight(ctx, gen, next); err != nil {
		return Snapshot{}, "", err
	}
	env, err := r.sign(ctx, a, c, next)
	if err != nil {
		return Snapshot{}, "", err
	}
	next, err = verifySuccessorVersion(ctx, r.o.Verifier,
		Signed{Config: r.o.Config, Envelope: gen.Envelope}, Signed{Config: c, Envelope: env}, r.schema)
	if err != nil {
		return Snapshot{}, "", err
	}
	s, sent, err := r.publish(ctx, c, next, env, objectstore.IfMatch(cur.version))
	if !sent {
		return Snapshot{}, "", err
	}
	return s, next.GetEventId(), err
}

// preflight checks that the archive holds g and its history before a write
// replaces g.
func (r *Repository) preflight(ctx context.Context, g Generation, next *margitv1.AccountDirectory) error {
	// The confirmation cached by Load doesn't count here. A lost record must
	// stop the next generation, or the archive would have a gap.
	// So must one that the archive can't verify, or no pod could load the next.
	err := r.o.Archive.Preflight(ctx, g, next)
	if errors.Is(err, errProposal) {
		return fmt.Errorf("%w: %w", ErrIntent, err)
	}
	if err := r.settle(g.Directory.GetGeneration(), err); err != nil {
		return err
	}

	// Preflight verified only g, and this process may not know its history.
	sum := sha512.Sum384(g.Envelope)
	if err := r.checkHistory(ctx, g, sum); err != nil {
		return err
	}

	// A restored copy of g can have the version of the original, so the CAS alone
	// could extend it and drop what later generations bound or suspended.
	gen := g.Directory.GetGeneration()
	later, _, err := r.findLater(ctx, gen)
	if err != nil {
		return err
	}
	if later != nil {
		return fmt.Errorf("%w: generation %d is live, not %d", ErrConflict, later.Directory.GetGeneration(), gen)
	}
	return r.remember(g, sum)
}

// propose returns the successor of g that ch describes, with a placeholder for
// the event ID.
func (r *Repository) propose(g Generation, ch Change) (*margitv1.AccountDirectory, error) {
	if (ch.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND) != (ch.Subject != "") ||
		(ch.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS) != (ch.Clients != nil) ||
		(ch.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE) != (ch.Suspension != "") ||
		changesState(ch.Mutation) != (ch.AccountID != "") {
		return nil, fmt.Errorf("%w: fields don't fit %s", ErrIntent, ch.Mutation)
	}
	now := r.o.Now()
	sum := sha512.Sum384(g.Envelope)
	d := proto.CloneOf(g.Directory)
	d.WriterToken = newWriterToken()
	d.Generation = g.Directory.GetGeneration() + 1
	d.EventId = ulid.New(now)
	d.Mutation = ch.Mutation
	d.PreviousSha384 = sum[:]
	d.Parent = nil
	if ch.Clients != nil {
		d.Clients = proto.CloneOf(ch.Clients)
	}
	if ch.Subject != "" {
		i, found := findBinding(d.GetBindings(), ch.Subject)
		if found {
			return nil, fmt.Errorf("%w: subject is already bound", ErrIntent)
		}
		d.Bindings = slices.Insert(d.GetBindings(), i, &margitv1.AccountBinding{
			Subject: ch.Subject, AccountId: ulid.New(now), EventId: d.GetEventId(),
		})
	}
	if changesState(ch.Mutation) {
		if err := applyStateChange(d, ch, now); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// sign records the intent of d, replaces the placeholder event ID in d with the
// ID of that event, and returns d signed.
func (r *Repository) sign(ctx context.Context, a wal.Actor, c Config, d *margitv1.AccountDirectory) ([]byte, error) {
	// The placeholder is as long as the real ID, so a directory that is full or
	// invalid is found here and leaves no event.
	b, err := marshal(d)
	if err == nil {
		_, err = decodeDirectory(c, b, r.schema)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIntent, err)
	}

	in := &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    d.GetMutation(),
	}
	i := slices.IndexFunc(d.GetBindings(), func(b *margitv1.AccountBinding) bool { return b.GetEventId() == d.GetEventId() })
	if i >= 0 {
		in.Issuer = d.GetIssuer()
		in.Subject, in.AccountId = d.GetBindings()[i].GetSubject(), d.GetBindings()[i].GetAccountId()
	}
	j := slices.IndexFunc(d.GetStates(), func(s *margitv1.AccountState) bool { return s.GetEventId() == d.GetEventId() })
	if j >= 0 {
		in.AccountId = d.GetStates()[j].GetAccountId()
	}
	event, err := WriteIntent(ctx, r.audit, a, in)
	if err != nil {
		return nil, err
	}

	d.EventId = event
	if i >= 0 {
		d.GetBindings()[i].EventId = event
	}
	if j >= 0 {
		d.GetStates()[j].EventId = event
	}
	if d.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE {
		d.InitEventId = event
	}
	return encodeVersion(r.o.Signer, c, d, r.schema)
}

// publish sends env, which holds d, once. It returns d only when the write
// landed and the archive confirmed it. It also reports whether it sent the write,
// and false proves that env can never land.
func (r *Repository) publish(ctx context.Context, c Config, d *margitv1.AccountDirectory, env []byte, cond objectstore.Condition) (Snapshot, bool, error) {
	// A context that is already done sends no write.
	if err := ctx.Err(); err != nil {
		return Snapshot{}, false, fmt.Errorf("accounts: write directory: %w", err)
	}

	// Another call may have rejected the archive or found a later generation since
	// the preflight. The write starts at this check, so whatever another call finds
	// later is concurrent with it.
	highest, err := r.state()
	if err != nil {
		return Snapshot{}, false, err
	}

	// An object restored with the same bytes can have the same version, so the
	// CAS alone could extend a directory that was rolled back.
	if gen := d.GetGeneration(); gen <= highest {
		return Snapshot{}, false, fmt.Errorf("%w: generation %d proposed, and %d was already confirmed or archived", ErrConflict, gen, highest)
	}
	pctx, cancel := context.WithTimeout(ctx, requestTimeout)
	version, err := r.o.Store.Put(pctx, Key, bytes.NewReader(env), int64(len(env)), cond)
	cancel()
	if err != nil {
		if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
			// The store sent no request.
			return Snapshot{}, false, fmt.Errorf("accounts: write directory: %w", err)
		}
		version, err = r.resolve(ctx, c, d.GetGeneration(), env, err)
		if err != nil {
			return Snapshot{}, true, err
		}
	}
	s, err := r.confirm(ctx, d, env, version)
	return s, true, err
}

// resolve rereads the directory once after a write of env, at generation gen,
// failed with cause. It returns the version of env if env is live.
func (r *Repository) resolve(ctx context.Context, c Config, gen uint64, env []byte, cause error) (objectstore.Version, error) {
	b, version, err := r.get(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, err)
	}

	// env has a fresh writer token, so no other writer has these bytes.
	if bytes.Equal(b, env) {
		return version, nil
	}
	g, refused := r.decodeLive(ctx, c, Generation{Envelope: b}, r.schema)
	d := g.Directory
	if d == nil {
		return "", fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, refused)
	}

	if d.GetGeneration() < gen {
		return "", errors.Join(fmt.Errorf("%w: %w, and generation %d is live", ErrUnknownOutcome, cause, d.GetGeneration()), refused)
	}
	return "", errors.Join(fmt.Errorf("%w: another write is live at generation %d", ErrConflict, d.GetGeneration()), refused)
}

// confirm returns the snapshot of a verified live directory once the archive
// holds it. It skips the archive for the exact bytes confirmed last.
func (r *Repository) confirm(ctx context.Context, d *margitv1.AccountDirectory, env []byte, version objectstore.Version) (Snapshot, error) {
	sum := sha512.Sum384(env)
	g := Generation{Directory: d, Envelope: env}
	r.mu.Lock()
	err := r.checkLatestLocked(g)
	if r.confirmed == sum {
		g.Intent = r.latest.Intent
	}
	r.mu.Unlock()
	if err != nil {
		return Snapshot{}, err
	}
	if g.Intent != nil {
		return Snapshot{gen: g, version: version}, nil
	}

	se, err := r.readIntent(ctx, g, r.checkLatest)
	if err != nil {
		return Snapshot{}, err
	}
	g.Intent = se
	if err := r.checkHistory(ctx, g, sum); err != nil {
		return Snapshot{}, err
	}
	if err := r.confirmRecord(ctx, g); err != nil {
		return Snapshot{}, err
	}
	if err := r.remember(g, sum); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{gen: g, version: version}, nil
}

// confirmRecord returns nil once the archive holds the record of g, which it
// exports if r doesn't know of one.
func (r *Repository) confirmRecord(ctx context.Context, g Generation) error {
	gen := g.Directory.GetGeneration()

	// On S3 a create-only write succeeds on top of a delete marker and would hide
	// that the record was deleted, so only an absent record is exported. The first
	// read also compares the bytes, because a second one can fail or find another
	// record, and that would hide a conflict. A known record that is gone isn't
	// absent but lost.
	if r.finder != nil {
		if err := r.o.Archive.Confirm(ctx, g); !absent(err) {
			return r.settle(gen, err)
		}
	}

	// The archive reads so far may have overlapped a rejection, or another call
	// that found or exported the record.
	highest, err := r.state()
	if err != nil {
		return err
	}

	// If this process already knows that the record exists, exporting it again
	// would hide that it was lost.
	if gen > highest {
		if err := r.settle(gen, r.o.Archive.Export(ctx, g)); err != nil {
			return err
		}
	}
	return r.settle(gen, r.o.Archive.Confirm(ctx, g))
}

// checkHistory checks the archive back to the latest generation this process
// confirmed, or to the pinned start if g can't extend that one. sum is the
// SHA-384 of the envelope of g. It refuses a g that contradicts the latest one.
func (r *Repository) checkHistory(ctx context.Context, g Generation, sum [sha512.Size384]byte) error {
	gen, start := g.Directory.GetGeneration(), r.o.Config.StartGeneration
	r.mu.Lock()
	err := r.checkLatestLocked(g)
	known := r.confirmed == sum
	previous := r.latest
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if known || gen == start {
		return nil
	}
	from := previous.Directory.GetGeneration()
	behind := from > 0 && from < gen

	// A replay of a long epoch may never fit in a request deadline, so a pod
	// that confirmed an earlier generation replays only the later ones.
	if behind {
		return r.settle(gen, r.o.Archive.CheckGap(ctx, previous, g, start))
	}
	return r.settle(gen, r.o.Archive.CheckHistory(ctx, g, start))
}

// checkLatest rejects the archive for good if g contradicts the latest generation
// this process confirmed. At the same generation the envelopes and the intents
// must be equal, and at an adjacent one the later must be the successor of the
// earlier. The archive never replaces a record, so both can't be genuine
// otherwise. It returns every earlier rejection too. g must be verified and
// name the same directory ID and epoch. Its Intent is nil until the caller has
// read it, and only the envelopes are compared then.
func (r *Repository) checkLatest(g Generation) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkLatestLocked(g)
}

// checkLatestLocked is checkLatest for a caller that holds r.mu.
func (r *Repository) checkLatestLocked(g Generation) error {
	if r.rejected != nil || r.latest.Directory == nil {
		return r.rejected
	}
	var err error
	gen, latest := g.Directory.GetGeneration(), r.latest.Directory.GetGeneration()
	switch gen {
	case latest:
		// The envelope names only the ID of its intent, so two signed intents with
		// other administrators can fit the same one.
		if !bytes.Equal(r.latest.Envelope, g.Envelope) || g.Intent != nil && !proto.Equal(r.latest.Intent, g.Intent) {
			err = ErrArchiveConflict
		}
	case latest + 1:
		err = checkSuccessor(r.latest.Directory, g.Directory, sha512.Sum384(r.latest.Envelope))
	case latest - 1:
		err = checkSuccessor(g.Directory, r.latest.Directory, sha512.Sum384(g.Envelope))
	}
	if err != nil {
		r.rejected = fmt.Errorf("%w: generation %d contradicts generation %d, confirmed before: %w", ErrArchive, gen, latest, err)
	}
	return r.rejected
}

// remember caches g, which the archive confirmed with its history. sum is the
// SHA-384 of the envelope of g. It fails if a concurrent call confirmed a
// generation that contradicts g.
func (r *Repository) remember(g Generation, sum [sha512.Size384]byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkLatestLocked(g); err != nil {
		return err
	}

	// A slow confirmation can finish after a later generation is confirmed or
	// found.
	if gen := g.Directory.GetGeneration(); gen >= r.generation {
		r.confirmed, r.generation, r.latest = sum, gen, g
	}
	return nil
}

// settle returns the outcome of an archive call for generation gen that
// returned err. A call that succeeded still fails if the archive was rejected
// while it ran.
func (r *Repository) settle(gen uint64, err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		err = fmt.Errorf("%w: generation %d: %w", ErrArchive, gen, err)
		if r.rejected == nil && !errors.Is(err, ErrArchiveUnavailable) {
			r.rejected = err
		}
	}
	if r.rejected != nil {
		return r.rejected
	}
	return err
}

// get reads the live object, unverified and at most one byte over MaxSize.
func (r *Repository) get(ctx context.Context) ([]byte, objectstore.Version, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	o, err := r.o.Store.Get(ctx, Key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil, "", ErrMissing
	}
	if err != nil {
		return nil, "", fmt.Errorf("accounts: read directory: %w", err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, MaxSize+1))
	if err != nil {
		return nil, "", fmt.Errorf("accounts: read directory: %w", err)
	}
	return b, o.Version, nil
}

func newWriterToken() []byte {
	b := make([]byte, writerTokenSize)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(b)
	return b
}
