package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// RecordSchemaVersion is the schema version of the records that EncodeRecord,
// NewReplay and NewArchiveStore use, and so the only one in a live archive. A
// record has the schema version of the directory it describes.
const RecordSchemaVersion = SchemaVersion

const (
	// MaxRecordSize bounds an encoded archive record. The largest one holds a
	// full signed directory and its intent.
	MaxRecordSize = MaxSize + maxIntentSize + 1<<10

	// maxIntentSize is the limit Spec 11 sets for a signed audit event.
	maxIntentSize = 64 << 10

	// maxDeltaSize bounds an encoded delta. The issuer, the clients, a binding or
	// a state record and the signatures at their limits take about 16 KiB.
	maxDeltaSize = 32 << 10
)

// ErrRecord means an archive record isn't canonical, or doesn't rebuild the
// directory it describes.
var ErrRecord = errors.New("accounts: invalid archive record")

// EncodeRecord returns the canonical archive record of g. The first generation
// of an epoch is a full snapshot, and every other one is a delta. The caller
// verifies g first. EncodeRecord checks no signatures, and only refuses a g
// whose parts don't belong together, whose directory isn't version 1 or whose
// directory has state records.
func EncodeRecord(g Generation) ([]byte, error) {
	return encodeRecordVersion(g, RecordSchemaVersion)
}

func encodeRecordVersion(g Generation, version uint32) ([]byte, error) {
	d := g.Directory
	directory, sigs, err := decodeEnvelope(g.Envelope)
	if err != nil {
		return nil, err
	}
	if err := checkCanonical(directory, d); err != nil {
		return nil, fmt.Errorf("envelope holds another directory: %w", err)
	}

	// decodeRecord doesn't look inside a snapshot, and a delta leaves out the
	// state records, so it can't catch these.
	if v := d.GetSchemaVersion(); v != version {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if err := checkStates(d); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRecord, err)
	}
	if err := matchSignedIntent(g.Intent, d); err != nil {
		return nil, err
	}

	r := &margitv1.AccountArchiveRecord{SchemaVersion: version}
	if r.Intent, err = marshal(g.Intent); err != nil {
		return nil, err
	}
	if startsEpoch(d) {
		r.Snapshot = g.Envelope
	} else if r.Delta, err = encodeDelta(g.Envelope, d, sigs); err != nil {
		return nil, err
	}
	b, err := marshal(r)
	if err != nil {
		return nil, err
	}

	// A record that no reader accepts must not reach the archive.
	if _, err := decodeRecord(b, version); err != nil {
		return nil, err
	}
	return b, nil
}

func startsEpoch(d *margitv1.AccountDirectory) bool {
	m := d.GetMutation()
	return m == margitv1.AccountMutation_ACCOUNT_MUTATION_INITIALIZE || m == margitv1.AccountMutation_ACCOUNT_MUTATION_RECOVER
}

func encodeDelta(env []byte, d *margitv1.AccountDirectory, sigs []*margitv1.Signature) ([]byte, error) {
	sum := sha512.Sum384(env)
	delta := &margitv1.AccountArchiveDelta{Header: proto.CloneOf(d), Signatures: sigs, Sha384: sum[:]}
	delta.Header.Bindings, delta.Header.States = nil, nil

	// Only a bind has a binding with the latest event, and only a suspension or a
	// reactivation has a state record with it.
	for _, b := range d.GetBindings() {
		if b.GetEventId() == d.GetEventId() {
			delta.Inserted = b
		}
	}
	for _, s := range d.GetStates() {
		if s.GetEventId() == d.GetEventId() {
			delta.Changed = s
		}
	}
	return marshal(delta)
}

type replayVerifier interface {
	Verifier
	audit.Verifier
}

// Replay rebuilds the generations of one epoch from their archive records. It
// starts at the pinned snapshot, so every generation it returns is proven back
// to the pin.
type Replay struct {
	v   replayVerifier
	c   Config
	gen Generation

	// version is the schema version of every record and directory in the epoch.
	version uint32
}

// NewReplay verifies the record of the first generation of the epoch that c
// pins, which must be a full snapshot. It doesn't check the parent epoch of a
// recovery. The Replay it returns refuses version 2 records.
func NewReplay(ctx context.Context, v replayVerifier, c Config, b []byte) (*Replay, error) {
	return newReplayVersion(ctx, v, c, b, RecordSchemaVersion)
}

