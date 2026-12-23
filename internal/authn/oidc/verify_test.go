package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

var now = time.Now().Truncate(time.Second)

func clock() time.Time { return now }

type key struct {
	id, alg string
	priv    any
}

var (
	rsaKey  = mustKey(rsa.GenerateKey(rand.Reader, 2048))
	p384Key = mustKey(ecdsa.GenerateKey(elliptic.P384(), rand.Reader))
	p256Key = mustKey(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	keys    = []key{{"rsa", "RS256", rsaKey}, {"p384", "ES384", p384Key}, {"p256", "ES256", p256Key}}
)

func mustKey[K any](k K, err error) K {
	if err != nil {
		panic(err)
	}
	return k
}

func public(k any) any {
	switch k := k.(type) {
	case *rsa.PrivateKey:
		return k.Public()
	case *ecdsa.PrivateKey:
		return k.Public()
	}
	panic("key type")
}

// issuer is an https OIDC issuer whose discovery document a test can change.
type issuer struct {
	*httptest.Server
	doc     map[string]string
	failing atomic.Bool
	fetches atomic.Int32
	// keys replaces the JWKS endpoint, and token serves the token endpoint,
	// when a test sets them.
	keys  http.HandlerFunc
	token http.HandlerFunc
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	is := &issuer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(is.doc)
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		is.fetches.Add(1)
		if is.failing.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if is.keys != nil {
			is.keys(w, r)
			return
		}
		set := jose.JSONWebKeySet{}
		for _, k := range keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: public(k.priv), KeyID: k.id, Algorithm: k.alg, Use: "sig"})
		}
		_ = json.NewEncoder(w).Encode(set)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) { is.token(w, r) })
	is.Server = httptest.NewTLSServer(mux)
	t.Cleanup(is.Close)
	is.doc = map[string]string{
		"issuer":                 is.URL,
		"authorization_endpoint": is.URL + "/auth",
		"token_endpoint":         is.URL + "/token",
		"jwks_uri":               is.URL + "/keys",
	}
	return is
}

func (is *issuer) config(t *testing.T) Config {
	t.Helper()
	s := fake.New(clock)
	if err := token.EnsureRevocations(t.Context(), s, now); err != nil {
		t.Fatal(err)
	}
	return Config{
		Issuer:        is.URL,
		Algorithms:    DefaultAlgorithms,
		GroupsClaim:   "groups",
		ScopeMap:      ScopeMap{"dev": {"acme/app:read"}, "ops": {"acme/*:write", "acme/app:read"}},
		RevokedBefore: token.NewRevocationCache(s, clock).SubjectBefore,
		Now:           clock,
		HTTPClient:    clientFor(is.Client().Transport),
	}
}

