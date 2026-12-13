// Package manifest encodes and decodes repository manifests.
// See docs/adr/0008-protobuf-formats.md.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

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

	// ErrRefs means the refs aren't sorted by name, contain a duplicate, have
	// a name or OID git refuses, or include a name and a name under it, which
	// git's files backend can't hold together.
	ErrRefs = errors.New("manifest: invalid refs")

	// ErrDefaultBranch means the default branch isn't a valid ref under
	// refs/heads/.
	ErrDefaultBranch = errors.New("manifest: invalid default branch")

	// ErrCorrupt means a manifest isn't a protobuf Manifest.
	ErrCorrupt = errors.New("manifest: corrupt")

	// ErrVisibility means a visibility to set is neither private nor public.
	ErrVisibility = errors.New("manifest: visibility must be private or public")
)

// Public reports whether v lets anyone read the repository. Every other
// value, including one a later release adds, reads as private.
func Public(v margitv1.Visibility) bool {
	return v == margitv1.Visibility_VISIBILITY_PUBLIC
}

// CheckVisibility refuses a visibility other than private and public, so no
// writer stores a value a later release could give a wider meaning.
func CheckVisibility(v margitv1.Visibility) error {
	if v != margitv1.Visibility_VISIBILITY_PRIVATE && v != margitv1.Visibility_VISIBILITY_PUBLIC {
		return fmt.Errorf("%w: %d", ErrVisibility, v)
	}
	return nil
}

// Encode validates m and encodes it. Unknown fields from Decode are kept.
func Encode(m *margitv1.Manifest) ([]byte, error) {
	if err := Validate(m); err != nil {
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
		return nil, fmt.Errorf("%w: decode: %w", ErrCorrupt, err)
	}
	if err := Validate(m); err != nil {
		return nil, err
	}
	return m, nil
}

// Validate returns the error Encode would return for m, so a writer can check
// a manifest before it uploads anything that the manifest will name.
func Validate(m *margitv1.Manifest) error {
	if v := m.GetSchemaVersion(); v != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if err := refname.CheckBranch(m.GetDefaultBranch()); err != nil {
		return fmt.Errorf("%w: %w", ErrDefaultBranch, err)
	}

	// Strictly increasing names make each ref unique.
	refs := m.GetRefs()
	names := make(map[string]bool, len(refs))
	for i, r := range refs {
		if i > 0 && bytes.Compare(refs[i-1].GetName(), r.GetName()) >= 0 {
			return fmt.Errorf("%w: %q after %q", ErrRefs, r.GetName(), refs[i-1].GetName())
		}
		if err := refname.Check(r.GetName()); err != nil {
			return fmt.Errorf("%w: %w", ErrRefs, err)
		}
		if !validOID(r.GetOid()) {
			return fmt.Errorf("%w: %q has OID %q", ErrRefs, r.GetName(), r.GetOid())
		}
		names[string(r.GetName())] = true
	}

	// refs/heads/a and refs/heads/a/b need not be adjacent: refs/heads/a-1
	// sorts between them.
	for name := range names {
		for i := range len(name) {
			if name[i] == '/' && names[name[:i]] {
				return fmt.Errorf("%w: %q and %q", ErrRefs, name[:i], name)
			}
		}
	}
	return nil
}

// validOID reports whether oid is a SHA-1 object ID in lowercase hex other
// than all zeros, which git uses for a missing ref.
func validOID(oid string) bool {
	return len(oid) == 40 && strings.Trim(oid, "0123456789abcdef") == "" && strings.Trim(oid, "0") != ""
}
