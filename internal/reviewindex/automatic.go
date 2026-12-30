package reviewindex

import (
	"context"
	"errors"
	"fmt"
	"math"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// AutomaticVersionRecord returns the record of a version that a forge client
// registered in the commit seq. It gives ErrKey for an invalid ID and ErrRecord
// for an invalid v, or one that doesn't agree with versionID and seq. It checks
// only the form of the values, not that the previous version, the move or the
// commits exist.
//
// Only a node that DecodeRootFor returns for a version 5 manifest, or one below
// it, can hold the record. Pack refuses it, and so does Update as a new record. Only
// AddAutomaticVersion adds it. See docs/adr/0112-automatic-pull-request-versions.md.
func AutomaticVersionRecord(pullRequestID, versionID string, seq uint64, v *margitv1.ReviewAutomaticVersion) (Record, error) {
	key, err := ulidKey(kindAutomaticVersion, pullRequestID, versionID)
	if err != nil {
		return Record{}, err
	}
	if err := checkAutomaticVersion(versionID, seq, v); err != nil {
		return Record{}, fmt.Errorf("%w: automatic version: %w", ErrRecord, err)
	}
	return newUnindexedRecord(key, seq, v)
}

// DecodeAutomaticVersion returns the value of an automatic version record. Any
// error wraps ErrRecord, also when r is of another kind. It checks no more than
// AutomaticVersionRecord does.
func DecodeAutomaticVersion(r Record) (*margitv1.ReviewAutomaticVersion, error) {
	v := &margitv1.ReviewAutomaticVersion{}
	if err := decodeUnindexed(r, kindAutomaticVersion, 2, v); err != nil {
		return nil, err
	}
	if err := checkAutomaticVersion(string(r.Key[1+ulidSize:]), r.Seq, v); err != nil {
		return nil, fmt.Errorf("%w: automatic version: %w", ErrRecord, err)
	}
	return v, nil
}

// SourceMoveKey returns the key for the last source move of a pull request that has
// an automatic version. Only Lookup in the index of a version 5 manifest takes it.
func SourceMoveKey(pullRequestID string) ([]byte, error) {
	return ulidKey(kindSourceMove, pullRequestID)
}

// SourceMoveRecord returns the record of the last source move of a pull request
// that has an automatic version, registered in the commit seq. It gives ErrKey
// for an invalid ID and ErrRecord for an invalid m, or one that doesn't agree
// with seq. The nodes that can hold an automatic version can hold it too.
func SourceMoveRecord(pullRequestID string, seq uint64, m *margitv1.ReviewSourceMove) (Record, error) {
	key, err := SourceMoveKey(pullRequestID)
	if err != nil {
		return Record{}, err
	}
	if err := checkSourceMove(seq, m); err != nil {
		return Record{}, fmt.Errorf("%w: source move: %w", ErrRecord, err)
	}
	return newUnindexedRecord(key, seq, m)
}

// DecodeSourceMove returns the value of a source move record. Any error wraps
// ErrRecord, also when r is of another kind.
func DecodeSourceMove(r Record) (*margitv1.ReviewSourceMove, error) {
	m := &margitv1.ReviewSourceMove{}
	if err := decodeUnindexed(r, kindSourceMove, 1, m); err != nil {
		return nil, err
	}
	if err := checkSourceMove(r.Seq, m); err != nil {
		return nil, fmt.Errorf("%w: source move: %w", ErrRecord, err)
	}
	return m, nil
}

// AddAutomaticVersion prepares the commit after t's through_seq, which registers v as
// a version of a pull request and records its source move as the last one with an
// automatic version. It returns what Update returns, reads nodes as Update does and
// uploads nothing.
//
// The new root belongs in a version 5 manifest only, whatever t's version is. The nodes
// of t are still checked as those of t's version, so a version 3 or 4 tree with an
// automatic version or a source move on the paths to the new records is refused.
//
// The caller has checked, in the manifest that the commit replaces, that the pull
// request and the previous version are registered, that no person registered versionID,
// that the source branch last moved at v's source_seq, after the previous version, and
// that v's commits are the tips and their merge base. AddAutomaticVersion checks none of
// that, nor that a pull request with automatic versions has a source move.
//
// Any error means no nodes. ErrKey is for an invalid ID, and ErrRecord for an invalid v
// or a source move in t that can't be decoded. ErrRegistered is for a version that t
// already holds as an automatic one, or a source_seq that isn't later than that of the
// source move in t. The other errors are those of Update.
func AddAutomaticVersion(ctx context.Context, g objectstore.Getter, t Tree, pullRequestID, versionID string, v *margitv1.ReviewAutomaticVersion) (*margitv1.ObjectRef, []NewNode, error) { //nolint:revive // argument-limit: the arguments of Lookup with the two IDs and the value for the key.
	throughSeq := t.Review.GetThroughSeq()
	if throughSeq == math.MaxUint64 {
		return nil, nil, fmt.Errorf("%w: no sequence left for another commit", ErrNode)
	}
	version, err := AutomaticVersionRecord(pullRequestID, versionID, throughSeq+1, v)
	if err != nil {
		return nil, nil, err
	}
	move, err := SourceMoveRecord(pullRequestID, throughSeq+1, &margitv1.ReviewSourceMove{SourceSeq: v.GetSourceSeq()})
	if err != nil {
		return nil, nil, err
	}

	n, err := readTree(ctx, g, t)
	if err != nil {
		return nil, nil, err
	}
	return n.update(ctx, g, throughSeq, kindSourceMove, []Record{version, move})
}

// checkAdvance returns ErrRegistered unless next, a source move record, is for a later
// move than old, and ErrRecord if either can't be decoded.
func checkAdvance(old, next Record) error {
	from, err := DecodeSourceMove(old)
	if err != nil {
		return err
	}
	to, err := DecodeSourceMove(next)
	if err != nil {
		return err
	}
	if to.GetSourceSeq() <= from.GetSourceSeq() {
		return fmt.Errorf("%w: source move isn't later than the last one", ErrRegistered)
	}
	return nil
}

// newUnindexedRecord encodes m, which the caller has checked. It is newRecord
// without the check that a leaf can hold the record.
func newUnindexedRecord(key []byte, seq uint64, m proto.Message) (Record, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		return Record{}, fmt.Errorf("%w: value can't be encoded", ErrRecord)
	}
	return Record{Key: key, Seq: seq, UncheckedValue: b}, nil
}

