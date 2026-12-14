package wal

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"hash"
	"slices"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// statePrefix separates state hashes from other SHA-384 digests.
const statePrefix = "margit.v1.State\x00"

// StateHash returns the SHA-384 of m's refs, default branch and visibility,
// which each entry signs for the manifest it commits. Every visibility other
// than public hashes as private. See docs/adr/0052-signed-state-hash.md.
func StateHash(m *margitv1.Manifest) []byte {
	h := sha512.New384()
	h.Write([]byte(statePrefix))
	v := byte(margitv1.Visibility_VISIBILITY_PRIVATE)
	if manifest.Public(m.GetVisibility()) {
		v = byte(margitv1.Visibility_VISIBILITY_PUBLIC)
	}
	h.Write([]byte{v})
	writeField(h, m.GetDefaultBranch())

	// A valid manifest's refs are sorted already, and sorting here keeps the
	// hash independent of the caller.
	refs := slices.SortedFunc(slices.Values(m.GetRefs()), func(a, b *margitv1.Ref) int { return bytes.Compare(a.GetName(), b.GetName()) })
	for _, r := range refs {
		writeField(h, r.GetName())
		h.Write([]byte(r.GetOid()))
	}
	return h.Sum(nil)
}

// writeField writes b with a 4-byte big-endian length.
func writeField(h hash.Hash, b []byte) {
	h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(b)))) //nolint:gosec // Ref names and branches are far below 4 GiB.
	h.Write(b)
}