func newReplayVersion(ctx context.Context, v replayVerifier, c Config, b []byte, version uint32) (*Replay, error) {
	r, err := decodeRecord(b, version)
	if err != nil {
		return nil, err
	}
	if r.delta != nil {
		return nil, fmt.Errorf("%w: epoch starts with a delta", ErrRecord)
	}
	d, err := decodeVersion(ctx, v, c, r.snapshot, version)
	if err != nil {
		return nil, err
	}

	// decodeVersion also accepts later generations, which need their predecessors.
	if d.GetGeneration() != c.StartGeneration {
		return nil, fmt.Errorf("%w: snapshot of generation %d, epoch starts at %d", ErrMismatch, d.GetGeneration(), c.StartGeneration)
	}
	if err := verifyIntent(ctx, v, r.intent, d); err != nil {
		return nil, err
	}
	return &Replay{v: v, c: c, gen: Generation{Directory: d, Envelope: r.snapshot, Intent: r.intent}, version: version}, nil
}

// Next verifies the record of the generation after the current one and moves to
// it. c is the configuration of that generation, which differs from the current
// one only in the clients, after a client change. After an error the current
// generation stays.
func (r *Replay) Next(ctx context.Context, c Config, b []byte) error {
	next, err := decodeRecord(b, r.version)
	if err != nil {
		return err
	}
	if next.delta == nil {
		return fmt.Errorf("%w: snapshot inside an epoch", ErrRecord)
	}

	// A delta rebuilds nothing useful from any other generation, so a missing
	// record is reported as such.
	sum := sha512.Sum384(r.gen.Envelope)
	if !bytes.Equal(next.delta.GetHeader().GetPreviousSha384(), sum[:]) {
		return fmt.Errorf("%w: record of generation %d doesn't follow generation %d",
			ErrSuccessor, next.delta.GetHeader().GetGeneration(), r.gen.Directory.GetGeneration())
	}
	env, err := rebuild(r.gen.Directory, next.delta)
	if err != nil {
		return err
	}
	d, err := verifySuccessorVersion(ctx, r.v, Signed{Config: r.c, Envelope: r.gen.Envelope}, Signed{Config: c, Envelope: env}, r.version)
	if err != nil {
		return err
	}
	if err := verifyIntent(ctx, r.v, next.intent, d); err != nil {
		return err
	}
	r.c, r.gen = c, Generation{Directory: d, Envelope: env, Intent: next.intent}
	return nil
}

// Generation returns the current generation, which the caller must not change.
func (r *Replay) Generation() Generation { return r.gen }

// rebuild returns the envelope that delta describes, unverified except for its
// digest.
func rebuild(prev *margitv1.AccountDirectory, delta *margitv1.AccountArchiveDelta) ([]byte, error) {
	d := proto.CloneOf(delta.GetHeader())
	d.Bindings, d.States = prev.GetBindings(), prev.GetStates()
	if in := delta.GetInserted(); in != nil {
		i, _ := slices.BinarySearchFunc(d.GetBindings(), in.GetSubject(), func(b *margitv1.AccountBinding, sub string) int {
			return strings.Compare(b.GetSubject(), sub)
		})

		// Concat leaves the bindings of prev alone, which Insert might not.
		d.Bindings = slices.Concat(prev.GetBindings()[:i], []*margitv1.AccountBinding{in}, prev.GetBindings()[i:])
	}
	if s := delta.GetChanged(); s != nil {
		i, found := searchStates(prev.GetStates(), s.GetAccountId())
		rest := prev.GetStates()[i:]
		if found {
			rest = rest[1:]
		}
		d.States = slices.Concat(prev.GetStates()[:i], []*margitv1.AccountState{s}, rest)
	}
	directory, err := marshal(d)
	if err != nil {
		return nil, err
	}
	env, err := marshal(&margitv1.SignedAccountDirectory{Directory: directory, Signatures: delta.GetSignatures()})
	if err != nil {
		return nil, err
	}
	if sum := sha512.Sum384(env); !bytes.Equal(sum[:], delta.GetSha384()) {
		return nil, fmt.Errorf("%w: rebuilt generation %d has another digest", ErrRecord, d.GetGeneration())
	}
	return env, nil
}

