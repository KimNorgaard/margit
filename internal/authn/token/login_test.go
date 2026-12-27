package token

import (
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func login(expires time.Time) *margitv1.LoginState {
	return &margitv1.LoginState{SchemaVersion: LoginSchemaVersion, State: "s", Nonce: "n", CodeVerifier: "v", ExpiresAt: timestamppb.New(expires)}
}

func TestLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	s, err := SealLogin(old, login(now.Add(LoginLifetime)))
	if err != nil {
		t.Fatal(err)
	}

	// A login started on one key ends after a rotation to the next.
	ls, err := OpenLogin(Keys{old.ID: old, next.ID: next}, s, now)
	if err != nil {
		t.Fatal(err)
	}
	if ls.GetState() != "s" || ls.GetNonce() != "n" || ls.GetCodeVerifier() != "v" {
		t.Errorf("login %v", ls)
	}

	// A login started on a pod whose clock runs MaxSkew ahead.
	ahead, err := SealLogin(old, login(now.Add(LoginLifetime+MaxSkew)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLogin(Keys{old.ID: old}, ahead, now); err != nil {
		t.Errorf("clock skew: %v", err)
	}
}

// A login state of exactly maxLogin bytes opens.
func TestOpenLoginLongest(t *testing.T) {
	k := key(t, 1)
	for n := 1; ; n++ {
		ls := login(now.Add(LoginLifetime))
		ls.State = strings.Repeat("s", n)
		s, err := SealLogin(k, ls)
		if err != nil {
			t.Fatal(err)
		}
		if len(s) < maxLogin {
			continue
		}
		if len(s) > maxLogin {
			t.Fatalf("no state length gives a login state of %d bytes", maxLogin)
		}
		if _, err := OpenLogin(Keys{k.ID: k}, s, now); err != nil {
			t.Fatalf("a login state of %d bytes: %v", maxLogin, err)
		}
		return
	}
}

// A login state for an approval has a valid MAC and fits the cookie, so only its
// schema version refuses it.
func TestOpenLoginApproval(t *testing.T) {
	const id = "01JF0000000000000000000009"
	random := strings.Repeat("r", 43)
	k := key(t, 1)
	s, err := SealLogin(k, &margitv1.LoginState{
		SchemaVersion: 2, State: random, Nonce: random, CodeVerifier: random,
		ExpiresAt: timestamppb.New(now.Add(LoginLifetime)),
		Org:       strings.Repeat("o", 39), Repo: strings.Repeat("r", 100),
		RepoId: id, PullRequestId: id, VersionId: id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(s) > maxLogin {
		t.Errorf("the longest names give %d bytes, over %d", len(s), maxLogin)
	}
	_, err = OpenLogin(Keys{k.ID: k}, s, now)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "login schema version 2") {
		t.Errorf("OpenLogin = %v, want a refused schema version", err)
	}
}

func TestOpenLoginRefused(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	seal := func(ls *margitv1.LoginState) string {
		s, err := SealLogin(k, ls)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	with := func(f func(*margitv1.LoginState)) string {
		ls := login(now.Add(LoginLifetime))
		f(ls)
		return seal(ls)
	}
	good := seal(login(now.Add(LoginLifetime)))
	raw, _ := encoding.DecodeString(good)
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	signed.GetMac().GetValue()[0] ^= 1
	flipped, _ := proto.Marshal(&signed)
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, err := SealLogin(key(t, 2), login(now.Add(LoginLifetime)))
	if err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]string{
		"flipped MAC":    encoding.EncodeToString(flipped),
		"unknown key":    other,
		"access token":   strings.TrimPrefix(tok, Prefix),
		"expired":        seal(login(now)),
		"expires late":   seal(login(now.Add(LoginLifetime + MaxSkew + time.Second))),
		"schema version": with(func(ls *margitv1.LoginState) { ls.SchemaVersion = 2 }),
		"empty state":    with(func(ls *margitv1.LoginState) { ls.State = "" }),
		"empty nonce":    with(func(ls *margitv1.LoginState) { ls.Nonce = "" }),
		"empty verifier": with(func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }),
		"over 1 KiB":     with(func(ls *margitv1.LoginState) { ls.State = strings.Repeat("s", maxLogin) }),
		"line break":     good[:10] + "\n" + good[10:],
		"not base64":     "!!!",
		"not a protobuf": encoding.EncodeToString([]byte{0xff}),
		"empty":          "",
	} {
		if _, err := OpenLogin(keys, s, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}

	// A MAC under another algorithm name, and one by a Key with no secret.
	body, _ := proto.Marshal(login(now.Add(LoginLifetime)))
	craft := func(k Key, alg string) string {
		b, _ := proto.Marshal(&margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: alg, KeyId: k.ID, Value: k.macWith(loginPrefix, body)}})
		return encoding.EncodeToString(b)
	}
	if _, err := OpenLogin(keys, craft(k, "HMAC-SHA-256"), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("algorithm: %v", err)
	}
	zero := Key{ID: k.ID}
	if _, err := OpenLogin(Keys{zero.ID: zero}, craft(zero, Algorithm), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v", err)
	}

	if _, err := SealLogin(Key{}, login(now)); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v", err)
	}
}

// FuzzOpenLogin opens each input as a cookie, and as the login state of a
// cookie with a valid MAC, which no input could reach otherwise.
func FuzzOpenLogin(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s, err := SealLogin(k, login(now.Add(time.Minute)))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s)
	f.Add("")
	for _, ls := range []*margitv1.LoginState{
		login(now.Add(time.Minute)), login(now), login(now.Add(2 * LoginLifetime)), {SchemaVersion: LoginSchemaVersion}, {SchemaVersion: LoginSchemaVersion + 1},
	} {
		b, err := proto.Marshal(ls)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, cookie := range []string{s, sign(t, k, []byte(s), k.macWith(loginPrefix, []byte(s)))} {
			ls, err := OpenLogin(Keys{k.ID: k}, cookie, now)
			if err == nil && (ls.GetState() == "" || ls.GetNonce() == "" || ls.GetCodeVerifier() == "" || !now.Before(ls.GetExpiresAt().AsTime())) {
				t.Fatalf("opened %v", ls)
			}
		}
	})
}
