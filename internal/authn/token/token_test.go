package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var now = time.Date(2026, 12, 12, 12, 0, 0, 123456789, time.UTC)

func key(t *testing.T, b byte) Key {
	t.Helper()
	k, err := NewKey(bytes.Repeat([]byte{b}, 48))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var alice = Claims{Subject: "serviceaccount:flux", Groups: []string{"ops"}, Scopes: []string{"acme/app:read"}}

// craft MACs t with k under alg, so a test can break one claim at a time.
func craft(t *testing.T, k Key, at *margitv1.AccessToken, alg string) string {
	t.Helper()
	body, err := proto.Marshal(at)
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: alg, KeyId: k.ID, Value: k.mac(body)}})
	if err != nil {
		t.Fatal(err)
	}
	return Prefix + encoding.EncodeToString(b)
}

func claims(issued time.Time, ttl time.Duration) *margitv1.AccessToken {
	id := ulid.New(issued)
	return &margitv1.AccessToken{
		SchemaVersion: SchemaVersion, Id: id, Subject: alice.Subject,
		ExpiresAt: timestamppb.New(ulid.Time(id).Add(ttl)),
	}
}

func TestIssueVerify(t *testing.T) {
	k := key(t, 1)
	tok, id, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(Keys{k.ID: k}, tok, now)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if got.GetId() != id || got.GetSubject() != alice.Subject || !slices.Equal(got.GetGroups(), alice.Groups) || !slices.Equal(got.GetScopes(), alice.Scopes) {
		t.Errorf("claims %v, want %+v with ID %s", got, alice, id)
	}
	if want := now.Truncate(time.Millisecond).Add(time.Hour); !got.GetExpiresAt().AsTime().Equal(want) {
		t.Errorf("expires %v, want %v", got.GetExpiresAt().AsTime(), want)
	}
}

