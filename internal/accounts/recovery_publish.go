package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrParent means the last generation of the parent epoch isn't the one that
// the independent evidence names.
var ErrParent = errors.New("accounts: parent generation differs from the independent evidence")

// Recovery continues the last generation of one epoch in a new version 2 epoch.
type Recovery struct {
	// Repo has the live bucket, the signer, and the pin and clients of the parent
	// generation. Its Archive is never used, but what it already knows about the
	// parent epoch counts, as in ReconcileFenced. It also keeps a permanent refusal
	// about the new epoch, and remembers separately which records of that epoch
	// exist and which first generation the archive confirmed.
	Repo *Repository

	// From is the archive of the parent epoch, of either version. To is the
	// archive of the new epoch, from NewArchiveStoreV2. Its pin is that of Repo
	// except for a fresh epoch ULID and the generation after Parent. It lists no
	// client changes.
	From, To *ArchiveStore

	// Parent names the last generation of the parent epoch, from evidence
	// retained outside both buckets. Sha384 covers its whole signed envelope.
	Parent *margitv1.AccountEpochParent
}

// Publish replaces the live directory with the first generation of the new
// epoch, exports it and returns it once the archive holds its exact record. It
// handles only a routine recovery, in which the live directory is Parent, or
// the result of an earlier Publish.
//
// The caller must:
//
//   - Disable provisioning, and fence every writer of the live directory and the
//     archive, including operator commands, requests in flight and old archive
//     credentials. The fence stays until Publish succeeds and every pod has the
//     new pin.
//   - Meet the conditions of ReconcileFenced for From and To. New records need a
//     COMPLIANCE retention, and nothing else may use the archive Stores
//     meanwhile.
//   - Compare the result of ReconcileFenced with the independent evidence, and
//     take Parent from that evidence. Publish can't tell where Parent came from.
//   - Retain the pin of To outside both buckets before the first call. Without
//     it, nobody can finish a publication whose outcome is unknown.
//   - Stop using Repo afterwards. It still has the pin of the parent epoch.
//
// After an error the live directory may be Parent or the new generation, so the
// fence stays. Unless the archive refused for good, Publish can run again with the
// same Recovery. It then finishes a generation that landed, without signing or
// writing another one. If Parent is a client change that Publish exported, the
// ClientChanges of From can list it from then on or still leave it out.
//
// ErrArchive means an archive didn't confirm the parent or that the new epoch is
// unused, or that the new generation is live and its record isn't confirmed.
// Without ErrArchiveUnavailable it is permanent. Repo then refuses every later
// Publish, even after a repair, so another attempt needs an investigation and a
// new Repo. Check the evidence before retrying with a new Repo even after
// ErrArchiveUnavailable. A timeout can follow a refusal to overwrite a record, and
// only the old Repo remembers that the record existed.
// ErrRecordLost means that a record existed and is gone. Another attempt with a
// new Repo can write the record again and hide the loss.
// ErrArchiveConflict also means that the live directory or its intent isn't the
// one whose record an earlier Publish with Repo confirmed.
// ErrRollback means Repo knew a generation after Parent.
//
// ErrUnknownOutcome means the write may still land, or that the reread failed or
// found a directory that doesn't verify, and it then wraps that error too.
// ErrConflict means another verified directory is live, which can be that of an
// earlier Publish.
//
// Success doesn't activate anything. Only a Repository from NewV2 with the pin of
// To can load the result.
func (r Recovery) Publish(ctx context.Context, a wal.Actor) (Generation, error) {
	if err := r.check(); err != nil {
		return Generation{}, err
	}

	// An earlier refusal can be about either epoch.
	highest, err := r.Repo.state()
	if err != nil {
		return Generation{}, err
	}

	// The version is from this read, so the write can only replace these bytes.
	live, version, err := r.Repo.get(ctx)
	if err != nil {
		return Generation{}, err
	}
	recovered, err := r.inNewEpoch(ctx, live)
	if err != nil {
		return Generation{}, err
	}
	var g Generation
	if recovered {
		g, err = r.resume(ctx, live)
	} else {
		g, err = r.replace(ctx, a, live, version, highest)
	}
	if err != nil {
		return Generation{}, err
	}
	if err := r.settleNew(r.export(ctx, g)); err != nil {
		return Generation{}, err
	}
	return g, nil
}

// settleNew is Repo.settle for an archive call about the new epoch, so a permanent
// refusal also stops every later Publish with Repo. It doesn't raise the highest
// generation that Repo knows, which counts only the parent epoch.
func (r Recovery) settleNew(err error) error {
	c := r.To.o.Config
	if err != nil {
		err = fmt.Errorf("new epoch %s: %w", c.Epoch, err)
	}
	return r.Repo.settle(c.StartGeneration, err)
}