// decodeUnindexed decodes the value of r, whose key holds ids ULIDs, into m. The
// caller checks the fields and the sequence. No field of either message is an
// int32 or enum, which decodeValue has to check before decoding.
func decodeUnindexed(r Record, kind byte, ids int, m proto.Message) error {
	if proto.Size(&margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue}) > maxRecordSize {
		return fmt.Errorf("%w: over the limit of %d bytes", ErrRecord, maxRecordSize)
	}
	if len(r.Key) == 0 || r.Key[0] != kind {
		return fmt.Errorf("%w: not of kind %d", ErrRecord, kind)
	}
	if !validULIDs(r.Key[1:], ids) {
		return fmt.Errorf("%w: malformed key of kind %d", ErrRecord, kind)
	}

	// The error of Unmarshal could repeat what the value holds.
	if err := proto.Unmarshal(r.UncheckedValue, m); err != nil {
		return fmt.Errorf("%w: value of kind %d can't be decoded", ErrRecord, kind)
	}
	return nil
}

func checkAutomaticVersion(versionID string, seq uint64, v *margitv1.ReviewAutomaticVersion) error {
	switch {
	case !ValidClientID(v.GetForgeClientId()):
		return errors.New("invalid forge client ID")
	case !ulid.Valid(v.GetPreviousVersionId()):
		return errors.New("invalid previous version ID")
	case v.GetPreviousVersionId() == versionID:
		return errors.New("version follows itself")
	case !validOID(v.GetSourceOid()):
		return errors.New("invalid source OID")
	case !validOID(v.GetTargetOid()):
		return errors.New("invalid target OID")
	case !validOID(v.GetMergeBase()):
		return errors.New("invalid merge base")
	case len(v.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return checkSourceSeq(seq, v.GetSourceSeq())
}

func checkSourceMove(seq uint64, m *margitv1.ReviewSourceMove) error {
	if len(m.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	return checkSourceSeq(seq, m.GetSourceSeq())
}

// checkSourceSeq checks the sequence of a move against that of the commit that
// registered a version for it.
func checkSourceSeq(seq, sourceSeq uint64) error {
	// Sequence 1 always creates the repository and moves no branch.
	if sourceSeq < 2 || sourceSeq >= seq {
		return errors.New("source move isn't from an earlier commit")
	}
	return nil
}