// verifyIntent checks the signatures of se as audit.Read does, then matches it
// to the verified directory d.
func verifyIntent(ctx context.Context, v audit.Verifier, se *margitv1.SignedAuditEvent, d *margitv1.AccountDirectory) error {
	if err := v.Verify(ctx, signing.ScopeAudit, audit.Message(se.GetEvent()), se.GetSignatures()); err != nil {
		return fmt.Errorf("accounts: verify intent of generation %d: %w", d.GetGeneration(), err)
	}
	return matchSignedIntent(se, d)
}

func matchSignedIntent(se *margitv1.SignedAuditEvent, d *margitv1.AccountDirectory) error {
	// This keeps unknown fields, so MatchIntent can refuse them.
	e := &margitv1.AuditEvent{}
	if err := proto.Unmarshal(se.GetEvent(), e); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrIntentMismatch, err)
	}
	return MatchIntent(e, d)
}

// record is a decoded archive record. Exactly one of snapshot and delta is set.
type record struct {
	snapshot []byte
	delta    *margitv1.AccountArchiveDelta
	intent   *margitv1.SignedAuditEvent
}

// decodeRecord decodes a canonical record of exactly the given schema version.
// Nothing in it is authenticated yet, and the version of the directory in it
// isn't checked. The nested messages are bytes fields, so their sizes are
// checked before a decoder allocates anything for them.
func decodeRecord(b []byte, version uint32) (record, error) {
	if len(b) > MaxRecordSize {
		return record{}, fmt.Errorf("%w: over %d bytes", ErrRecord, MaxRecordSize)
	}
	m := &margitv1.AccountArchiveRecord{}
	if err := unmarshal(b, m); err != nil {
		return record{}, fmt.Errorf("%w: %w", ErrRecord, err)
	}

	// A later version may add fields, so its number is checked first.
	if v := m.GetSchemaVersion(); v != version {
		return record{}, fmt.Errorf("%w: unsupported schema version %d", ErrRecord, v)
	}
	if err := checkCanonical(b, m); err != nil {
		return record{}, fmt.Errorf("%w: %w", ErrRecord, err)
	}
	if (len(m.GetSnapshot()) > 0) == (len(m.GetDelta()) > 0) {
		return record{}, fmt.Errorf("%w: needs either a snapshot or a delta", ErrRecord)
	}
	if len(m.GetIntent()) > maxIntentSize || len(m.GetDelta()) > maxDeltaSize {
		return record{}, fmt.Errorf("%w: oversized intent or delta", ErrRecord)
	}

	r := record{snapshot: m.GetSnapshot(), intent: &margitv1.SignedAuditEvent{}}
	if err := decodeCanonical(m.GetIntent(), r.intent); err != nil {
		return record{}, fmt.Errorf("%w: intent: %w", ErrRecord, err)
	}
	if len(m.GetDelta()) == 0 {
		return r, nil
	}
	r.delta = &margitv1.AccountArchiveDelta{}
	if err := decodeCanonical(m.GetDelta(), r.delta); err != nil {
		return record{}, fmt.Errorf("%w: delta: %w", ErrRecord, err)
	}
	if err := checkDelta(r.delta, version); err != nil {
		return record{}, err
	}
	return r, nil
}

// checkDelta refuses what a replay of the delta wouldn't notice.
func checkDelta(delta *margitv1.AccountArchiveDelta, version uint32) error {
	// Replay replaces the bindings and the states.
	h, s := delta.GetHeader(), delta.GetChanged()
	if h == nil || len(h.GetBindings()) > 0 || len(h.GetStates()) > 0 {
		return fmt.Errorf("%w: delta without a header, or with bindings or states in it", ErrRecord)
	}

	// A copy of an unchanged state record would rebuild the same directory, so
	// the generation would have a second valid record.
	if want := version == schemaVersion2 && changesState(h.GetMutation()); want != (s != nil) {
		return fmt.Errorf("%w: changed state record doesn't fit %s in version %d", ErrRecord, h.GetMutation(), version)
	}
	if s != nil && s.GetEventId() != h.GetEventId() {
		return fmt.Errorf("%w: changed state record has event %q, want %q", ErrRecord, s.GetEventId(), h.GetEventId())
	}
	return nil
}

func decodeCanonical(b []byte, m proto.Message) error {
	if err := unmarshal(b, m); err != nil {
		return err
	}
	return checkCanonical(b, m)
}
