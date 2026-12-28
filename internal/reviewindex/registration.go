package reviewindex

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrRecord means a record, or a value to build one from, is invalid or of
// another kind. Errors never repeat what the record holds.
var ErrRecord = errors.New("reviewindex: invalid record")

const (
	branchPrefix = "refs/heads/"

	// The longest ref name that a push can create.
	maxRefSize = 1000

	// "oidc-", an issuer key of 32 characters, ":" and the longest sub that the
	// account directory holds.
	maxSubjectSize = 5 + 32 + 1 + 255
)

// PullRequestRecord returns the record that registers a pull request. It gives
// ErrKey for an invalid ID and ErrRecord for an invalid p. It checks only the
// form of the values, not that the branches exist.
func PullRequestRecord(pullRequestID string, p *margitv1.ReviewPullRequest) (Record, error) {
	key, err := PullRequestKey(pullRequestID)
	if err != nil {
		return Record{}, err
	}
	if err := checkPullRequest(p); err != nil {
		return Record{}, fmt.Errorf("%w: pull request: %w", ErrRecord, err)
	}
	return newRecord(key, 0, p)
}

// VersionRecord returns the record that registers a version of a pull request
// in the commit seq. It gives ErrKey for an invalid ID and ErrRecord for a seq
// of 0 or an invalid v. It checks only the form of the values, not that the
// commits exist or have that merge base.
func VersionRecord(pullRequestID, versionID string, seq uint64, v *margitv1.ReviewVersion) (Record, error) {
	key, err := VersionKey(pullRequestID, versionID)
	if err != nil {
		return Record{}, err
	}
	if err := checkVersion(v); err != nil {
		return Record{}, fmt.Errorf("%w: version: %w", ErrRecord, err)
	}
	return newRecord(key, seq, v)
}

// DecodePullRequest returns the value of a pull request record. Any error wraps
// ErrRecord, also when r is of another kind.
func DecodePullRequest(r Record) (*margitv1.ReviewPullRequest, error) {
	p := &margitv1.ReviewPullRequest{}
	if err := decodeValue(r, kindPullRequest, p); err != nil {
		return nil, err
	}
	if err := checkPullRequest(p); err != nil {
		return nil, fmt.Errorf("%w: pull request: %w", ErrRecord, err)
	}
	return p, nil
}

// DecodeVersion returns the value of a version record. Any error wraps
// ErrRecord, also when r is of another kind.
func DecodeVersion(r Record) (*margitv1.ReviewVersion, error) {
	v := &margitv1.ReviewVersion{}
	if err := decodeValue(r, kindVersion, v); err != nil {
		return nil, err
	}
	if err := checkVersion(v); err != nil {
		return nil, fmt.Errorf("%w: version: %w", ErrRecord, err)
	}
	return v, nil
}

// newRecord encodes m, which the caller has checked.
func newRecord(key []byte, seq uint64, m proto.Message) (Record, error) {
	b, err := proto.Marshal(m)
	if err != nil {
		return Record{}, fmt.Errorf("%w: value can't be encoded", ErrRecord)
	}
	r := Record{Key: key, Seq: seq, UncheckedValue: b}
	if err := r.check(); err != nil {
		return Record{}, err
	}
	return r, nil
}

// decodeValue decodes the value of r into m. The caller checks the fields.
func decodeValue(r Record, kind byte, m proto.Message) error {
	if err := r.check(); err != nil {
		return err
	}
	if r.Key[0] != kind {
		return fmt.Errorf("%w: not of kind %d", ErrRecord, kind)
	}
	if err := checkVarints(r.UncheckedValue, m.ProtoReflect().Descriptor()); err != nil {
		return fmt.Errorf("%w: value of kind %d: %w", ErrRecord, kind, err)
	}

	// The error of Unmarshal could repeat what the value holds.
	if err := proto.Unmarshal(r.UncheckedValue, m); err != nil {
		return fmt.Errorf("%w: value of kind %d can't be decoded", ErrRecord, kind)
	}
	return nil
}

// checkVarints refuses an int32 or enum in the encoded message b, at any depth,
// that decoding would cut to its low 32 bits. It checks every occurrence of a
// field, although decoding keeps only the last one.
func checkVarints(b []byte, d protoreflect.MessageDescriptor) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return errors.New("can't be decoded")
		}
		_, _, tag := protowire.ConsumeTag(b)
		value := b[tag:n]
		b = b[n:]

		f := d.Fields().ByNumber(num)
		switch {
		case f == nil:
		case typ == protowire.VarintType && (f.Kind() == protoreflect.Int32Kind || f.Kind() == protoreflect.EnumKind):
			// A negative value is encoded as 64 bits.
			v, _ := protowire.ConsumeVarint(value)
			if v > math.MaxInt32 && v < 1<<64-1<<31 {
				return errors.New("number over 32 bits")
			}
		case typ == protowire.BytesType && f.Kind() == protoreflect.MessageKind:
			sub, _ := protowire.ConsumeBytes(value)
			if err := checkVarints(sub, f.Message()); err != nil {
				return err
			}
		}
	}
	return nil
}

// check returns ErrRecord unless a leaf can hold r.
func (r Record) check() error {
	m := &margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue}
	if proto.Size(m) > maxRecordSize {
		return fmt.Errorf("%w: over the limit of %d bytes", ErrRecord, maxRecordSize)
	}
	if err := checkRecord(m, kindCheckResult); err != nil {
		return fmt.Errorf("%w: %w", ErrRecord, err)
	}
	return nil
}

func checkPullRequest(p *margitv1.ReviewPullRequest) error {
	if err := checkPerson(p.GetOpenerAccountId(), p.GetOpenerSubject()); err != nil {
		return err
	}
	switch {
	case !validBranch(p.GetSourceRef()):
		return errors.New("invalid source ref")
	case !validBranch(p.GetTargetRef()):
		return errors.New("invalid target ref")
	case bytes.Equal(p.GetSourceRef(), p.GetTargetRef()):
		return errors.New("source and target are the same ref")
	case !ulid.Valid(p.GetFirstVersionId()):
		return errors.New("invalid first version ID")
	case len(p.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return nil
}

func checkVersion(v *margitv1.ReviewVersion) error {
	if err := checkPerson(v.GetAuthorAccountId(), v.GetAuthorSubject()); err != nil {
		return err
	}
	switch {
	case !validOID(v.GetSourceOid()):
		return errors.New("invalid source OID")
	case !validOID(v.GetTargetOid()):
		return errors.New("invalid target OID")
	case !validOID(v.GetMergeBase()):
		return errors.New("invalid merge base")
	case len(v.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return nil
}

// checkPerson refuses Unattributed too, because only a human with an account can
// register or withdraw anything.
func checkPerson(accountID, subject string) error {
	if !ulid.Valid(accountID) {
		return errors.New("invalid account ID")
	}
	return checkSubject(subject)
}

func checkSubject(subject string) error {
	if len(subject) > maxSubjectSize || !utf8.ValidString(subject) || !authn.IsHuman(subject) {
		return errors.New("invalid subject")
	}
	return nil
}

func validBranch(ref []byte) bool {
	return len(ref) <= maxRefSize && bytes.HasPrefix(ref, []byte(branchPrefix)) && refname.Valid(ref)
}