func (is *issuer) provider(t *testing.T, cfg Config) *Provider {
	t.Helper()
	p, err := Discover(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// alice returns alice's subject at this issuer.
func (is *issuer) alice() string {
	return authn.HumanSubject(is.URL, "alice")
}

// claimsFor returns valid ID token claims for client cli.
func (is *issuer) claimsFor() map[string]any {
	return map[string]any{
		"iss": is.URL, "aud": "cli", "sub": "alice", "email": "alice@example.com",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"groups": []any{"ops", "dev", "unmapped", "dev"},
	}
}

// sign returns a token with claims c, a map or a json.RawMessage, which keeps
// the order of its members.
func sign(t *testing.T, k key, typ string, c any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithHeader("kid", k.id)
	if typ != "" {
		opts = opts.WithType(jose.ContentType(typ))
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(k.alg), Key: k.priv}, opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	jws, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	out, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerify(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	id, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", "")
	if err != nil {
		t.Fatal(err)
	}
	want := Claims{Subject: is.alice(), Groups: []string{"dev", "ops"}, Scopes: []string{"acme/*:write", "acme/app:read"}}
	if id.Claims.Subject != want.Subject || !slices.Equal(id.Claims.Groups, want.Groups) || !slices.Equal(id.Claims.Scopes, want.Scopes) {
		t.Errorf("claims %+v, want %+v", id.Claims, want)
	}
	if id.Email != "alice@example.com" {
		t.Errorf("email %q", id.Email)
	}
}

func TestVerifyAccepted(t *testing.T) {
	is := newIssuer(t)
	cfg := is.config(t)
	p := is.provider(t, cfg)
	with := func(f func(map[string]any)) map[string]any {
		c := is.claimsFor()
		f(c)
		return c
	}
	for name, tc := range map[string]struct {
		raw   string
		nonce string
	}{
		"lowercase typ":          {sign(t, keys[0], "jwt", is.claimsFor()), ""},
		"media type typ":         {sign(t, keys[0], "application/jwt", is.claimsFor()), ""},
		"P-384":                  {sign(t, keys[1], "", is.claimsFor()), ""},
		"azp with two audiences": {sign(t, keys[0], "", with(func(c map[string]any) { c["aud"] = []string{"cli", "other"}; c["azp"] = "cli" })), ""},
		"nonce":                  {sign(t, keys[0], "", with(func(c map[string]any) { c["nonce"] = "n1" })), "n1"},
		"iat within the skew":    {sign(t, keys[0], "", with(func(c map[string]any) { c["iat"] = now.Add(token.MaxSkew).Unix() })), ""},
		"iat 10 minutes ago":     {sign(t, keys[0], "", with(func(c map[string]any) { c["iat"] = now.Add(-maxAge).Unix() })), ""},
		"nbf now":                {sign(t, keys[0], "", with(func(c map[string]any) { c["nbf"] = now.Unix() })), ""},
		"no groups":              {sign(t, keys[0], "", with(func(c map[string]any) { delete(c, "groups") })), ""},
	} {
		if _, err := p.Verify(t.Context(), tc.raw, "cli", tc.nonce); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// ES256 verifies once an operator lists it.
	cfg.Algorithms = append(slices.Clone(DefaultAlgorithms), "ES256")
	if _, err := is.provider(t, cfg).Verify(t.Context(), sign(t, keys[2], "", is.claimsFor()), "cli", ""); err != nil {
		t.Errorf("ES256 when listed: %v", err)
	}
}

func TestVerifyRefused(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	with := func(f func(map[string]any)) map[string]any {
		c := is.claimsFor()
		f(c)
		return c
	}
	set := func(k string, v any) map[string]any { return with(func(c map[string]any) { c[k] = v }) }
	del := func(k string) map[string]any { return with(func(c map[string]any) { delete(c, k) }) }
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, _ := json.Marshal(is.claimsFor())
	unsigned := head + "." + base64.RawURLEncoding.EncodeToString(body) + "."
	hs, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: []byte("0123456789abcdef0123456789abcdef")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hsJWS, err := hs.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	hsToken, _ := hsJWS.CompactSerialize()
	nullTyp, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.SignatureAlgorithm(keys[0].alg), Key: keys[0].priv}, (&jose.SignerOptions{}).WithHeader("kid", keys[0].id).WithHeader("typ", nil))
	if err != nil {
		t.Fatal(err)
	}
	nullTypJWS, err := nullTyp.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	nullTypToken, _ := nullTypJWS.CompactSerialize()

	for name, tc := range map[string]struct {
		raw   string
		nonce string
	}{
		"wrong issuer":     {sign(t, keys[0], "", set("iss", "https://other.example")), ""},
		"browser audience": {sign(t, keys[0], "", set("aud", "web")), ""},
		"expired":          {sign(t, keys[0], "", set("exp", now.Add(-time.Minute).Unix())), ""},
		"expires now":      {sign(t, keys[0], "", set("exp", now.Unix())), ""},
		"no subject":       {sign(t, keys[0], "", set("sub", "")), ""},
		"no iat":           {sign(t, keys[0], "", del("iat")), ""},
		"old iat":          {sign(t, keys[0], "", set("iat", now.Add(-maxAge-time.Second).Unix())), ""},
		"future iat":       {sign(t, keys[0], "", set("iat", now.Add(token.MaxSkew+time.Second).Unix())), ""},
		"future nbf":       {sign(t, keys[0], "", set("nbf", now.Add(time.Second).Unix())), ""},
		"access token typ": {sign(t, keys[0], "at+jwt", is.claimsFor()), ""},
		"logout token typ": {sign(t, keys[0], "logout+jwt", is.claimsFor()), ""},
		"events":           {sign(t, keys[0], "", set("events", map[string]any{})), ""},
		"scope":            {sign(t, keys[0], "", set("scope", "openid")), ""},
		"scp":              {sign(t, keys[0], "", set("scp", []string{"x"})), ""},
		"foreign azp":      {sign(t, keys[0], "", set("azp", "web")), ""},
		"two audiences":    {sign(t, keys[0], "", set("aud", []string{"cli", "other"})), ""},
		"null groups":      {sign(t, keys[0], "", set("groups", nil)), ""},
		"null group":       {sign(t, keys[0], "", set("groups", []any{"ops", nil})), ""},
		"empty group":      {sign(t, keys[0], "", set("groups", []any{""})), ""},
		"number group":     {sign(t, keys[0], "", set("groups", []any{1})), ""},
		"string groups":    {sign(t, keys[0], "", set("groups", "ops")), ""},
		"null typ":         {nullTypToken, ""},
		"null sub":         {sign(t, keys[0], "", set("sub", nil)), ""},
		"null azp":         {sign(t, keys[0], "", set("azp", nil)), ""},
		"null email":       {sign(t, keys[0], "", set("email", nil)), ""},
		"null events":      {sign(t, keys[0], "", set("events", nil)), ""},
		"null scope":       {sign(t, keys[0], "", set("scope", nil)), ""},
		"null scp":         {sign(t, keys[0], "", set("scp", nil)), ""},
		"null nbf":         {sign(t, keys[0], "", set("nbf", nil)), ""},
		"ES256 by default": {sign(t, keys[2], "", is.claimsFor()), ""},
		"unknown key":      {sign(t, key{"other", "RS256", mustKey(rsa.GenerateKey(rand.Reader, 2048))}, "", is.claimsFor()), ""},
		"alg none":         {unsigned, ""},
		"HS256":            {hsToken, ""},
		"wrong nonce":      {sign(t, keys[0], "", set("nonce", "n1")), "n2"},
		"missing nonce":    {sign(t, keys[0], "", is.claimsFor()), "n2"},
	} {
		if _, err := p.Verify(t.Context(), tc.raw, "cli", tc.nonce); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

// Only a claim named exactly sub names the subject.
func TestVerifySubjectCase(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	c := is.claimsFor()
	delete(c, "sub")
	rest, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	signed := func(members string) string {
		return sign(t, keys[0], "", json.RawMessage("{"+members+","+string(rest[1:])))
	}

	// U+017F, the long s, folds to s in encoding/json.
	for _, members := range []string{
		`"sub":"alice"`,
		`"SUB":"mallory","sub":"alice"`,
		`"sub":"alice","SUB":"mallory"`,
		`"\u017fub":"mallory","sub":"alice"`,
		`"sub":"alice","\u017fub":"mallory"`,
		`"SUB":"alice","sub":"alice"`,
		`"sub":"alice","SUB":"alice"`,
		`"SUB":"","sub":"alice"`,
		`"sub":"alice","SUB":""`,
		`"SUB":null,"sub":"alice"`,
		`"sub":"alice","SUB":null`,
	} {
		id, err := p.Verify(t.Context(), signed(members), "cli", "")
		if err != nil || id.Claims.Subject != is.alice() {
			t.Errorf("%s: subject %q, %v, want %s", members, id.Claims.Subject, err, is.alice())
		}
	}

	for _, members := range []string{
		`"name":"mallory"`,
		`"SUB":"mallory"`,
		`"Sub":"mallory"`,
		`"\u017fub":"mallory"`,
		`"SUB":"mallory","sub":""`,
		`"sub":"","SUB":"mallory"`,
		`"SUB":"mallory","sub":null`,
		`"sub":null,"SUB":"mallory"`,
		`"SUB":"mallory","sub":1`,
		`"sub":1,"SUB":"mallory"`,
	} {
		if id, err := p.Verify(t.Context(), signed(members), "cli", ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: subject %q, %v, want ErrInvalid", members, id.Claims.Subject, err)
		}
	}
}

// Only a claim named exactly iat sets the issue time that verification and the
// revocation lookup use.
func TestVerifyIssuedAtCase(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	c := is.claimsFor()
	delete(c, "iat")
	rest, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(members string, before time.Time) error {
		p.cfg.RevokedBefore = func(context.Context, string) (time.Time, bool, error) {
			return before, !before.IsZero(), nil
		}
		_, err := p.Verify(t.Context(), sign(t, keys[0], "", json.RawMessage("{"+members+","+string(rest[1:]))), "cli", "")
		return err
	}

	issued := now.Add(-time.Minute)
	iat, fresh, stale := issued.Unix(), now.Unix(), now.Add(-time.Hour).Unix()
	for _, members := range []string{
		fmt.Sprintf(`"iat":%d`, iat),
		fmt.Sprintf(`"iat":"%d"`, iat),
		fmt.Sprintf(`"iat":%d.9`, iat),
		fmt.Sprintf(`"iat":%de0`, iat),
		fmt.Sprintf(`"iat":%d.999999999`, iat),
		fmt.Sprintf(`"iat":%d.0000000001`, iat),
		fmt.Sprintf(`"iat":%d.9999999999`, iat),
		fmt.Sprintf(`"iat":"%d.999999999"`, iat),
		fmt.Sprintf(`"iat":%d999999999e-9`, iat),
		fmt.Sprintf(`"iat":%d.%s`, iat, strings.Repeat("0", 118)),
		fmt.Sprintf(`"iat":"%d.%s"`, iat, strings.Repeat("0", 118)),
		fmt.Sprintf(`"iat":%d%se-300`, iat, strings.Repeat("0", 300)),
		fmt.Sprintf(`"iat":0.%s%de310`, strings.Repeat("0", 300), iat),
		fmt.Sprintf(`"iat":%d,"IAT":%d`, iat, fresh),
		fmt.Sprintf(`"IAT":%d,"iat":%d`, fresh, iat),
		fmt.Sprintf(`"iat":"%d","IAT":%d`, iat, fresh),
		fmt.Sprintf(`"iat":%d.9,"IAT":%d`, iat, fresh),
		fmt.Sprintf(`"iat":%d,"IAT":%d`, iat, stale),
		fmt.Sprintf(`"IAT":%d,"iat":%d`, stale, iat),
	} {
		// Revocations at the issue time and just after it pin its value.
		if err := verify(members, issued); err != nil {
			t.Errorf("%s: revoked at the issue time: %v", members, err)
		}
		if err := verify(members, issued.Add(time.Nanosecond)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: revoked after the issue time: %v, want ErrInvalid", members, err)
		}
	}

	for _, members := range []string{
		`"name":"alice"`,
		fmt.Sprintf(`"IAT":%d`, fresh),
		fmt.Sprintf(`"Iat":%d`, fresh),
		fmt.Sprintf(`"iat":null,"IAT":%d`, fresh),
		fmt.Sprintf(`"IAT":%d,"iat":null`, fresh),
		fmt.Sprintf(`"iat":%d,"IAT":%d`, stale, fresh),
		fmt.Sprintf(`"IAT":%d,"iat":%d`, fresh, stale),

		// go-oidc refuses an IAT that isn't a number or a string that holds one.
		fmt.Sprintf(`"iat":%d,"IAT":[%d]`, fresh, fresh),
		fmt.Sprintf(`"iat":%d,"IAT":true`, fresh),
		fmt.Sprintf(`"iat":%d,"IAT":"today"`, fresh),
	} {
		if err := verify(members, time.Time{}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", members, err)
		}
	}
}

// Any fraction past the skew limit counts, on margit's clock too.
func TestVerifyIssuedAtSkew(t *testing.T) {
	is := newIssuer(t)
	cfg := is.config(t)
	var clk testClock
	cfg.Now = clk.now
	p := is.provider(t, cfg)
	newest := now.Add(skew).Unix()
	for _, tt := range []struct {
		clock time.Duration
		iat   string
		ok    bool
	}{
		{0, fmt.Sprintf(`%d`, newest), true},
		{0, fmt.Sprintf(`%d.9999999999`, newest-1), true},
		{0, fmt.Sprintf(`%d.0000000001`, newest), false},
		{0, fmt.Sprintf(`%d.000000001`, newest), false},
		{0, fmt.Sprintf(`%d.999999999`, newest), false},
		{0, fmt.Sprintf(`"%d.999999999"`, newest), false},
		{0, fmt.Sprintf(`%d999999999e-9`, newest), false},
		{0, fmt.Sprintf(`%d.%s`, newest, strings.Repeat("0", 300)), true},
		{0, fmt.Sprintf(`%d.%s1`, newest, strings.Repeat("0", 300)), false},
		{time.Second / 2, fmt.Sprintf(`%d.5`, newest), true},
		{time.Second / 2, fmt.Sprintf(`%d.5000000001`, newest), false},
	} {
		clk.off.Store(int64(tt.clock))
		c := is.claimsFor()
		c["iat"] = json.RawMessage(tt.iat)
		_, err := p.Verify(t.Context(), sign(t, keys[0], "", c), "cli", "")
		if tt.ok && err != nil || !tt.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("iat %s at %v: %v, want ok %v", tt.iat, clk.now(), err, tt.ok)
		}
	}
}

// Two issuers can give the same sub to different people.
func TestVerifyIssuers(t *testing.T) {
	is1, is2 := newIssuer(t), newIssuer(t)
	s := fake.New(clock)
	if err := token.RevokeSubject(t.Context(), s, is1.alice(), now, now); err != nil {
		t.Fatal(err)
	}
	cfg1, cfg2 := is1.config(t), is2.config(t)
	cfg1.RevokedBefore = token.NewRevocationCache(s, clock).SubjectBefore
	cfg2.RevokedBefore = cfg1.RevokedBefore
	p1, p2 := is1.provider(t, cfg1), is2.provider(t, cfg2)

	issued := is1.claimsFor()
	issued["iat"] = now.Add(-time.Minute).Unix()
	if _, err := p1.Verify(t.Context(), sign(t, keys[0], "", issued), "cli", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked issuer: %v, want ErrInvalid", err)
	}
	issued["iss"] = is2.URL
	id, err := p2.Verify(t.Context(), sign(t, keys[0], "", issued), "cli", "")
	if err != nil {
		t.Fatalf("other issuer: %v", err)
	}
	if id.Claims.Subject != is2.alice() || id.Claims.Subject == is1.alice() {
		t.Errorf("subject %s, want %s", id.Claims.Subject, is2.alice())
	}
}

func TestVerifyRevoked(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	issued := is.claimsFor()
	issued["iat"] = now.Add(-time.Minute).Unix()
	ahead := is.claimsFor()
	ahead["iat"] = now.Add(40 * time.Second).Unix()

	for name, tc := range map[string]struct {
		subject string
		before  time.Time
		claims  map[string]any
		err     error
	}{
		"revoked after iat":                   {is.alice(), now.Add(-time.Second), issued, ErrInvalid},
		"revoked before iat but ahead":        {is.alice(), now.Add(30 * time.Second), ahead, ErrInvalid},
		"revoked before iat":                  {is.alice(), now.Add(-time.Hour), issued, nil},
		"legacy revoked after iat":            {"oidc:alice", now.Add(-time.Second), issued, ErrInvalid},
		"legacy revoked before iat but ahead": {"oidc:alice", now.Add(30 * time.Second), ahead, ErrInvalid},
		"legacy revoked before iat":           {"oidc:alice", now.Add(-time.Hour), issued, nil},
	} {
		s := fake.New(clock)
		if err := token.RevokeSubject(t.Context(), s, tc.subject, tc.before, now); err != nil {
			t.Fatal(err)
		}
		p.cfg.RevokedBefore = token.NewRevocationCache(s, clock).SubjectBefore
		_, err := p.Verify(t.Context(), sign(t, keys[0], "", tc.claims), "cli", "")
		if (tc.err == nil) != (err == nil) || !errors.Is(err, tc.err) {
			t.Errorf("%s: %v, want %v", name, err, tc.err)
		}
	}

	// An unreadable revocations object isn't a refused login, whichever
	// subject's lookup fails.
	p.cfg.RevokedBefore = token.NewRevocationCache(fake.New(clock), clock).SubjectBefore
	if _, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", ""); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("missing revocations: %v, want a non-ErrInvalid error", err)
	}
	p.cfg.RevokedBefore = func(_ context.Context, subject string) (time.Time, bool, error) {
		if subject == "oidc:alice" {
			return time.Time{}, false, errors.New("unreadable")
		}
		return time.Time{}, false, nil
	}
	if _, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", ""); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("legacy lookup fails: %v, want a non-ErrInvalid error", err)
	}
}

// testClock is a clock a test moves forward.
type testClock struct{ off atomic.Int64 }

func (c *testClock) now() time.Time      { return now.Add(time.Duration(c.off.Load())) }
func (c *testClock) add(d time.Duration) { c.off.Add(int64(d)) }
func (is *issuer) claimsAt(t time.Time) map[string]any {
	c := is.claimsFor()
	c["iat"], c["exp"] = t.Unix(), t.Add(time.Hour).Unix()
	return c
}

// jwkJSON returns k's public JWK with use sig, with extra's members set, or
// removed where the value is nil.
func jwkJSON(t *testing.T, k key, extra map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(jose.JSONWebKey{Key: public(k.priv), KeyID: k.id, Algorithm: k.alg, Use: "sig"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for name, v := range extra {
		if v == nil {
			delete(m, name)
		} else {
			m[name] = v
		}
	}
	return m
}

// serveKeys makes the JWKS endpoint serve what set returns at each fetch.
func (is *issuer) serveKeys(set func() any) {
	is.keys = func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(set()) }
}

// A token signed with a key the IdP rotated in verifies, because a kid the
// cached JWKS lacks makes the key set fetch it again, a minute after the
// previous fetch.
func TestVerifyKeyRotation(t *testing.T) {
	is := newIssuer(t)
	var current atomic.Pointer[key]
	current.Store(&keys[0])
	is.serveKeys(func() any { return map[string]any{"keys": []any{jwkJSON(t, *current.Load(), nil)}} })
	var c testClock
	cfg := is.config(t)
	cfg.Now = c.now
	p := is.provider(t, cfg)
	if _, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsAt(c.now())), "cli", ""); err != nil {
		t.Fatalf("before rotation: %v", err)
	}
	if _, err := p.Verify(t.Context(), sign(t, keys[1], "", is.claimsAt(c.now())), "cli", ""); err == nil {
		t.Fatal("a key the IdP doesn't publish verified")
	}
	current.Store(&keys[1])
	if _, err := p.Verify(t.Context(), sign(t, keys[1], "", is.claimsAt(c.now())), "cli", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("within a minute of the last fetch: %v, want ErrInvalid", err)
	}
	c.add(fetchEvery)
	if _, err := p.Verify(t.Context(), sign(t, keys[1], "", is.claimsAt(c.now())), "cli", ""); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
	if n := is.fetches.Load(); n != 2 {
		t.Errorf("%d fetches, want 2", n)
	}
}