// checkNew refuses every later Publish with Repo if g, a verified generation of
// the new epoch, contradicts the one that an earlier Publish confirmed. The Intent
// of g is nil until the caller has read it.
func (r Recovery) checkNew(g Generation) error {
	return r.settleNew(r.Repo.newEpoch.checkLatest(g))
}

// inNewEpoch verifies live and reports whether it is a directory that the
// configuration of the new epoch names. A directory that is invalid, or that
// can't be part of the pinned epoch it claims, is an error, so it never passes
// for a valid one of another epoch.
func (r Recovery) inNewEpoch(ctx context.Context, live []byte) (bool, error) {
	d, err := r.Repo.verifyUnpinned(ctx, live)
	if err != nil {
		return false, err
	}

	// A conflict in either epoch is permanent even if the pin or the
	// independent evidence would also rule out this directory.
	c := r.To.o.Config
	if d.GetDirectoryId() == c.DirectoryID {
		g := Generation{Directory: d, Envelope: live}
		switch d.GetEpoch() {
		case c.Epoch:
			err = r.checkNew(g)
		case r.Parent.GetEpoch():
			err = r.Repo.checkLatest(g)
		}
		if err != nil {
			return false, err
		}
	}

	// The version and the start are known only for the two pinned epochs.
	for _, a := range []*ArchiveStore{r.From, r.To} {
		if d.GetEpoch() != a.o.Config.Epoch {
			continue
		}
		if v := d.GetSchemaVersion(); v != a.version {
			return false, fmt.Errorf("%w: %d, epoch %s has version %d", ErrSchemaVersion, v, d.GetEpoch(), a.version)
		}
		if err := a.o.Config.checkStart(d); err != nil {
			return false, err
		}
	}

	return r.To.match(c, d) == nil, nil
}

// check returns ErrConfig unless the pins and Parent describe one recovery.
func (r Recovery) check() error {
	want := r.Repo.o.Config
	if e := r.Parent.GetEpoch(); want.Epoch != e || r.From.o.Config.Epoch != e {
		return fmt.Errorf("%w: parent epoch %q isn't the pinned one", ErrConfig, e)
	}

	// Only reconciliation compares these, and resume doesn't reconcile.
	if live, archive := want.StartGeneration, r.From.o.Config.StartGeneration; live != archive {
		return fmt.Errorf("%w: parent epoch starts at generation %d for the live directory and %d for the archive", ErrConfig, live, archive)
	}
	c := r.To.o.Config
	want.Epoch, want.StartGeneration = c.Epoch, r.Parent.GetGeneration()+1
	if c != want || c.Epoch == r.Parent.GetEpoch() {
		return fmt.Errorf("%w: pin of the new epoch doesn't continue generation %d", ErrConfig, r.Parent.GetGeneration())
	}
	if r.To.version != schemaVersion2 || len(r.To.o.ClientChanges) > 0 {
		return fmt.Errorf("%w: new epoch needs an empty version %d archive", ErrConfig, schemaVersion2)
	}
	return nil
}

func (r Recovery) checkParent(g Generation) error {
	sum := sha512.Sum384(g.Envelope)
	got := &margitv1.AccountEpochParent{Epoch: g.Directory.GetEpoch(), Generation: g.Directory.GetGeneration(), Sha384: sum[:]}
	if !proto.Equal(got, r.Parent) {
		return fmt.Errorf("%w: found generation %d of epoch %s, SHA-384 %x", ErrParent, got.GetGeneration(), got.GetEpoch(), sum)
	}
	return nil
}

// parentArchive returns From, with the clients of the parent if ClientChanges
// ends before it. The parent can be a client change whose export, by an earlier
// Publish, lands at any time, so no read can tell in advance whether a replay
// will find its record.
//
// The clients are those the operator confirmed in Repo, never those in the
// record, so the replay still checks the record against them.
func (r Recovery) parentArchive() *ArchiveStore {
	a, gen, c := *r.From, r.Parent.GetGeneration(), r.Repo.o.Config
	last := a.o.Config.StartGeneration
	if n := len(a.o.ClientChanges); n > 0 {
		last = a.o.ClientChanges[n-1].Generation
	}
	if gen > last {
		a.final = ClientChange{
			Generation: gen,
			Clients:    &margitv1.AccountClients{Browser: c.BrowserClientID, Cli: c.CLIClientID, Forge: c.ForgeClientID},
		}
	}
	return &a
}

