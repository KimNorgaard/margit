// Package pushcert handles Git's signed receive-pack requests on both
// transports. The push use case verifies the signature in pre-receive.
package pushcert

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"math"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// SSHNonce returns a fresh challenge for one SSH command. Only that
// command may accept the exact string.
func SSHNonce() string {
	var nonce [32]byte
	_, _ = rand.Read(nonce[:])
	return base64.RawURLEncoding.EncodeToString(nonce[:])
}

// HTTPNonce binds a challenge to a repository and account across pods.
// An empty result means that the advertisement must omit push-cert.
func HTTPNonce(seed []byte, repoID, accountID string, now time.Time) string {
	seconds := now.Unix()
	if !validInputs(seed, repoID, accountID) || seconds < 0 {
		return ""
	}
	timestamp := binary.BigEndian.AppendUint64(nil, uint64(seconds))
	return base64.RawURLEncoding.EncodeToString(append(timestamp, challenge(seed, repoID, accountID, timestamp)...))
}

func validInputs(seed []byte, repoID, accountID string) bool {
	return len(seed) == 48 && ulid.Valid(repoID) && ulid.Valid(accountID)
}

func challenge(seed []byte, repoID, accountID string, timestamp []byte) []byte {
	mac := hmac.New(sha512.New384, seed)
	mac.Write([]byte("margit.v1.PushNonce\x00" + repoID + accountID))
	mac.Write(timestamp)
	return mac.Sum(nil)
}

// CheckHTTP checks freshness at the flush after push-cert-end. A slow
// pack upload or a retry does not change that decision (ADR 0139).
func CheckHTTP(seed []byte, repoID, accountID, nonce string, now time.Time) bool {
	const size = 8 + sha512.Size384
	enc := base64.RawURLEncoding.Strict()
	if !validInputs(seed, repoID, accountID) || len(nonce) != enc.EncodedLen(size) {
		return false
	}
	raw, err := enc.DecodeString(nonce)
	if err != nil || len(raw) != size {
		return false
	}
	sec := binary.BigEndian.Uint64(raw)
	if sec > math.MaxInt64 || !hmac.Equal(raw[8:], challenge(seed, repoID, accountID, raw[:8])) {
		return false
	}
	// Allow for forward clock skew as in ADR 0028.
	age := now.Sub(time.Unix(int64(sec), 0))
	return age >= -time.Minute && age <= 5*time.Minute
}