func TestVerifyKeyExpiry(t *testing.T) {
	is := newIssuer(t)
	var current atomic.Pointer[key]
	current.Store(&keys[0])
	is.serveKeys(func() any { return map[string]any{"keys": []any{jwkJSON(t, *current.Load(), nil)}} })
	var c testClock
	cfg := is.config(t)
	cfg.Now = c.now
	p := is.provider(t, cfg)
	verify := func() error {
		_, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsAt(c.now())), "cli", "")
		return err
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}

	// The IdP removes the key. It verifies for 15 minutes, and not after.
	current.Store(&keys[1])
	c.add(keyMaxAge)
	if err := verify(); err != nil {
		t.Errorf("at 15 minutes: %v", err)
	}
	c.add(time.Second)
	if err := verify(); !errors.Is(err, ErrInvalid) {
		t.Errorf("after 15 minutes: %v, want ErrInvalid", err)
	}
	if n := is.fetches.Load(); n != 2 {
		t.Errorf("%d fetches, want 2", n)
	}

	// Keys older than 15 minutes aren't used when the refresh fails.
	current.Store(&keys[0])
	c.add(keyMaxAge + time.Second)
	is.failing.Store(true)
	if err := verify(); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
		t.Errorf("failed refresh: %v, want ErrUnavailable", err)
	}
	c.add(fetchEvery / 2)
	if err := verify(); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
		t.Errorf("within a minute of a failed refresh: %v, want ErrUnavailable", err)
	}
	if n := is.fetches.Load(); n != 3 {
		t.Errorf("%d fetches, want 3", n)
	}
	is.failing.Store(false)
	c.add(fetchEvery / 2)
	if err := verify(); err != nil {
		t.Errorf("a minute after the failed refresh: %v", err)
	}
}