// resume verifies live, which an earlier Publish wrote. That call reconciled the
// parent before its write, so the archive holds the parent.
func (r Recovery) resume(ctx context.Context, live []byte) (Generation, error) {
	// The context is only for the parent epoch. Repo must not count a record of the
	// new one.
	parent, err := r.parentArchive().ReplayFenced(withRepository(ctx, r.Repo))
	if err := r.Repo.settle(r.Parent.GetGeneration(), err); err != nil {
		return Generation{}, fmt.Errorf("parent epoch: %w", err)
	}
	if err := r.checkParent(parent); err != nil {
		return Generation{}, err
	}
	return r.verify(ctx, parent, live)
}

// replace writes the recovered generation over live, which was read at version.
// highest is what Repo.state returned before that read.
func (r Recovery) replace(ctx context.Context, a wal.Actor, live []byte, version objectstore.Version, highest uint64) (Generation, error) {
	// Reconciliation can export live, so live is compared with the evidence
	// first.
	if sum := sha512.Sum384(live); !bytes.Equal(sum[:], r.Parent.GetSha384()) {
		return Generation{}, fmt.Errorf("%w: the live directory has SHA-384 %x", ErrParent, sum)
	}
	d, err := decodeVersion(ctx, r.Repo.o.Verifier, r.Repo.o.Config, live, r.From.version)
	if err != nil {
		return Generation{}, fmt.Errorf("parent epoch: %w", err)
	}
	cur := Generation{Directory: d, Envelope: live}
	if err := r.Repo.checkLatest(cur); err != nil {
		return Generation{}, fmt.Errorf("parent epoch: %w", err)
	}

	// The evidence can have the right digest and the wrong generation.
	if err := r.checkParent(cur); err != nil {
		return Generation{}, err
	}

	// ReconcileFenced would read the live directory again. A delayed write of an
	// earlier Publish can land in between, and only the conditional write below
	// reports that as a conflict.
	parent, err := r.parentArchive().reconcile(ctx, r.Repo, cur, highest)
	if err != nil {
		return Generation{}, fmt.Errorf("parent epoch: %w", err)
	}
	if err := r.checkParent(parent); err != nil {
		return Generation{}, err
	}

	// A record here means the epoch was used before, and the live directory was
	// restored since. A write would then leave a generation without a record.
	unused := r.checkUnused(withRepository(ctx, r.Repo.newEpoch), r.To.o.Config.StartGeneration)
	if err := r.settleNew(unused); err != nil {
		return Generation{}, err
	}
	g, err := r.propose(ctx, a, parent)
	if err != nil {
		return Generation{}, err
	}

	// A context that is already done sends no write.
	if err := ctx.Err(); err != nil {
		return Generation{}, fmt.Errorf("accounts: write directory: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, requestTimeout)
	_, err = r.Repo.o.Store.Put(pctx, Key, bytes.NewReader(g.Envelope), int64(len(g.Envelope)), objectstore.IfMatch(version))
	cancel()
	if err != nil {
		err = r.resolve(ctx, g.Envelope, err)
	}
	return g, err
}

// propose records the intent of the generation that continues parent, and
// returns that generation signed and verified.
func (r Recovery) propose(ctx context.Context, a wal.Actor, parent Generation) (Generation, error) {
	c := r.To.o.Config
	d := proto.CloneOf(parent.Directory)
	d.SchemaVersion = r.To.version
	d.WriterToken = newWriterToken()
	d.Epoch, d.Generation = c.Epoch, c.StartGeneration
	d.Mutation = margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER
	d.PreviousSha384 = nil
	d.Parent = proto.CloneOf(r.Parent)

	// The placeholder is as long as the real ID, so a parent that can't be
	// continued is found here and leaves no event.
	d.EventId = ulid.New(r.Repo.o.Now())
	b, err := marshal(d)
	if err != nil {
		return Generation{}, err
	}
	if _, err := decodeDirectory(c, b, r.To.version); err != nil {
		return Generation{}, fmt.Errorf("recovered generation: %w", err)
	}
	if err := checkRecovery(parent.Directory, d, sha512.Sum384(parent.Envelope)); err != nil {
		return Generation{}, err
	}

	d.EventId, err = WriteIntent(ctx, r.Repo.audit, a, &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    d.GetMutation(),
	})
	if err != nil {
		return Generation{}, err
	}
	env, err := encodeVersion(r.Repo.o.Signer, c, d, r.To.version)
	if err != nil {
		return Generation{}, err
	}
	return r.verify(ctx, parent, env)
}

// verify returns the generation in env with its intent. It returns an error
// unless env continues parent and its record would replay, because neither the
// live write nor the export can be undone.
func (r Recovery) verify(ctx context.Context, parent Generation, env []byte) (Generation, error) {
	c := r.To.o.Config
	d, err := verifyRecoveryVersion(ctx, r.Repo.o.Verifier,
		Signed{Config: r.Repo.o.Config, Envelope: parent.Envelope}, Signed{Config: c, Envelope: env}, r.From.version)
	if err != nil {
		return Generation{}, err
	}
	g := Generation{Directory: d, Envelope: env}
	if g.Intent, err = r.Repo.readIntent(ctx, g, r.checkNew); err != nil {
		return Generation{}, err
	}
	b, err := r.To.encode(g)
	if err != nil {
		return Generation{}, err
	}

	// The archive can have another trust set, and a replay refuses an intent that
	// only an endorsement makes valid.
	if _, err := newReplayVersion(ctx, currentKeys{r.To.o.Verifier}, c, b, r.To.version); err != nil {
		return Generation{}, fmt.Errorf("record of the recovered generation: %w", err)
	}
	return g, nil
}

// resolve rereads the live directory once after a write of env failed with
// cause. It returns nil if env is live.
func (r Recovery) resolve(ctx context.Context, env []byte, cause error) error {
	if !errors.Is(cause, objectstore.ErrPreconditionFailed) && !errors.Is(cause, objectstore.ErrUnknownOutcome) {
		// The store sent no request.
		return fmt.Errorf("accounts: write directory: %w", cause)
	}
	live, _, err := r.Repo.get(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, err)
	}
	if bytes.Equal(live, env) {
		return nil
	}
	if sum := sha512.Sum384(live); bytes.Equal(sum[:], r.Parent.GetSha384()) {
		return fmt.Errorf("%w: %w, and the parent is still live", ErrUnknownOutcome, cause)
	}
	if _, err := r.inNewEpoch(ctx, live); err != nil {
		return fmt.Errorf("%w: %w, then %w", ErrUnknownOutcome, cause, err)
	}
	return fmt.Errorf("%w: %w, and another directory is live", ErrConflict, cause)
}