func TestMaxLifetime(t *testing.T) {
	k := key(t, 1)
	tok, _, err := Issue(k, alice, now, MaxLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(Keys{k.ID: k}, tok, now); err != nil {
		t.Errorf("a %v token: %v", MaxLifetime, err)
	}
}

// A token of exactly MaxLen bytes is issued and verifies.
func TestMaxLen(t *testing.T) {
	k := key(t, 1)
	for n := 1; ; n++ {
		tok, _, err := Issue(k, Claims{Subject: strings.Repeat("s", n)}, now, time.Hour)
		if err != nil {
			t.Fatalf("subject of %d bytes: %v", n, err)
		}
		if len(tok) < MaxLen {
			continue
		}
		if len(tok) > MaxLen {
			t.Fatalf("no subject length gives a token of %d bytes", MaxLen)
		}
		if _, err := Verify(Keys{k.ID: k}, tok, now); err != nil {
			t.Fatalf("a token of %d bytes: %v", MaxLen, err)
		}
		return
	}
}

func TestIssueRefused(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		c   Claims
		ttl time.Duration
	}{
		"no subject":    {Claims{}, time.Hour},
		"zero lifetime": {alice, 0},
		"long lifetime": {alice, MaxLifetime + time.Millisecond},
		"forge actor":   {Claims{Subject: "forge:web"}, time.Hour},
		"over 4 KiB":    {Claims{Subject: "s", Scopes: []string{strings.Repeat("a", MaxLen)}}, time.Hour},
	} {
		if _, _, err := Issue(k, tc.c, now, tc.ttl); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// Only the prefix forge: is reserved, so subjects that contain it elsewhere
// still get tokens that verify.
func TestIssueNearForgeActor(t *testing.T) {
	k := key(t, 1)
	for _, subject := range []string{"serviceaccount:forge", "oidc-0123456789abcdef0123456789abcdef:forge:web"} {
		tok, _, err := Issue(k, Claims{Subject: subject}, now, time.Hour)
		if err != nil {
			t.Errorf("Issue for %q: %v", subject, err)
			continue
		}
		if at, err := Verify(Keys{k.ID: k}, tok, now); err != nil || at.GetSubject() != subject {
			t.Errorf("Verify for %q: %v, %v", subject, at, err)
		}
	}
}

func TestVerifyRefused(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	keys := Keys{k.ID: k}
	good := craft(t, k, claims(now, time.Hour), Algorithm)
	if _, err := Verify(keys, good, now); err != nil {
		t.Fatalf("the crafted token doesn't verify: %v", err)
	}
	raw, err := encoding.DecodeString(good[len(Prefix):])
	if err != nil {
		t.Fatal(err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	signed.GetMac().GetValue()[0] ^= 1
	flipped, err := proto.Marshal(&signed)
	if err != nil {
		t.Fatal(err)
	}
	with := func(f func(*margitv1.AccessToken)) string {
		at := claims(now, time.Hour)
		f(at)
		return craft(t, k, at, Algorithm)
	}
	for name, tok := range map[string]string{
		"flipped MAC":    Prefix + encoding.EncodeToString(flipped),
		"line break":     good[:20] + "\n" + good[20:],
		"zero key":       craft(t, Key{ID: k.ID}, claims(now, time.Hour), Algorithm),
		"unknown key":    craft(t, other, claims(now, time.Hour), Algorithm),
		"algorithm":      craft(t, k, claims(now, time.Hour), "HMAC-SHA-256"),
		"schema version": with(func(at *margitv1.AccessToken) { at.SchemaVersion = 2 }),
		"lowercase ID":   with(func(at *margitv1.AccessToken) { at.Id = strings.ToLower(at.GetId()) }),
		"no subject":     with(func(at *margitv1.AccessToken) { at.Subject = "" }),
		"forge actor":    with(func(at *margitv1.AccessToken) { at.Subject = "forge:web" }),
		"no expiry":      with(func(at *margitv1.AccessToken) { at.ExpiresAt = nil }),
		"expired":        craft(t, k, claims(now.Add(-time.Hour), time.Hour), Algorithm),
		"at its expiry":  craft(t, k, claims(now.Add(-time.Hour), time.Hour+time.Duration(now.Nanosecond())%time.Millisecond), Algorithm),
		"issued ahead":   craft(t, k, claims(now.Add(MaxSkew+time.Second), time.Hour), Algorithm),
		"long lifetime":  craft(t, k, claims(now, MaxLifetime+time.Millisecond), Algorithm),
		"long ID":        with(func(at *margitv1.AccessToken) { at.Id += "0" }),
		"no prefix":      strings.TrimPrefix(good, Prefix),
		"over 4 KiB":     with(func(at *margitv1.AccessToken) { at.Scopes = []string{strings.Repeat("a", MaxLen)} }),
		"not base64":     Prefix + "!!!",
		"not a protobuf": Prefix + encoding.EncodeToString([]byte{0xff}),
		"empty":          "",
	} {
		if _, err := Verify(keys, tok, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	if _, err := Verify(keys, craft(t, k, claims(now.Add(MaxSkew-time.Second), time.Hour), Algorithm), now); err != nil {
		t.Errorf("a token issued within the skew: %v", err)
	}
}

// Verify checks the MAC before it decodes the body, so a forged token's body
// never reaches the decoder or the claim checks.
func TestVerifyMACFirst(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	expired, err := proto.Marshal(claims(now.Add(-time.Hour), time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"not a protobuf": {0xff},
		"expired":        expired,
	} {
		b, err := proto.Marshal(&margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: other.mac(body)}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(Keys{k.ID: k}, Prefix+encoding.EncodeToString(b), now); !errors.Is(err, ErrInvalid) || !strings.HasSuffix(err.Error(), ": MAC") {
			t.Errorf("%s with a bad MAC: %v, want the MAC refused", name, err)
		}
	}
}

// A key in the directory verifies tokens it signed, and its removal makes
// them fail.
func TestRotation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	tok, _, err := Issue(old, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(Keys{old.ID: old, next.ID: next}, tok, now); err != nil {
		t.Errorf("with both keys: %v", err)
	}
	if _, err := Verify(Keys{next.ID: next}, tok, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("after removing the key: %v", err)
	}
}

func TestNewKey(t *testing.T) {
	for n, ok := range map[int]bool{0: false, 31: false, 32: true, 128: true, 129: false} {
		if _, err := NewKey(bytes.Repeat([]byte{1}, n)); (err == nil) != ok {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
	secret := bytes.Repeat([]byte{1}, 48)
	k, err := NewKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	plain := sha512.Sum384(secret)
	if k.ID == hex.EncodeToString(plain[:]) || len(k.ID) != 96 {
		t.Errorf("key ID %s is the key's plain SHA-384 or not 96 hex characters", k.ID)
	}
}

// LoadKeys reads a directory laid out as kubelet mounts a Secret.
func TestLoadKeys(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "..2026_12_12_12_00_00.1")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"k1", "k2"} {
		if err := os.WriteFile(filepath.Join(data, name), bytes.Repeat([]byte(name[1:]), 40), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{"..data": filepath.Base(data), "k1": "..data/k1", "k2": "..data/k2"}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := LoadKeys(dir)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	if len(keys) != 2 {
		t.Errorf("loaded %d keys, want 2", len(keys))
	}
}

// A key file of the largest size is read whole.
func TestLoadKeysLongest(t *testing.T) {
	dir := t.TempDir()
	secret := bytes.Repeat([]byte{7}, maxKey)
	if err := os.WriteFile(filepath.Join(dir, "k"), secret, 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := LoadKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := NewKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys[want.ID]; !ok || len(keys) != 1 {
		t.Errorf("loaded %v, want only the key of all %d bytes", keys, maxKey)
	}
}

func TestLoadKeysRefused(t *testing.T) {
	for name, setup := range map[string]func(dir string) error{
		"empty":     func(string) error { return nil },
		"short key": func(dir string) error { return os.WriteFile(filepath.Join(dir, "k"), []byte("short"), 0o600) },
		"directory": func(dir string) error { return os.Mkdir(filepath.Join(dir, "k"), 0o700) },
	} {
		dir := t.TempDir()
		if err := setup(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadKeys(dir); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	dangling := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(dangling, "k")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{dangling, filepath.Join(dangling, "missing")} {
		if _, err := LoadKeys(dir); err == nil {
			t.Errorf("%s: loaded", dir)
		}
	}
}

// sign returns the encoded SignedToken of body with value as its MAC.
func sign(tb testing.TB, k Key, body, value []byte) string {
	tb.Helper()
	b, err := proto.Marshal(&margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: value}})
	if err != nil {
		tb.Fatal(err)
	}
	return encoding.EncodeToString(b)
}

// FuzzVerify verifies each input as a token, and as the claims of a token
// with a valid MAC, which no input could reach otherwise.
func FuzzVerify(f *testing.F) {
	k, err := NewKey(bytes.Repeat([]byte{1}, 48))
	if err != nil {
		f.Fatal(err)
	}
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(tok)
	f.Add(Prefix)
	f.Add("")
	for _, at := range []*margitv1.AccessToken{
		claims(now, time.Hour), claims(now.Add(-2*time.Hour), time.Hour), claims(now.Add(time.Hour), time.Hour), claims(now, 2*MaxLifetime),
		{SchemaVersion: SchemaVersion},
		{SchemaVersion: SchemaVersion + 1},
	} {
		b, err := proto.Marshal(at)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, tok := range []string{s, Prefix + sign(t, k, []byte(s), k.mac([]byte(s)))} {
			at, err := Verify(Keys{k.ID: k}, tok, now)
			if err == nil && (at.GetSubject() == "" || !ulid.Valid(at.GetId()) || !now.Before(at.GetExpiresAt().AsTime())) {
				t.Fatalf("verified %v", at)
			}
		}
	})
}

// The MAC covers the domain prefix, so a third party can check it with any
// HMAC-SHA-384 implementation.
func TestMACKnownAnswer(t *testing.T) {
	secret := bytes.Repeat([]byte{1}, 48)
	k, err := NewKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encoding.DecodeString(strings.TrimPrefix(tok, Prefix))
	if err != nil {
		t.Fatal(err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	h := hmac.New(sha512.New384, secret)
	h.Write([]byte("margit.v1.AccessToken\x00"))
	h.Write(signed.GetToken())
	if !hmac.Equal(h.Sum(nil), signed.GetMac().GetValue()) {
		t.Error("the MAC isn't HMAC-SHA-384 over the prefix and the token")
	}
}

// A Key not made by NewKey has no secret, so it neither signs nor verifies.
func TestZeroKey(t *testing.T) {
	zero := Key{ID: key(t, 1).ID}
	if _, _, err := Issue(zero, alice, now, time.Hour); !errors.Is(err, ErrInvalid) {
		t.Errorf("Issue: %v, want ErrInvalid", err)
	}
	tok := craft(t, zero, claims(now, time.Hour), Algorithm)
	if _, err := Verify(Keys{zero.ID: zero}, tok, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("Verify: %v, want ErrInvalid", err)
	}
}

// NewKey copies the secret, so the caller can clear its buffer.
func TestNewKeyCopies(t *testing.T) {
	b := bytes.Repeat([]byte{1}, 48)
	k, err := NewKey(b)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	clear(b)
	if _, err := Verify(Keys{k.ID: k}, tok, now); err != nil {
		t.Errorf("after clearing the buffer: %v", err)
	}
}

// A canonical encoding whose length isn't a multiple of 4 leaves the last
// character's low bit unused, and a lenient decoder ignores it when set.
func TestStrictBase64(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	k := key(t, 1)
	keys := Keys{k.ID: k}
	trailing := func(s string) string {
		i := strings.IndexByte(alphabet, s[len(s)-1])
		return s[:len(s)-1] + string(alphabet[i|1])
	}

	// padded adds the padding a padded decoder accepts.
	padded := func(s string) string { return s + strings.Repeat("=", (4-len(s)%4)%4) }
	var tok, state string
	for pad := ""; tok == "" || state == ""; pad += "x" {
		at := claims(now, time.Hour)
		at.Subject += pad
		if s := craft(t, k, at, Algorithm); tok == "" && len(s[len(Prefix):])%4 != 0 {
			tok = s
		}
		ls := login(now.Add(LoginLifetime))
		ls.State += pad
		s, err := SealLogin(k, ls)
		if err != nil {
			t.Fatal(err)
		}
		if state == "" && len(s)%4 != 0 {
			state = s
		}
	}
	if _, err := Verify(keys, tok, now); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLogin(keys, state, now); err != nil {
		t.Fatal(err)
	}

	for name, tok := range map[string]string{"trailing bits": trailing(tok), "padding": Prefix + padded(tok[len(Prefix):])} {
		if _, err := Verify(keys, tok, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("Verify, %s: %v, want ErrInvalid", name, err)
		}
	}
	for name, s := range map[string]string{"trailing bits": trailing(state), "padding": padded(state)} {
		if _, err := OpenLogin(keys, s, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("OpenLogin, %s: %v, want ErrInvalid", name, err)
		}
	}
}