// Bad tokens make at most one fetch a minute, however many arrive at once.
func TestVerifyFetchLimit(t *testing.T) {
	is := newIssuer(t)
	var c testClock
	cfg := is.config(t)
	cfg.Now = c.now
	p := is.provider(t, cfg)
	if _, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsAt(c.now())), "cli", ""); err != nil {
		t.Fatal(err)
	}
	other := key{"rsa", "RS256", mustKey(rsa.GenerateKey(rand.Reader, 2048))}
	burst := func() {
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if _, err := p.Verify(t.Context(), sign(t, other, "", is.claimsAt(c.now())), "cli", ""); !errors.Is(err, ErrInvalid) {
					t.Errorf("bad signature: %v, want ErrInvalid", err)
				}
			})
		}
		wg.Wait()
	}
	burst()
	if n := is.fetches.Load(); n != 1 {
		t.Errorf("%d fetches within the first minute, want 1", n)
	}
	c.add(fetchEvery)
	burst()
	if n := is.fetches.Load(); n != 2 {
		t.Errorf("%d fetches after a minute, want 2", n)
	}
}

func TestVerifyKeyMatch(t *testing.T) {
	for name, tc := range map[string]struct {
		extra map[string]any
		ok    bool
	}{
		"use sig":         {nil, true},
		"no use":          {map[string]any{"use": nil}, true},
		"use enc":         {map[string]any{"use": "enc"}, false},
		"key_ops verify":  {map[string]any{"key_ops": []string{"sign", "verify"}}, true},
		"key_ops sign":    {map[string]any{"key_ops": []string{"sign"}}, false},
		"empty key_ops":   {map[string]any{"key_ops": []string{}}, false},
		"null key_ops":    {map[string]any{"key_ops": json.RawMessage("null")}, false},
		"null use":        {map[string]any{"use": json.RawMessage("null")}, false},
		"empty use":       {map[string]any{"use": ""}, false},
		"null alg":        {map[string]any{"alg": json.RawMessage("null")}, false},
		"empty alg":       {map[string]any{"alg": ""}, false},
		"no alg":          {map[string]any{"alg": nil}, true},
		"other alg":       {map[string]any{"alg": "RS384"}, false},
		"no kid":          {map[string]any{"kid": nil}, false},
		"other kid":       {map[string]any{"kid": "x"}, false},
		"unsupported alg": {map[string]any{"alg": "RS1"}, false},
	} {
		is := newIssuer(t)
		is.serveKeys(func() any {
			return map[string]any{"keys": []any{jwkJSON(t, keys[1], nil), jwkJSON(t, keys[0], tc.extra)}}
		})
		_, err := is.provider(t, is.config(t)).Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", "")
		if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A token without a kid matches every key.
	is := newIssuer(t)
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: rsaKey}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(is.claimsFor())
	jws, err := s.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := jws.CompactSerialize()
	if _, err := is.provider(t, is.config(t)).Verify(t.Context(), raw, "cli", ""); err != nil {
		t.Errorf("no kid in the token: %v", err)
	}
}

