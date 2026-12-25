package token

import (
	"crypto/hmac"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// ObservationSchemaVersion is the only ReviewObservation schema version.
	ObservationSchemaVersion = 1

	observationPrefix = "margit.v1.ReviewObservation\x00"

	// maxObservation caps an observation, so a large one fails before decoding.
	// Every field has a fixed or bounded size, so a valid one is far smaller.
	maxObservation = 1024
)

// SealObservation returns the object that records review, the review state of
// repoID, under the ULID id, with its MAC by k. marker is the one the pod is
// configured with for repoID, never one read from review. It fails with
// ErrInvalid if OpenObservation would refuse the result. The caller has checked
// review against the manifest and its signed head entry. See
// docs/adr/0094-review-node-retention.md.
func SealObservation(k Key, repoID, id, marker string, review *margitv1.ReviewState) ([]byte, error) {
	if !k.valid() {
		return nil, fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	o := &margitv1.ReviewObservation{SchemaVersion: ObservationSchemaVersion, RepoId: repoID, Id: id, Review: review}
	if err := checkObservation(o, repoID, id, marker); err != nil {
		return nil, err
	}
	body, err := proto.Marshal(o)
	if err != nil {
		return nil, fmt.Errorf("token: encode observation: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(observationPrefix, body)},
	})
	if err != nil {
		return nil, fmt.Errorf("token: encode observation: %w", err)
	}
	return b, nil
}

// OpenObservation checks an object from SealObservation with one of keys, and
// returns the review state it records. repoID and id are those in its object
// key, and marker is the one the pod is configured with for repoID. It doesn't
// check the time in id against a clock. Every failure wraps ErrInvalid.
func OpenObservation(keys Keys, repoID, id, marker string, record []byte) (*margitv1.ReviewState, error) {
	if len(record) > maxObservation {
		return nil, fmt.Errorf("%w: observation over %d bytes", ErrInvalid, maxObservation)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(record, &signed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	mac := signed.GetMac()
	k, ok := keys[mac.GetKeyId()]
	switch {
	case len(signed.ProtoReflect().GetUnknown())+len(mac.ProtoReflect().GetUnknown()) > 0:
		return nil, fmt.Errorf("%w: unknown field", ErrInvalid)
	case mac.GetAlgorithm() != Algorithm:
		return nil, fmt.Errorf("%w: algorithm %q", ErrInvalid, mac.GetAlgorithm())
	case !ok || !k.valid():
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	case !hmac.Equal(k.macWith(observationPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	var o margitv1.ReviewObservation
	if err := proto.Unmarshal(signed.GetToken(), &o); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := checkObservation(&o, repoID, id, marker); err != nil {
		return nil, err
	}
	return o.GetReview(), nil
}

// checkObservation returns an error that wraps ErrInvalid unless o is a valid
// observation id of repoID under marker.
func checkObservation(o *margitv1.ReviewObservation, repoID, id, marker string) error {
	var err error
	switch {
	case o.GetSchemaVersion() != ObservationSchemaVersion:
		err = fmt.Errorf("schema version %d", o.GetSchemaVersion())
	case len(o.ProtoReflect().GetUnknown()) > 0:
		err = errors.New("unknown field")
	case o.GetRepoId() != repoID:
		err = errors.New("it is of another repository")
	case !ulid.Valid(id) || o.GetId() != id:
		err = errors.New("its ID isn't the ULID in its key")
	case o.GetReview().GetMarker() != marker:
		err = errors.New("its marker isn't the configured one")
	default:
		// An observation has no manifest seq, so through_seq stands in for it.
		err = manifest.CheckReview(repoID, &margitv1.Manifest{Seq: o.GetReview().GetThroughSeq(), Review: o.GetReview()})
	}
	if err != nil {
		return fmt.Errorf("%w: observation: %w", ErrInvalid, err)
	}
	return nil
}
