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

// approvalLogin returns the state of a sign-in for an approval, with the longest
// names and random values.
func approvalLogin(expires time.Time) *margitv1.LoginState {
	random := strings.Repeat("r", 43)
	return &margitv1.LoginState{
		SchemaVersion: 2, State: random, Nonce: random, CodeVerifier: random,
		ExpiresAt: timestamppb.New(expires),
		Org:       strings.Repeat("o", 39), Repo: strings.Repeat("r", 100),
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
	}
}

// loginCookie returns ls with a valid MAC by k, whatever ls holds.
func loginCookie(tb testing.TB, k Key, ls *margitv1.LoginState) string {
	tb.Helper()
	body := marshal(tb, ls)
	return sign(tb, k, body, k.macWith(loginPrefix, body))
}

func TestApprovalLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	want := approvalLogin(now.Add(LoginLifetime))
	s, err := SealApprovalLogin(old, want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenApprovalLogin(keys, s, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
	if _, err := OpenApprovalLogin(keys, s, now.Add(LoginLifetime)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired: %v, want ErrInvalid", err)
	}
	if _, err := SealApprovalLogin(Key{}, want); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
}

// An ordinary login and a sign-in for an approval share a cookie and a MAC
// domain, so only the schema version keeps them apart.
func TestLoginKindsNotInterchangeable(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	ordinary, approval := login(now.Add(LoginLifetime)), approvalLogin(now.Add(LoginLifetime))

	if _, err := OpenLogin(keys, loginCookie(t, k, approval), now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "login schema version 2") {
		t.Errorf("OpenLogin = %v, want a refused schema version", err)
	}
	if _, err := OpenApprovalLogin(keys, loginCookie(t, k, ordinary), now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "login schema version 1") {
		t.Errorf("OpenApprovalLogin = %v, want a refused schema version", err)
	}
	if s, err := SealLogin(k, approval); s != "" || !errors.Is(err, ErrInvalid) {
		t.Errorf("SealLogin = %q, %v, want ErrInvalid", s, err)
	}
	if s, err := SealApprovalLogin(k, ordinary); s != "" || !errors.Is(err, ErrInvalid) {
		t.Errorf("SealApprovalLogin = %q, %v, want ErrInvalid", s, err)
	}
}

// Both directions refuse an ordinary login that names any part of a version to
// approve.
func TestOrdinaryLoginTarget(t *testing.T) {
	const id = "01JF0000000000000000000009"
	k := key(t, 1)
	for name, change := range map[string]func(*margitv1.LoginState){
		"org":             func(ls *margitv1.LoginState) { ls.Org = "acme" },
		"repo":            func(ls *margitv1.LoginState) { ls.Repo = "app" },
		"repository ID":   func(ls *margitv1.LoginState) { ls.RepoId = id },
		"pull request ID": func(ls *margitv1.LoginState) { ls.PullRequestId = id },
		"version ID":      func(ls *margitv1.LoginState) { ls.VersionId = id },
	} {
		ls := login(now.Add(LoginLifetime))
		change(ls)
		if s, err := SealLogin(k, ls); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "names a version") {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid", name, s, err)
		}
		got, err := OpenLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "names a version") {
			t.Errorf("%s: opened %v, %v, want ErrInvalid", name, got, err)
		}
	}
}

// Both directions refuse a sign-in that doesn't name one version in full.
func TestApprovalLoginFields(t *testing.T) {
	const lower = "01jf0000000000000000000009"
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.LoginState)
		want   string
	}{
		"schema version":     {func(ls *margitv1.LoginState) { ls.SchemaVersion = 3 }, "schema version 3"},
		"no state":           {func(ls *margitv1.LoginState) { ls.State = "" }, "empty login state field"},
		"no nonce":           {func(ls *margitv1.LoginState) { ls.Nonce = "" }, "empty login state field"},
		"no verifier":        {func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }, "empty login state field"},
		"no org":             {func(ls *margitv1.LoginState) { ls.Org = "" }, "organization"},
		"invalid org":        {func(ls *margitv1.LoginState) { ls.Org = "Acme" }, "organization"},
		"no repo":            {func(ls *margitv1.LoginState) { ls.Repo = "" }, "repository"},
		"every repo":         {func(ls *margitv1.LoginState) { ls.Repo = "*" }, "repository"},
		"no repository ID":   {func(ls *margitv1.LoginState) { ls.RepoId = "" }, "repository ID"},
		"repository ID":      {func(ls *margitv1.LoginState) { ls.RepoId = lower }, "repository ID"},
		"no pull request ID": {func(ls *margitv1.LoginState) { ls.PullRequestId = "" }, "pull request ID"},
		"pull request ID":    {func(ls *margitv1.LoginState) { ls.PullRequestId = lower }, "pull request ID"},
		"no version ID":      {func(ls *margitv1.LoginState) { ls.VersionId = "" }, "version ID"},
		"version ID":         {func(ls *margitv1.LoginState) { ls.VersionId = lower }, "version ID"},
	} {
		ls := approvalLogin(now.Add(LoginLifetime))
		tc.change(ls)
		if s, err := SealApprovalLogin(k, ls); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenApprovalLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

func TestOpenLoginRefused(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	seal := func(ls *margitv1.LoginState) string { return loginCookie(t, k, ls) }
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
		approvalLogin(now.Add(time.Minute)), login(now.Add(time.Minute)), login(now), login(now.Add(2 * LoginLifetime)), {SchemaVersion: LoginSchemaVersion}, {SchemaVersion: LoginSchemaVersion + 1},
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

			// Whatever opens as a sign-in for an approval can be sealed as one, and
			// never opens as an ordinary login.
			approval, approvalErr := OpenApprovalLogin(Keys{k.ID: k}, cookie, now)
			if approvalErr != nil {
				continue
			}
			if err == nil {
				t.Fatalf("opened as both kinds: %v", approval)
			}
			if _, err := SealApprovalLogin(k, approval); err != nil {
				t.Fatalf("opened %v, which SealApprovalLogin refuses: %v", approval, err)
			}
		}
	})
}