func TestParseJWKS(t *testing.T) {
	good, err := json.Marshal(jwkJSON(t, keys[0], nil))
	if err != nil {
		t.Fatal(err)
	}
	ed448 := `{"kty":"OKP","crv":"Ed448","x":"AA"}`
	for jwks, want := range map[string]int{
		`{"keys":[` + string(good) + `]}`:                                               1,
		`{"keys":[{"kty":"EC","alg":"ES256K","crv":"secp256k1"},` + string(good) + `]}`: 1,
		`{"keys":[` + ed448 + `,` + string(good) + `]}`:                                 1,
		`{}`:                       -1,
		`{"keys":null}`:            -1,
		`{"keys":[]}`:              -1,
		`{"keys":[` + ed448 + `]}`: -1,
		`{"keys":[{"kty":"RSA","n":"!","e":"AQAB"}]}`: -1,
		`{"keys":[{"kty":"RSA","key_ops":"verify"}]}`: -1,
		`{"keys":[1]}`: -1,
		`[]`:           -1,
	} {
		got, err := parseJWKS([]byte(jwks))
		if want < 0 && err == nil || want >= 0 && (err != nil || len(got) != want) {
			t.Errorf("%s: %d keys, %v", jwks, len(got), err)
		}
	}
}

// A client that disconnects doesn't cancel the fetch that other requests
// wait for.
func TestVerifyDetachedFetch(t *testing.T) {
	is := newIssuer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	is.keys = func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwkJSON(t, keys[0], nil)}})
	}
	p := is.provider(t, is.config(t))
	raw := sign(t, keys[0], "", is.claimsFor())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		_, err := p.Verify(ctx, raw, "cli", "")
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("disconnected client: %v, want context.Canceled", err)
	}
	close(release)
	if _, err := p.Verify(t.Context(), raw, "cli", ""); err != nil {
		t.Errorf("after the disconnect: %v", err)
	}
	if n := is.fetches.Load(); n != 1 {
		t.Errorf("%d fetches, want 1", n)
	}
}

