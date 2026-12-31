// Package manifest encodes and decodes repository manifests.
// See docs/adr/0008-protobuf-formats.md.
package manifest

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/refname"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the schema version of a new manifest, and of every manifest
// without review state and ref policy that this code writes.
const SchemaVersion = 2

// uncheckedVersion is the schema version without a checksum. This code reads
// it, and the next write stores SchemaVersion.
const uncheckedVersion = 1

// ReviewSchemaVersion is the schema version of a manifest with review state and
// no ref policy. A writer keeps it and never starts it, so nothing here enables
// review. See docs/adr/0087-review-storage.md.
const ReviewSchemaVersion = 3

// RefPolicySchemaVersion is the schema version of a manifest with a ref policy,
// with or without review state, in a repository without automatic versions. The first
// policy starts it. A policy without rules keeps it too, so the version never goes
// back. See docs/adr/0093-ref-policy.md.
const RefPolicySchemaVersion = 4

// AutomaticSchemaVersion is the schema version of a manifest whose review index can
// hold automatic versions. It has review state, and a ref policy or none. A writer
// sets it on the first automatic registration and keeps it thereafter.
// See docs/adr/0114-version-five-review-hash.md.
const AutomaticSchemaVersion = 5

// checksumTag starts the last field of a manifest, which is sha384 (field 10,
// length-delimited) with a length of 48.
const checksumTag = "\x52\x30"

const checksumSize = len(checksumTag) + sha512.Size384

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

	// ErrCorrupt means a manifest isn't a protobuf Manifest, doesn't match its
	// checksum, has review state that is invalid, missing from version 3 or 5 or in
	// version 1 or 2, has a ref policy that is invalid, missing from version 4 or in
	// a lower version, or has one of its fields among the unknown ones.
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

// Encode validates m, the manifest of repoID, and encodes it with a checksum. It
// raises version 1 to SchemaVersion and keeps every other version. Unknown
// fields from Decode are kept.
func Encode(repoID string, m *margitv1.Manifest) ([]byte, error) {
	if err := Validate(repoID, m); err != nil {
		return nil, err
	}
	m.SchemaVersion, m.Sha384 = max(m.GetSchemaVersion(), SchemaVersion), nil
	b, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("manifest: encode: %w", err)
	}
	sum := sha512.Sum384(b)
	return append(append(b, checksumTag...), sum[:]...), nil
}

// Size returns the number of bytes Encode returns for m.
func Size(m *margitv1.Manifest) int {
	return proto.Size(m) + checksumSize
}

// Checked reports whether m was stored with a checksum.
func Checked(m *margitv1.Manifest) bool {
	switch m.GetSchemaVersion() {
	case SchemaVersion, ReviewSchemaVersion, RefPolicySchemaVersion, AutomaticSchemaVersion:
		return true
	}
	return false
}

// Decode checks a manifest's checksum, if its schema version has one, and
// decodes and validates it as the manifest of repoID. The result has no
// checksum.
func Decode(repoID string, b []byte) (*margitv1.Manifest, error) {
	m, err := open(b)
	if err != nil {
		return nil, err
	}
	if err := Validate(repoID, m); err != nil {
		return nil, err
	}
	return m, nil
}

// open decodes a manifest and removes its checksum. The caller validates the
// result.
func open(b []byte) (*margitv1.Manifest, error) {
	h, err := readHeader(b)
	if err != nil {
		return nil, err
	}

	if h.version < uncheckedVersion || h.version > AutomaticSchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, h.version)
	}

	// The checksum covers the stored bytes, because encoding the decoded message
	// again can give others.
	switch {
	case h.version != uncheckedVersion:
		if !checksumMatches(b, h.sha384) {
			return nil, fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
		}
	case h.hasChecksum:
		// A flipped bit can make the tag of seq a second schema_version.
		return nil, fmt.Errorf("%w: checksum in schema version %d", ErrCorrupt, uncheckedVersion)
	}

	// An encoder writes a policy with rules in fewer bytes than their JSON takes,
	// so the size limit refuses nothing that Encode accepts.
	switch {
	case h.hasPolicy && h.version < RefPolicySchemaVersion:
		return nil, fmt.Errorf("%w: ref policy in schema version %d", ErrCorrupt, h.version)
	case h.rules > MaxRefPolicyRules:
		return nil, fmt.Errorf("%w: %w: more than %d rules", ErrCorrupt, ErrRefPolicy, MaxRefPolicyRules)
	case h.checks > MaxRefPolicyChecks:
		return nil, fmt.Errorf("%w: %w: more than %d required checks", ErrCorrupt, ErrRefPolicy, MaxRefPolicyChecks)
	case h.signers > MaxRefPolicySigners:
		return nil, fmt.Errorf("%w: %w: more than %d required SSH signers", ErrCorrupt, ErrRefPolicy, MaxRefPolicySigners)
	case h.policyBytes > MaxRefPolicyJSON:
		return nil, fmt.Errorf("%w: %w: over %d stored bytes", ErrCorrupt, ErrRefPolicy, MaxRefPolicyJSON)
	}

	m := &margitv1.Manifest{}
	if err := proto.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("%w: decode: %w", ErrCorrupt, err)
	}
	m.Sha384 = nil
	return m, nil
}

// checksumMatches reports whether b ends in a checksum of the bytes before it,
// and field, the decoded sha384, is that checksum. Without field, the last bytes
// could belong to another field.
func checksumMatches(b, field []byte) bool {
	n := len(b) - checksumSize
	if n < 0 {
		return false
	}
	sum := sha512.Sum384(b[:n])
	return string(b[n:]) == checksumTag+string(sum[:]) && bytes.Equal(field, sum[:])
}

// Validate returns the error Encode would return for m, so a writer can check
// a manifest before it uploads anything that the manifest will name.
func Validate(repoID string, m *margitv1.Manifest) error {
	switch v := m.GetSchemaVersion(); v {
	case SchemaVersion, uncheckedVersion:
		// Older pods accept these versions, so they would commit without updating the
		// review index.
		if m.GetReview() != nil {
			return fmt.Errorf("%w: review state in schema version %d", ErrCorrupt, v)
		}
	case ReviewSchemaVersion:
		if err := CheckReview(repoID, m); err != nil {
			return fmt.Errorf("%w: review state: %w", ErrCorrupt, err)
		}
	case RefPolicySchemaVersion:
		if err := CheckRefPolicy(m.GetRefPolicy()); err != nil {
			return fmt.Errorf("%w: %w", ErrCorrupt, err)
		}
		if m.GetReview() != nil {
			if err := CheckReview(repoID, m); err != nil {
				return fmt.Errorf("%w: review state: %w", ErrCorrupt, err)
			}
		}
	case AutomaticSchemaVersion:
		if err := CheckReview(repoID, m); err != nil {
			return fmt.Errorf("%w: review state: %w", ErrCorrupt, err)
		}
		if m.GetRefPolicy() != nil {
			if err := CheckRefPolicy(m.GetRefPolicy()); err != nil {
				return fmt.Errorf("%w: %w", ErrCorrupt, err)
			}
		}
	default:
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}

	// Older pods accept the lower versions, so they would push without checking
	// the rules.
	if m.GetRefPolicy() != nil && m.GetSchemaVersion() < RefPolicySchemaVersion {
		return fmt.Errorf("%w: ref policy in schema version %d", ErrCorrupt, m.GetSchemaVersion())
	}
	if err := checkUnknown(m); err != nil {
		return err
	}
	return checkRefs(m)
}

// checkRefs checks the default branch and the refs, which have the same rules
// in every schema version.
func checkRefs(m *margitv1.Manifest) error {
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
