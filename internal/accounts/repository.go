package accounts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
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

	// ErrRollback means the live directory is older than one that the
	// Repository had already confirmed.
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
	// cache. It returns an error unless the record matches g byte for byte.
	Confirm(ctx context.Context, g Generation) error

	// Preflight confirms g and checks the proposed successor against the client history.
	// It also verifies g as CheckHistory verifies a predecessor.
	Preflight(ctx context.Context, g Generation, next *margitv1.AccountDirectory) error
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
// generation it confirmed and the archive's refusal for all its callers.
type Repository struct {
	o     Options
	audit *audit.Writer

	mu sync.Mutex

	// The latest generation this process saw confirmed in the archive. The
	// archive verified its predecessors, but only matched the bytes of its own
	// record.
	confirmed  [sha512.Size384]byte
	generation uint64
	latest     Generation

	// rejected is the first archive error that wasn't transient. It is never
	// cleared, because a new export would hide the loss of a record.
	rejected error
}

// Snapshot is a live directory that the archive has confirmed.
type Snapshot struct {
	gen     Generation
	version objectstore.Version
}

// Directory returns the directory, which the caller must not change.
func (s Snapshot) Directory() *margitv1.AccountDirectory { return s.gen.Directory }

// Change is one routine mutation of the directory.
type Change struct {
	// Mutation is a bind, a client change or a re-sign.
	Mutation margitv1.AccountMutation
	// Subject is the verified sub to bind, and empty for other mutations.
	Subject string
	// Clients is the new client set, and nil for other mutations.
	Clients *margitv1.AccountClients
}

// New returns a Repository, or ErrConfig for an invalid configuration or a
// missing archive.
func New(o Options) (*Repository, error) {
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	if o.Archive == nil {
		return nil, fmt.Errorf("%w: no archive", ErrConfig)
	}
	return &Repository{o: o, audit: audit.NewWriter(o.Store, o.Signer, o.Now)}, nil
}

// Load reads and verifies the live directory. It exports a generation that this
// process hasn't seen confirmed, which also finishes a write that stopped
// before its export. It returns ErrMissing if there is no directory, and
// ErrRollback if the directory is older than one that any call had confirmed
// before this one began.
func (r *Repository) Load(ctx context.Context) (Snapshot, error) {
	// A write that lands during the read makes its result old, but that is no
	// rollback. So the bound is taken before the read.
	highest, err := r.state()
	if err != nil {
		return Snapshot{}, err
	}
	g, version, err := r.readLive(ctx, SchemaVersion)
	if err != nil {
		return Snapshot{}, err
	}
	if err := checkRollback(g.Directory, highest); err != nil {
		return Snapshot{}, err
	}
	return r.confirm(ctx, g.Directory, g.Envelope, version)
}

// state returns the highest generation that the archive confirmed to this
// process, and the archive's permanent refusal if there is one.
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

// readLive reads and verifies the live directory, without its intent. It refuses
// a directory of another schema version. Only ReconcileFenced may pass one other
// than SchemaVersion.
func (r *Repository) readLive(ctx context.Context, schema uint32) (Generation, objectstore.Version, error) {
	b, version, err := r.get(ctx)
	if err != nil {
		return Generation{}, "", err
	}
	d, err := decodeVersion(ctx, r.o.Verifier, r.o.Config, b, schema)
	if err != nil {
		return Generation{}, "", err
	}
	return Generation{Directory: d, Envelope: b}, version, nil
}

