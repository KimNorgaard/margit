package manifest

import (
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// CheckReview returns an error unless m, the manifest of repoID, has valid
// review state. It checks no other field and no schema version. See
// docs/adr/0089-review-index.md.
func CheckReview(repoID string, m *margitv1.Manifest) error {
	r := m.GetReview()
	root := r.GetRoot()
	if r == nil {
		return errors.New("missing")
	}

	// The signed review hash doesn't cover unknown fields.
	if len(r.ProtoReflect().GetUnknown())+len(root.ProtoReflect().GetUnknown()) > 0 {
		return errors.New("unknown field")
	}
	if err := CheckMarker(r.GetMarker()); err != nil {
		return err
	}

	// A through_seq below seq is valid. It stays behind after a restore, see
	// docs/adr/0087-review-storage.md.
	if r.GetThroughSeq() == 0 || r.GetThroughSeq() > m.GetSeq() {
		return errors.New("through_seq isn't 1 to the manifest's seq")
	}
	if err := reviewindex.CheckRef(root, repoID); err != nil {
		return fmt.Errorf("root: %w", err)
	}
	return nil
}

// CheckMarker returns an error unless marker may stand in a manifest, which is
// initial-<ulid>. A restored- marker never does. See
// docs/adr/0087-review-storage.md.
func CheckMarker(marker string) error {
	if !reviewindex.ValidMarker(marker) {
		return errors.New("marker isn't initial-<ulid>")
	}
	return nil
}

// encodeReview is Encode for a version 3 manifest of repoID. It never upgrades
// another version. Only tests call it until every writer and GC maintain the
// review index, because a commit that doesn't would lose introducers.
func encodeReview(repoID string, m *margitv1.Manifest) ([]byte, error) {
	if err := validateReview(repoID, m); err != nil {
		return nil, err
	}
	return seal(m, reviewVersion)
}

// decodeReview is Decode for a version 3 manifest of repoID, and refuses every
// other version. Only tests call it, for the reason encodeReview gives.
func decodeReview(repoID string, b []byte) (*margitv1.Manifest, error) {
	m, err := open(b, reviewVersion)
	if err != nil {
		return nil, err
	}
	if err := validateReview(repoID, m); err != nil {
		return nil, err
	}
	return m, nil
}

func validateReview(repoID string, m *margitv1.Manifest) error {
	if v := m.GetSchemaVersion(); v != reviewVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if m.GetRefPolicy() != nil {
		return fmt.Errorf("%w: ref policy in schema version %d", ErrCorrupt, reviewVersion)
	}
	if err := CheckReview(repoID, m); err != nil {
		return fmt.Errorf("%w: review state: %w", ErrCorrupt, err)
	}
	if err := checkUnknown(m); err != nil {
		return err
	}
	return checkRefs(m)
}
