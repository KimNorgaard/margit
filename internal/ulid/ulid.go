// Package ulid makes ULIDs for object keys.
// See docs/adr/0010-wal-write-path.md.
package ulid

import (
	"crypto/rand"
	"encoding/binary"
	"strings"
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

// Valid reports whether s is a ULID as New writes it: 26 characters of
// uppercase Crockford base32 whose value fits in 128 bits.
func Valid(s string) bool {
	if len(s) != 26 || s[0] > '7' {
		return false
	}
	for i := range len(s) {
		if strings.IndexByte(alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

// Time returns the millisecond time in a valid ULID.
func Time(s string) time.Time {
	var ms int64
	for i := range 10 {
		ms = ms<<5 | int64(strings.IndexByte(alphabet, s[i]))
	}
	return time.UnixMilli(ms)
}