// readIntent reads and verifies the audit intent of the verified directory d.
func (r *Repository) readIntent(ctx context.Context, d *margitv1.AccountDirectory) (*margitv1.SignedAuditEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	se, e, err := audit.Read(ctx, r.o.Store, r.o.Verifier, audit.Prefix+d.GetEventId())
	if err != nil {
		return nil, fmt.Errorf("accounts: intent of generation %d: %w", d.GetGeneration(), err)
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
func (r *Repository) Initialize(ctx context.Context, a wal.Actor) (Snapshot, error) {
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
		SchemaVersion: SchemaVersion,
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
	env, err := r.sign(ctx, a, c, d)
	if err != nil {
		return Snapshot{}, err
	}

	// A signer that the verifier doesn't trust must not publish.
	d, err = Decode(ctx, r.o.Verifier, c, env)
	if err != nil {
		return Snapshot{}, err
	}
	return r.publish(ctx, c, d, env, objectstore.CreateOnly())
}

// Replace writes the successor of cur that ch describes. A bind gets a new
// account ID, and only provisioning policy may authorize it. After a client
// change the caller needs a Repository with the new configuration. An invalid
// change is ErrIntent, and a bind that doesn't fit is also ErrFull.
func (r *Repository) Replace(ctx context.Context, a wal.Actor, cur Snapshot, ch Change) (Snapshot, error) {
	// Decoding again refuses a zero Snapshot and one of another directory, and
	// ignores changes the caller made to its copy.
	gen := cur.gen
	prev, err := Decode(ctx, r.o.Verifier, r.o.Config, gen.Envelope)
	if err != nil {
		return Snapshot{}, fmt.Errorf("current generation: %w", err)
	}
	gen.Directory = prev
	next, err := r.propose(gen, ch)
	if err != nil {
		return Snapshot{}, err
	}
	c := r.o.Config
	if cl := ch.Clients; cl != nil {
		c.BrowserClientID, c.CLIClientID, c.ForgeClientID = cl.GetBrowser(), cl.GetCli(), cl.GetForge()
	}

	if err := r.preflight(ctx, gen, next); err != nil {
		return Snapshot{}, err
	}
	env, err := r.sign(ctx, a, c, next)
	if err != nil {
		return Snapshot{}, err
	}
	next, err = VerifySuccessor(ctx, r.o.Verifier,
		Signed{Config: r.o.Config, Envelope: gen.Envelope}, Signed{Config: c, Envelope: env})
	if err != nil {
		return Snapshot{}, err
	}
	return r.publish(ctx, c, next, env, objectstore.IfMatch(cur.version))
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

	// The snapshot may come from another Repository.
	sum := sha512.Sum384(g.Envelope)
	if err := r.checkHistory(ctx, g, sum); err != nil {
		return err
	}
	r.remember(g, sum)
	return nil
}

// propose returns the successor of g that ch describes, with a placeholder for
// the event ID.
func (r *Repository) propose(g Generation, ch Change) (*margitv1.AccountDirectory, error) {
	if (ch.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND) != (ch.Subject != "") ||
		(ch.Mutation == margitv1.AccountMutation_ACCOUNT_MUTATION_SET_CLIENTS) != (ch.Clients != nil) {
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
	return d, nil
}

// sign records the intent of d, replaces the placeholder event ID in d with the
// ID of that event, and returns d signed.
func (r *Repository) sign(ctx context.Context, a wal.Actor, c Config, d *margitv1.AccountDirectory) ([]byte, error) {
	// The placeholder is as long as the real ID, so a directory that is full or
	// invalid is found here and leaves no event.
	b, err := marshal(d)
	if err == nil {
		_, err = decodeDirectory(c, b, SchemaVersion)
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
	event, err := WriteIntent(ctx, r.audit, a, in)
	if err != nil {
		return nil, err
	}

	d.EventId = event
	if i >= 0 {
		d.GetBindings()[i].EventId = event
	}
	if d.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE {
		d.InitEventId = event
	}
	return Encode(r.o.Signer, c, d)
}

// publish sends env, which holds d, once. It returns d only when the write
// landed and the archive confirmed it.
func (r *Repository) publish(ctx context.Context, c Config, d *margitv1.AccountDirectory, env []byte, cond objectstore.Condition) (Snapshot, error) {
	// A context that is already done sends no write.
	if err := ctx.Err(); err != nil {
		return Snapshot{}, fmt.Errorf("accounts: write directory: %w", err)
	}

	// Another call may have rejected the archive since the preflight. The write
	// starts at this check, so a later rejection is concurrent with it.
	highest, err := r.state()
	if err != nil {
		return Snapshot{}, err
	}

	// An object restored with the same bytes can have the same version, so the
	// CAS alone could extend a directory that was rolled back.
	if gen := d.GetGeneration(); gen <= highest {
		return Snapshot{}, fmt.Errorf("%w: generation %d proposed, and %d was confirmed", ErrConflict, gen, highest)
	}
	pctx, cancel := context.WithTimeout(ctx, requestTimeout)
	version, err := r.o.Store.Put(pctx, Key, bytes.NewReader(env), int64(len(env)), cond)
	cancel()
	if err != nil {
		version, err = r.resolve(ctx, c, d.GetGeneration(), env, err)
		if err != nil {
			return Snapshot{}, err
		}
	}
	return r.confirm(ctx, d, env, version)
}

// resolve rereads the directory once after a write of env, at generation gen,
// failed with cause. It returns the version of env if env is live.
func (r *Repository) resolve(ctx context.Context, c Config, gen uint64, env []byte, cause error) (objectstore.Version, error) {
	if !errors.Is(cause, objectstore.ErrPreconditionFailed) && !errors.Is(cause, objectstore.ErrUnknownOutcome) {
		// The store sent no request.
		return "", fmt.Errorf("accounts: write directory: %w", cause)
	}
	b, version, err := r.get(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, err)
	}

	// env has a fresh writer token, so no other writer has these bytes.
	if bytes.Equal(b, env) {
		return version, nil
	}
	d, err := Decode(ctx, r.o.Verifier, c, b)
	if err != nil {
		return "", fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, err)
	}
	if d.GetGeneration() < gen {
		return "", fmt.Errorf("%w: %w, and generation %d is live", ErrUnknownOutcome, cause, d.GetGeneration())
	}
	return "", fmt.Errorf("%w: another write is live at generation %d", ErrConflict, d.GetGeneration())
}

// confirm returns the snapshot of a verified live directory once the archive
// holds it. It skips the archive for the exact bytes confirmed last.
func (r *Repository) confirm(ctx context.Context, d *margitv1.AccountDirectory, env []byte, version objectstore.Version) (Snapshot, error) {
	sum := sha512.Sum384(env)
	g := Generation{Directory: d, Envelope: env}
	r.mu.Lock()
	rejected := r.rejected
	if r.confirmed == sum {
		g.Intent = r.latest.Intent
	}
	r.mu.Unlock()
	if rejected != nil {
		return Snapshot{}, rejected
	}
	if g.Intent != nil {
		return Snapshot{gen: g, version: version}, nil
	}

	se, err := r.readIntent(ctx, d)
	if err != nil {
		return Snapshot{}, err
	}
	g.Intent = se
	if err := r.checkHistory(ctx, g, sum); err != nil {
		return Snapshot{}, err
	}
	// The audit read or history check may have overlapped a rejection.
	if err := r.settle(d.GetGeneration(), nil); err != nil {
		return Snapshot{}, err
	}
	if err := r.settle(d.GetGeneration(), r.o.Archive.Export(ctx, g)); err != nil {
		return Snapshot{}, err
	}
	if err := r.settle(d.GetGeneration(), r.o.Archive.Confirm(ctx, g)); err != nil {
		return Snapshot{}, err
	}
	r.remember(g, sum)
	return Snapshot{gen: g, version: version}, nil
}

// checkHistory checks the archive back to the latest generation this process
// confirmed, or to the pinned start if g can't extend that one. sum is the
// SHA-384 of the envelope of g.
func (r *Repository) checkHistory(ctx context.Context, g Generation, sum [sha512.Size384]byte) error {
	gen, start := g.Directory.GetGeneration(), r.o.Config.StartGeneration
	if gen == start {
		return nil
	}
	r.mu.Lock()
	known := r.confirmed == sum
	previous := r.latest
	behind := r.generation > 0 && r.generation < gen
	r.mu.Unlock()
	if known {
		return nil
	}

	// A replay of a long epoch may never fit in a request deadline, so a pod
	// that confirmed an earlier generation replays only the later ones.
	if behind {
		return r.settle(gen, r.o.Archive.CheckGap(ctx, previous, g, start))
	}
	return r.settle(gen, r.o.Archive.CheckHistory(ctx, g, start))
}

// remember caches g, which the archive confirmed with its history. sum is the
// SHA-384 of the envelope of g.
func (r *Repository) remember(g Generation, sum [sha512.Size384]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A slow confirmation can finish after that of a later generation.
	if gen := g.Directory.GetGeneration(); gen >= r.generation {
		r.confirmed, r.generation, r.latest = sum, gen, g
	}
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
