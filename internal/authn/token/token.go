// Package token issues and verifies margit access tokens. See
// docs/adr/0022-access-tokens.md.
package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// Prefix starts every token, so secret scanners can find leaked ones.
	Prefix = "mgt_"
	// Algorithm is the only MAC algorithm.
	Algorithm = "HMAC-SHA-384"
	// SchemaVersion is the only AccessToken schema version.
	SchemaVersion = 1
	// MaxLifetime caps how long any token is valid.
	MaxLifetime = 366 * 24 * time.Hour
	// MaxLen caps an encoded token, so it fits in proxies' header limits.
	MaxLen = 4096

	minKey = 32

	// HMAC hashes a key longer than SHA-384's block, so a longer key's plain
	// hash would be the MAC key. maxKey keeps keys within one block.
	maxKey = 128

	// MaxSkew is how far ahead of the verifier an issuer's clock may run.
	MaxSkew = time.Minute

	macPrefix   = "margit.v1.AccessToken\x00"
	keyIDPrefix = "margit.v1.TokenKeyID\x00"
)

// ErrInvalid means a token or a key fails a check.
var ErrInvalid = errors.New("token: invalid")

var encoding = base64.RawURLEncoding.Strict()

// Key is one HMAC key.
type Key struct {
	// ID is the lowercase hex SHA-384 of a prefix and the key, so it never
	// reveals the key.
	ID     string
	secret []byte
}

// NewKey returns the key for 32 to 128 bytes of secret.
func NewKey(secret []byte) (Key, error) {
	if len(secret) < minKey || len(secret) > maxKey {
		return Key{}, fmt.Errorf("%w: a key is %d to %d bytes, not %d", ErrInvalid, minKey, maxKey, len(secret))
	}
	sum := sha512.Sum384(append([]byte(keyIDPrefix), secret...))
	return Key{ID: hex.EncodeToString(sum[:]), secret: bytes.Clone(secret)}, nil
}

// Keys maps key IDs to keys.
type Keys map[string]Key

// LoadKeys reads every key in dir, a mounted Secret. It skips names that
// start with ".", which kubelet uses for its own entries, and follows links.
func LoadKeys(dir string) (Keys, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	keys := Keys{}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := readKey(path)
		if err != nil {
			return nil, err
		}
		k, err := NewKey(b)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, path)
		}
		keys[k.ID] = k
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no keys in %s", ErrInvalid, dir)
	}
	return keys, nil
}

// readKey reads at most one byte more than a key can hold, so a large file
// fails NewKey without filling memory.
func readKey(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- LoadKeys joins the operator's key directory and an entry it listed there.
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s isn't a regular file", ErrInvalid, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxKey+1))
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	return b, nil
}

// Claims is what a new token asserts.
type Claims struct {
	Subject string
	Groups  []string
	Scopes  []string
}

// Issue returns a token for c, valid for ttl from now, and its ID.
func Issue(k Key, c Claims, now time.Time, ttl time.Duration) (tok, id string, err error) {
	if c.Subject == "" {
		return "", "", fmt.Errorf("%w: no subject", ErrInvalid)
	}
	if ttl <= 0 || ttl > MaxLifetime {
		return "", "", fmt.Errorf("%w: lifetime %v outside (0, %v]", ErrInvalid, ttl, MaxLifetime)
	}

	// The ULID keeps milliseconds, so the expiry counts from the same time.
	id = ulid.New(now)
	tok, err = signToken(k, &margitv1.AccessToken{
		SchemaVersion: SchemaVersion,
		Id:            id,
		Subject:       c.Subject,
		Groups:        c.Groups,
		Scopes:        c.Scopes,
		ExpiresAt:     timestamppb.New(ulid.Time(id).Add(ttl)),
	})
	if err != nil {
		return "", "", err
	}
	return tok, id, nil
}

// signToken returns t and its MAC by k as a token string.
func signToken(k Key, t *margitv1.AccessToken) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: key not made by NewKey", ErrInvalid)
	}
	if authn.IsForgeActor(t.GetSubject()) {
		return "", fmt.Errorf("%w: subject is reserved for merge cancellations", ErrInvalid)
	}
	body, err := proto.Marshal(t)
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	signed, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.mac(body)},
	})
	if err != nil {
		return "", fmt.Errorf("token: %w", err)
	}
	tok := Prefix + encoding.EncodeToString(signed)
	if len(tok) > MaxLen {
		return "", fmt.Errorf("%w: %d bytes, over %d", ErrInvalid, len(tok), MaxLen)
	}
	return tok, nil
}

// valid reports whether k came from NewKey, so a zero Key never signs or
// verifies with an empty secret.
func (k Key) valid() bool {
	return len(k.secret) >= minKey
}

func (k Key) mac(body []byte) []byte {
	return k.macWith(macPrefix, body)
}

// macWith MACs body after a domain prefix, so a message of one kind never
// verifies as another.
func (k Key) macWith(prefix string, body []byte) []byte {
	h := hmac.New(sha512.New384, k.secret)
	h.Write([]byte(prefix))
	h.Write(body)
	return h.Sum(nil)
}

// Verify checks tok's MAC with one of keys and its claims against now, and
// returns the claims. It doesn't check revocation. Every failure wraps
// ErrInvalid.
func Verify(keys Keys, tok string, now time.Time) (*margitv1.AccessToken, error) {
	// The decoder skips CR and LF, so only a refusal here keeps a token to
	// one canonical string.
	if len(tok) > MaxLen || !strings.HasPrefix(tok, Prefix) || strings.ContainsAny(tok, "\r\n") {
		return nil, fmt.Errorf("%w: not a margit token", ErrInvalid)
	}
	raw, err := encoding.DecodeString(tok[len(Prefix):])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	mac := signed.GetMac()
	if mac.GetAlgorithm() != Algorithm {
		return nil, fmt.Errorf("%w: algorithm %q", ErrInvalid, mac.GetAlgorithm())
	}
	k, ok := keys[mac.GetKeyId()]
	if !ok || !k.valid() {
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	}
	if !hmac.Equal(k.mac(signed.GetToken()), mac.GetValue()) {
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	var t margitv1.AccessToken
	if err := proto.Unmarshal(signed.GetToken(), &t); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if t.GetSchemaVersion() != SchemaVersion {
		return nil, fmt.Errorf("%w: schema version %d", ErrInvalid, t.GetSchemaVersion())
	}
	if !ulid.Valid(t.GetId()) || t.GetSubject() == "" {
		return nil, fmt.Errorf("%w: ID or subject", ErrInvalid)
	}
	issued, expires := ulid.Time(t.GetId()), t.GetExpiresAt().AsTime()
	switch {
	case !now.Before(expires):
		return nil, fmt.Errorf("%w: %w", ErrInvalid, refusedToken(&t, "expired"))
	case issued.After(now.Add(MaxSkew)):
		return nil, fmt.Errorf("%w: %w", ErrInvalid, refusedToken(&t, "issued in the future"))
	case expires.Sub(issued) > MaxLifetime:
		return nil, fmt.Errorf("%w: %w", ErrInvalid, refusedToken(&t, "has a lifetime over "+MaxLifetime.String()))
	case authn.IsForgeActor(t.GetSubject()):
		return nil, fmt.Errorf("%w: %w", ErrInvalid, refusedToken(&t, "has a reserved subject"))
	}
	return &t, nil
}