func TestVerifyUnavailable(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"503":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"429":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) },
		"bad JSON": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) },
		"empty":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"keys":[]}`)) },
		"no keys":  func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) },
		"over 1 MiB": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat(" ", 1<<20)))
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwkJSON(t, keys[0], nil)}})
		},
	} {
		is := newIssuer(t)
		p := is.provider(t, is.config(t))
		is.keys = h
		_, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", "")
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalid) {
			t.Errorf("JWKS %s: %v, want ErrUnavailable", name, err)
		}
	}
}

// A JWKS of exactly maxJWKS bytes is read whole.
func TestVerifyJWKSAtLimit(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	set, err := json.Marshal(map[string]any{"keys": []any{jwkJSON(t, keys[0], nil)}})
	if err != nil {
		t.Fatal(err)
	}
	is.keys = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(" ", maxJWKS-len(set))))
		_, _ = w.Write(set)
	}
	if _, err := p.Verify(t.Context(), sign(t, keys[0], "", is.claimsFor()), "cli", ""); err != nil {
		t.Errorf("a JWKS of %d bytes: %v", maxJWKS, err)
	}
}

func TestDiscoverRefused(t *testing.T) {
	is := newIssuer(t)
	orig := maps.Clone(is.doc)
	for name, f := range map[string]func(*Config){
		"http issuer":         func(c *Config) { c.Issuer = "http" + c.Issuer[len("https"):] },
		"other issuer":        func(*Config) { is.doc["issuer"] = is.URL + "/other" },
		"issuer with slash":   func(*Config) { is.doc["issuer"] = is.URL + "/" },
		"http jwks_uri":       func(*Config) { is.doc["jwks_uri"] = "http://example.com/keys" },
		"http token endpoint": func(*Config) { is.doc["token_endpoint"] = "http://example.com/token" },
		"http auth endpoint":  func(*Config) { is.doc["authorization_endpoint"] = "http://example.com/auth" },
		"no algorithms":       func(c *Config) { c.Algorithms = nil },
		"HS256":               func(c *Config) { c.Algorithms = []string{"HS256"} },
		"lowercase":           func(c *Config) { c.Algorithms = []string{"rs256"} },
		"no RevokedBefore":    func(c *Config) { c.RevokedBefore = nil },
		"no Now":              func(c *Config) { c.Now = nil },
	} {
		is.doc = maps.Clone(orig)
		cfg := is.config(t)
		f(&cfg)
		if _, err := Discover(t.Context(), cfg); err == nil {
			t.Errorf("%s: discovered", name)
		}
	}
}

func TestNoRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/from", http.RedirectHandler("/to", http.StatusTemporaryRedirect))
	mux.HandleFunc("/to", func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/from", nil)
	resp, err := NewHTTPClient().Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Error("followed a redirect")
	}
}

func TestEndpoint(t *testing.T) {
	is := newIssuer(t)
	e := is.provider(t, is.config(t)).Endpoint()
	if e.AuthURL != is.URL+"/auth" || e.TokenURL != is.URL+"/token" {
		t.Errorf("endpoint %+v", e)
	}
}

// A canceled request isn't a refused login.
func TestVerifyCanceled(t *testing.T) {
	is := newIssuer(t)
	p := is.provider(t, is.config(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Verify(ctx, sign(t, keys[0], "", is.claimsFor()), "cli", ""); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("canceled: %v, want a non-ErrInvalid error", err)
	}
}

func TestUnavailableMark(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	get := func() error {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		resp, err := clientFor(srv.Client().Transport).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := get(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("500: %v, want ErrUnavailable", err)
	}
	srv.Close()
	if err := get(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("closed server: %v, want ErrUnavailable", err)
	}
}

// An nbf earlier in the same second as now passes.
func TestVerifyFractionalNBF(t *testing.T) {
	is := newIssuer(t)
	cfg := is.config(t)
	cfg.Now = func() time.Time { return now.Add(500 * time.Millisecond) }
	c := is.claimsFor()
	c["nbf"] = float64(now.Unix()) + 0.25
	if _, err := is.provider(t, cfg).Verify(t.Context(), sign(t, keys[0], "", c), "cli", ""); err != nil {
		t.Error(err)
	}
}