// checkUnused returns an error unless the new epoch has no record from
// generation first through the second one after its start. A replay after the
// export looks no further.
func (r Recovery) checkUnused(ctx context.Context, first uint64) error {
	start := r.To.o.Config.StartGeneration

	// After the largest generation gen wraps to 0, which is below every start.
	for gen := first; gen >= start && gen-start <= 2; gen++ {
		_, err := r.To.readRetained(ctx, gen)

		// The record proves that the epoch was used even if the rest of its read
		// failed.
		if err == nil || errors.Is(err, errFound) {
			return errors.Join(fmt.Errorf("%w: new epoch already has %s", ErrArchiveConflict, r.To.key(gen)), err)
		}
		if !absent(err) {
			return archiveOutcome(err)
		}
	}
	return nil
}

// export writes the record of g, which is live, unless the archive already holds
// it. It replays the new epoch to confirm that g is all of it.
func (r Recovery) export(ctx context.Context, g Generation) error {
	// A later record would make every replay refuse the epoch or end elsewhere,
	// and the export can't be taken back.
	gen := g.Directory.GetGeneration()

	// Once a write, a 412 or a read shows that the record exists, a later read that
	// finds none is a loss, also in a later Publish with the same Repo.
	ctx = withRepository(ctx, r.Repo.newEpoch)
	if err := r.checkUnused(ctx, gen+1); err != nil {
		return err
	}

	want, err := r.To.encode(g)
	if err != nil {
		return err
	}

	// An earlier Publish may have exported g. A create-only write succeeds on top
	// of a delete marker and would hide that the record was deleted, so only a
	// key that the store reports as missing is written. The bytes of this read are
	// compared before the replay reads the key again, because that read can fail or
	// return other bytes and would hide a conflict.
	got, err := r.To.readRetained(ctx, gen)
	switch {
	case err == nil:
		if !bytes.Equal(got, want) {
			return fmt.Errorf("%w: %s", ErrArchiveConflict, r.To.key(gen))
		}
	case absent(err):
		if err := r.To.Export(ctx, g); err != nil {
			return err
		}
	default:
		return archiveOutcome(err)
	}

	// The archive held the exact record of g. The replay can still fail, and a later
	// Publish must not accept another generation then.
	if err := r.Repo.newEpoch.remember(g, sha512.Sum384(g.Envelope)); err != nil {
		return err
	}

	// Equal bytes confirm only this record. The replay reads it again to check
	// that the archive alone proves the epoch and where it ends. It compares that
	// record with g before it reads a key or the next record, because a failure of
	// either would hide a conflict.
	last, err := r.To.replayToEnd(ctx, g)
	if err != nil {
		return err
	}
	return r.To.checkSame(last, g)
}
