// Package ulid makes ULIDs for object keys.
// See docs/adr/0010-wal-write-path.md.
package ulid

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// New returns a ULID for t: 48 bits of Unix milliseconds, then 80 bits from
// crypto/rand, as 26 characters of Crockford base32. ULIDs from the same
// millisecond aren't ordered.
func New(t time.Time) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(t.UnixMilli())<<16)

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(b[6:])

	hi := binary.BigEndian.Uint64(b[:8])
	lo := binary.BigEndian.Uint64(b[8:])
	var out [26]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}
