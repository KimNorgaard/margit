// Package manifest encodes and decodes repository manifests.
// See docs/adr/0008-protobuf-formats.md.
package manifest

import (
	"bytes"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/refname"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the only manifest schema version this code reads and writes.
const SchemaVersion = 1

var (
	// ErrSchemaVersion means the manifest has a schema version this code doesn't
	// know. The pod refuses to serve the repository.
	ErrSchemaVersion = errors.New("manifest: unsupported schema version")

	// ErrRefs means the refs aren't sorted by name or contain a duplicate.
	ErrRefs = errors.New("manifest: refs not sorted or duplicated")

	// ErrDefaultBranch means the default branch isn't a valid ref under
	// refs/heads/.
	ErrDefaultBranch = errors.New("manifest: invalid default branch")
)

// Encode validates m and encodes it. Unknown fields from Decode are kept.
func Encode(m *margitv1.Manifest) ([]byte, error) {
	if err := validate(m); err != nil {
		return nil, err
	}
	b, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("manifest: encode: %w", err)
	}
	return b, nil
}

// Decode decodes and validates a manifest.
func Decode(b []byte) (*margitv1.Manifest, error) {
	m := &margitv1.Manifest{}
	if err := proto.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("manifest: decode: %w", err)
	}
	if err := validate(m); err != nil {
		return nil, err
	}
	return m, nil
}

func validate(m *margitv1.Manifest) error {
	if v := m.GetSchemaVersion(); v != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if err := refname.CheckBranch(m.GetDefaultBranch()); err != nil {
		return fmt.Errorf("%w: %w", ErrDefaultBranch, err)
	}

	// Strictly increasing names make each ref unique.
	refs := m.GetRefs()
	for i := 1; i < len(refs); i++ {
		if bytes.Compare(refs[i-1].GetName(), refs[i].GetName()) >= 0 {
			return fmt.Errorf("%w: %q after %q", ErrRefs, refs[i].GetName(), refs[i-1].GetName())
		}
	}
	return nil
}
