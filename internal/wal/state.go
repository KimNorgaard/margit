package wal

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"slices"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// statePrefix separates state hashes from other SHA-384 digests.
const statePrefix = "margit.v1.State\x00"

// ErrStateLength means a ref name or default branch is too long for the 4-byte
// length in the state hash, so the state has no hash.
var ErrStateLength = errors.New("wal: length doesn't fit in the state hash")

// StateHash returns the SHA-384 of m's refs, default branch and visibility,
// which each entry signs for the manifest it commits. Every visibility other
// than public hashes as private. See docs/adr/0052-signed-state-hash.md.
//
// It returns ErrStateLength for a state without a hash. A caller must refuse
// that state, because an entry with an empty hash passes as an old one.
func StateHash(m *margitv1.Manifest) ([]byte, error) {
	return hashWithFieldLimit(m, math.MaxUint32)
}

// hashWithFieldLimit takes the largest length a field may have, so tests can
// exceed it without a 4 GiB name.
func hashWithFieldLimit(m *margitv1.Manifest, maxLen uint32) ([]byte, error) {
	h := sha512.New384()
	h.Write([]byte(statePrefix))
	v := byte(margitv1.Visibility_VISIBILITY_PRIVATE)
	if manifest.Public(m.GetVisibility()) {
		v = byte(margitv1.Visibility_VISIBILITY_PUBLIC)
	}
	h.Write([]byte{v})
	if err := writeField(h, m.GetDefaultBranch(), maxLen); err != nil {
		return nil, fmt.Errorf("default branch: %w", err)
	}

	// A valid manifest's refs are sorted already, and sorting here keeps the
	// hash independent of the caller.
	refs := slices.SortedFunc(slices.Values(m.GetRefs()), func(a, b *margitv1.Ref) int { return bytes.Compare(a.GetName(), b.GetName()) })
	for _, r := range refs {
		if err := writeField(h, r.GetName(), maxLen); err != nil {
			return nil, fmt.Errorf("ref name: %w", err)
		}
		h.Write([]byte(r.GetOid()))
	}
	return h.Sum(nil), nil
}

// writeField writes b with a 4-byte big-endian length.
func writeField(h hash.Hash, b []byte, maxLen uint32) error {
	n, err := fieldLength(uint64(len(b)), maxLen)
	if err != nil {
		return err
	}
	h.Write(n)
	h.Write(b)
	return nil
}

// fieldLength encodes n in 4 big-endian bytes. It refuses an n above maxLen,
// because a truncated length would let two states share a hash.
func fieldLength(n uint64, maxLen uint32) ([]byte, error) {
	if n > uint64(maxLen) {
		return nil, fmt.Errorf("%w: %d bytes", ErrStateLength, n)
	}

	// Encoding all eight bytes avoids a uint32 conversion, which gosec flags
	// because it can't see that maxLen bounds n. The upper four are zero here.
	return binary.BigEndian.AppendUint64(nil, n)[4:], nil
}
