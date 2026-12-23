package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/webui"
)

const rs256Header = `{"alg":"RS256","kid":"k1"}`

// testClock is a clock that a test moves forward.
type testClock struct {
	start time.Time
	off   atomic.Int64
}

func newTestClock() *testClock {
	return &testClock{start: time.Now().Truncate(time.Second)}
}

func (c *testClock) now() time.Time {
	return c.start.Add(time.Duration(c.off.Load()))
}

func (c *testClock) advance(d time.Duration) {
	c.off.Add(int64(d))
}

func testVerifier(t *testing.T, p *fakeIdP, now func() time.Time) *idTokenVerifier {
	t.Helper()
	v, _, err := newVerifier(t.Context(), config(authArgs(t, p.URL)), newIdPClient(), now)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// absent as a value in change removes the member.
type absent struct{}

// with returns m with the members in change replaced.
func with(m, change map[string]any) map[string]any {
	maps.Copy(m, change)
	maps.DeleteFunc(m, func(_ string, v any) bool {
		_, ok := v.(absent)
		return ok
	})
	return m
}

// idToken returns a token that is valid at now, except for change.
func (p *fakeIdP) idToken(t *testing.T, now time.Time, header string, change map[string]any) string {
	t.Helper()
	claims := map[string]any{"iss": p.URL, "sub": "alice", "aud": "forge", "iat": now.Unix(), "exp": now.Unix() + 3600, "nonce": "n"}
	raw, err := p.sign(header, with(claims, change))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// fetches returns how often the JWKS was fetched.
func (p *fakeIdP) fetches() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keyFetches
}

// serveJWKS makes f the JWKS endpoint's answer, or the normal one when f is nil.
func (p *fakeIdP) serveJWKS(f func(w http.ResponseWriter)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jwks = f
}

func checkVerdict(t *testing.T, name string, err error, ok bool) {
	t.Helper()
	if ok && err != nil || !ok && !errors.Is(err, webui.ErrSignInRefused) {
		t.Errorf("%s: %v, want ok %v", name, err, ok)
	}
}

// verifyErr returns the error of verifying raw with the nonce of idToken.
func verifyErr(ctx context.Context, v *idTokenVerifier, raw string) error {
	_, err := v.verify(ctx, raw, "n")
	return err
}

func TestVerifyClaims(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	now := c.now()
	v := testVerifier(t, p, c.now)
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }
	for _, tt := range []struct {
		name   string
		change map[string]any
		ok     bool
	}{
		{"valid", nil, true},
		{"azp", map[string]any{"azp": "forge"}, true},
		{"two audiences with azp", map[string]any{"aud": []string{"forge", "other"}, "azp": "forge"}, true},
		{"iat 10 minutes ago", map[string]any{"iat": at(-maxTokenAge)}, true},
		{"iat within the skew", map[string]any{"iat": at(maxTokenSkew)}, true},
		{"nbf now", map[string]any{"nbf": at(0)}, true},
		{"other issuer", map[string]any{"iss": "https://other.example"}, false},
		{"other audience", map[string]any{"aud": "cli"}, false},
		{"no audience", map[string]any{"aud": absent{}}, false},
		{"two audiences without azp", map[string]any{"aud": []string{"forge", "other"}}, false},
		{"foreign azp", map[string]any{"azp": "cli"}, false},
		{"two audiences, foreign azp", map[string]any{"aud": []string{"forge", "cli"}, "azp": "cli"}, false},
		{"null azp", map[string]any{"azp": nil}, false},
		{"number azp", map[string]any{"azp": 1}, false},
		{"expired", map[string]any{"exp": at(-time.Second)}, false},
		{"expires now", map[string]any{"exp": at(0)}, false},
		{"no exp", map[string]any{"exp": absent{}}, false},
		{"no iat", map[string]any{"iat": absent{}}, false},
		{"old iat", map[string]any{"iat": at(-maxTokenAge - time.Second)}, false},
		{"future iat", map[string]any{"iat": at(maxTokenSkew + time.Second)}, false},
		{"future nbf", map[string]any{"nbf": at(time.Second)}, false},
		{"null nbf", map[string]any{"nbf": nil}, false},
		{"other nonce", map[string]any{"nonce": "x"}, false},
		{"no nonce", map[string]any{"nonce": absent{}}, false},
		{"no subject", map[string]any{"sub": absent{}}, false},
		{"empty subject", map[string]any{"sub": ""}, false},
		{"null subject", map[string]any{"sub": nil}, false},
		{"null email", map[string]any{"email": nil}, false},
		{"events", map[string]any{"events": map[string]any{}}, false},
		{"scope", map[string]any{"scope": "openid"}, false},
		{"scp", map[string]any{"scp": []string{"x"}}, false},
		{"null events", map[string]any{"events": nil}, false},
		{"null scope", map[string]any{"scope": nil}, false},
		{"null scp", map[string]any{"scp": nil}, false},
	} {
		err := verifyErr(t.Context(), v, p.idToken(t, now, rs256Header, tt.change))
		checkVerdict(t, tt.name, err, tt.ok)
	}

	// Without an expected nonce, even a token without one is refused.
	_, err := v.verify(t.Context(), p.idToken(t, now, rs256Header, map[string]any{"nonce": absent{}}), "")
	checkVerdict(t, "no expected nonce", err, false)
}

// TestVerifySubject checks that only a claim named exactly sub names the
// subject. It fixes the order of the members, because encoding/json keeps the
// last one whose name matches a struct field in any case.
func TestVerifySubject(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	now := c.now().Unix()
	for _, tt := range []struct {
		members, want string // An empty want means refused.
	}{
		{`"sub":"alice"`, "alice"},
		{`"SUB":"mallory","sub":"alice"`, "alice"},
		{`"sub":"alice","SUB":"mallory"`, "alice"},
		{`"ſub":"mallory","sub":"alice"`, "alice"},
		{`"sub":"alice","ſub":"mallory"`, "alice"},
		{`"SUB":"alice","sub":"alice"`, "alice"},
		{`"sub":"alice","SUB":"alice"`, "alice"},
		{`"SUB":"","sub":"alice"`, "alice"},
		{`"sub":"alice","SUB":""`, "alice"},
		{`"SUB":null,"sub":"alice"`, "alice"},
		{`"sub":"alice","SUB":null`, "alice"},
		{`"name":"mallory"`, ""},
		{`"SUB":"mallory"`, ""},
		{`"Sub":"mallory"`, ""},
		{`"ſub":"mallory"`, ""},
		{`"SUB":"mallory","sub":""`, ""},
		{`"sub":"","SUB":"mallory"`, ""},
		{`"SUB":"mallory","sub":null`, ""},
		{`"sub":null,"SUB":"mallory"`, ""},
		{`"SUB":"mallory","sub":1`, ""},
		{`"sub":1,"SUB":"mallory"`, ""},
	} {
		claims := fmt.Sprintf(`{"iss":%q,"aud":"forge","iat":%d,"exp":%d,"nonce":"n",%s}`, p.URL, now, now+3600, tt.members)
		raw, err := p.sign(rs256Header, jsontext.Value(claims))
		if err != nil {
			t.Fatal(err)
		}
		id, err := v.verify(t.Context(), raw, "n")
		checkVerdict(t, tt.members, err, tt.want != "")
		if id.Subject != tt.want {
			t.Errorf("%s: subject %q, want %q", tt.members, id.Subject, tt.want)
		}
	}
}

// TestVerifyIdentity checks that a valid token gives the exact subject and only
// the configured claim, and that a refused token gives nothing.
func TestVerifyIdentity(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	now := c.now().Unix()
	type m = map[string]any
	for _, tt := range []struct {
		claim, members string
		want           m
	}{
		{"", `"email":"a@example.com","email_verified":true,"name":"A"`, nil},
		{"preferred_username", `"preferred_username":"Älice B","email":"a@example.com","email_verified":true,"name":"A"`, m{"preferred_username": "Älice B"}},
		{"preferred_username", `"preferred_username":""`, m{"preferred_username": ""}},
		{"preferred_username", `"name":"A"`, m{}},
		{"preferred_username", `"Preferred_Username":"bob"`, m{}},
		{"preferred_username", `"preferred_username":"a","PREFERRED_USERNAME":"bob"`, m{"preferred_username": "a"}},
		{"preferred_username", `"preferred_username":null`, m{}},
		{"preferred_username", `"preferred_username":1`, m{}},
		{"preferred_username", `"preferred_username":true`, m{}},
		{"preferred_username", `"preferred_username":["a"]`, m{}},
		{"preferred_username", `"preferred_username":{"a":"b"}`, m{}},
		{"email", `"email":"a@example.com","email_verified":true,"name":"A"`, m{"email": "a@example.com", "email_verified": true}},
		{"email", `"email":"a@example.com","email_verified":false`, m{"email": "a@example.com", "email_verified": false}},
		{"email", `"email":"a@example.com"`, m{"email": "a@example.com"}},
		{"email", `"email":"a@example.com","email_verified":"true"`, m{"email": "a@example.com"}},
		{"email", `"email":"a@example.com","email_verified":1`, m{"email": "a@example.com"}},
		{"email", `"email":"a@example.com","email_verified":null`, m{"email": "a@example.com"}},
		{"email", `"email":"a@example.com","EMAIL":"b@example.com","EMAIL_VERIFIED":true`, m{"email": "a@example.com"}},
	} {
		v.handleClaim = tt.claim
		for _, aud := range []string{"forge", "cli"} {
			claims := fmt.Sprintf(`{"iss":%q,"aud":%q,"iat":%d,"exp":%d,"nonce":"n","sub":"Alice|ö:1 ","SUB":"mallory",%s}`, p.URL, aud, now, now+3600, tt.members)
			raw, err := p.sign(rs256Header, jsontext.Value(claims))
			if err != nil {
				t.Fatal(err)
			}
			name, want := aud+" "+tt.claim+" "+tt.members, webui.Identity{}
			if aud == "forge" {
				want = webui.Identity{Subject: "Alice|ö:1 ", Claims: tt.want}
			}
			id, err := v.verify(t.Context(), raw, "n")
			checkVerdict(t, name, err, aud == "forge")
			if !reflect.DeepEqual(id, want) {
				t.Errorf("%s: identity %#v, want %#v", name, id, want)
			}
		}
	}
}

func TestVerifyHeader(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	for _, tt := range []struct {
		header string
		ok     bool
	}{
		{`{"alg":"RS256"}`, true},
		{`{"alg":"RS256","kid":"k1","typ":"jwt"}`, true},
		{`{"alg":"RS256","kid":"k1","typ":"application/jwt"}`, true},
		{`{"alg":"RS256","kid":"k1","typ":"at+jwt"}`, false},
		{`{"alg":"RS256","kid":"k1","typ":"logout+jwt"}`, false},
		{`{"alg":"RS256","kid":"k1","typ":null}`, false},
		{`{"alg":"RS256","kid":"k2"}`, false},
		{`{"alg":"RS384","kid":"k1"}`, false},
		{`{"alg":"ES256","kid":"k1"}`, false},
		{`{"alg":"HS256","kid":"k1"}`, false},
		{`{"alg":"none"}`, false},
	} {
		checkVerdict(t, tt.header, verifyErr(t.Context(), v, p.idToken(t, c.now(), tt.header, nil)), tt.ok)
	}

	// A valid signature with an algorithm the operator left out.
	conf := config(authArgs(t, p.URL))
	conf.algorithms = "ES384"
	v, _, err := newVerifier(t.Context(), conf, newIdPClient(), c.now)
	if err != nil {
		t.Fatal(err)
	}
	checkVerdict(t, "unlisted algorithm", verifyErr(t.Context(), v, p.idToken(t, c.now(), rs256Header, nil)), false)
}

func TestVerifyKeyMatch(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	for _, tt := range []struct {
		name   string
		change map[string]any
		ok     bool
	}{
		{"as served", nil, true},
		{"no use", map[string]any{"use": absent{}}, true},
		{"no alg", map[string]any{"alg": absent{}}, true},
		{"key_ops verify", map[string]any{"key_ops": []string{"sign", "verify"}}, true},
		{"use enc", map[string]any{"use": "enc"}, false},
		{"null use", map[string]any{"use": nil}, false},
		{"other alg", map[string]any{"alg": "RS384"}, false},
		{"null alg", map[string]any{"alg": nil}, false},
		{"key_ops sign", map[string]any{"key_ops": []string{"sign"}}, false},
		{"null key_ops", map[string]any{"key_ops": nil}, false},
		{"other kid", map[string]any{"kid": "k2"}, false},
		{"no kid", map[string]any{"kid": absent{}}, false},
	} {
		key := with(p.jwk(), tt.change)
		p.serveJWKS(func(w http.ResponseWriter) { writeJSON(w, map[string]any{"keys": []any{key}}) })
		err := verifyErr(t.Context(), testVerifier(t, p, c.now), p.idToken(t, c.now(), rs256Header, nil))
		checkVerdict(t, tt.name, err, tt.ok)
	}
}

func TestParseJWKS(t *testing.T) {
	b, err := json.Marshal(newIdP(t).jwk())
	if err != nil {
		t.Fatal(err)
	}
	good, ed448 := string(b), `{"kty":"OKP","crv":"Ed448","x":"AA"}`
	for _, tt := range []struct {
		jwks string
		want int
	}{
		{`{"keys":[` + good + `]}`, 1},
		{`{"keys":[{"kty":"EC","alg":"ES256K","crv":"secp256k1"},` + ed448 + `,` + good + `]}`, 1},
		{`{}`, 0},
		{`{"keys":null}`, 0},
		{`{"keys":[]}`, 0},
		{`{"keys":[` + ed448 + `]}`, 0},
		{`{"keys":[{"kty":"RSA","n":"!","e":"AQAB"}]}`, 0},
		{`{"keys":[1]}`, 0},
	} {
		if keys, err := parseJWKS([]byte(tt.jwks)); len(keys) != tt.want || (err == nil) != (tt.want > 0) {
			t.Errorf("%s: %d keys, %v, want %d", tt.jwks, len(keys), err, tt.want)
		}
	}
}

// TestVerifyUnavailable checks that a JWKS failure is an outage and never a
// refused sign-in.
func TestVerifyUnavailable(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	answer := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	good, err := json.Marshal(map[string]any{"keys": []any{p.jwk()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		jwks func(http.ResponseWriter)
	}{
		{"503", answer(http.StatusServiceUnavailable, "")},
		{"429", answer(http.StatusTooManyRequests, "")},
		{"redirect", answer(http.StatusFound, "")},
		{"bad JSON", answer(http.StatusOK, "{")},
		{"no keys", answer(http.StatusOK, `{"keys":[]}`)},
		{"over the limit", answer(http.StatusOK, strings.Repeat(" ", maxIdPResponse+1-len(good))+string(good))},
	} {
		p.serveJWKS(tt.jwks)
		err := verifyErr(t.Context(), testVerifier(t, p, c.now), p.idToken(t, c.now(), rs256Header, nil))
		if !errors.Is(err, errUnavailable) || errors.Is(err, webui.ErrSignInRefused) {
			t.Errorf("%s: %v, want errUnavailable", tt.name, err)
		}
	}

	p.serveJWKS(answer(http.StatusOK, strings.Repeat(" ", maxIdPResponse-len(good))+string(good)))
	err = verifyErr(t.Context(), testVerifier(t, p, c.now), p.idToken(t, c.now(), rs256Header, nil))
	checkVerdict(t, "at the limit", err, true)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	v := testVerifier(t, p, c.now)
	if err := verifyErr(ctx, v, p.idToken(t, c.now(), rs256Header, nil)); err == nil || errors.Is(err, webui.ErrSignInRefused) {
		t.Errorf("canceled request: %v, want an error that isn't a refusal", err)
	}
}

// TestVerifyKeyAge checks that a removed key stops verifying after 15 minutes,
// and that old keys aren't used when the refresh fails.
func TestVerifyKeyAge(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	verify := func() error {
		return verifyErr(t.Context(), v, p.idToken(t, c.now(), rs256Header, nil))
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}

	other := with(p.jwk(), map[string]any{"kid": "k2"})
	p.serveJWKS(func(w http.ResponseWriter) { writeJSON(w, map[string]any{"keys": []any{other}}) })
	c.advance(keyMaxAge)
	checkVerdict(t, "at 15 minutes", verify(), true)
	c.advance(time.Second)
	checkVerdict(t, "after 15 minutes", verify(), false)

	p.serveJWKS(func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	c.advance(keyMaxAge + time.Second)
	for range 2 {
		if err := verify(); !errors.Is(err, errUnavailable) {
			t.Errorf("failed refresh: %v, want errUnavailable", err)
		}
	}
	if n := p.fetches(); n != 3 {
		t.Errorf("%d fetches, want 3", n)
	}

	p.serveJWKS(nil)
	c.advance(keyFetchEvery)
	checkVerdict(t, "a minute after the failed refresh", verify(), true)
}

// TestVerifyFetchLimit checks that bad tokens cause at most one JWKS fetch a
// minute, however many arrive at once.
func TestVerifyFetchLimit(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	if err := verifyErr(t.Context(), v, p.idToken(t, c.now(), rs256Header, nil)); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	forged := (&fakeIdP{Server: p.Server, key: key}).idToken(t, c.now(), rs256Header, nil)
	for want := 1; want <= 2; want++ {
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				checkVerdict(t, "forged signature", verifyErr(t.Context(), v, forged), false)
			})
		}
		wg.Wait()
		if n := p.fetches(); n != want {
			t.Errorf("%d fetches, want %d", n, want)
		}
		c.advance(keyFetchEvery)
	}
}

func TestDiscoveryRefused(t *testing.T) {
	p := newIdP(t)
	for _, tt := range []struct {
		name string
		doc  map[string]any
	}{
		{"http authorization endpoint", map[string]any{"authorization_endpoint": "http://idp.example.com/auth"}},
		{"http token endpoint", map[string]any{"token_endpoint": "http://idp.example.com/token"}},
		{"http JWKS", map[string]any{"jwks_uri": "http://idp.example.com/keys"}},
		{"no JWKS", map[string]any{"jwks_uri": ""}},
		{"other issuer", map[string]any{"issuer": p.URL + "/"}},
		{"over the limit", map[string]any{"padding": strings.Repeat("x", maxIdPResponse)}},
	} {
		p.mu.Lock()
		p.doc = tt.doc
		p.mu.Unlock()
		if _, _, err := newVerifier(t.Context(), config(authArgs(t, p.URL)), newIdPClient(), time.Now); err == nil {
			t.Errorf("%s is accepted", tt.name)
		}
	}
}

func TestCheckAlgorithms(t *testing.T) {
	for _, algs := range [][]string{supportedAlgorithms, defaultAlgorithms} {
		if err := checkAlgorithms(algs); err != nil {
			t.Error(err)
		}
	}
	for _, algs := range [][]string{nil, {""}, {"none"}, {"HS256"}, {"rs256"}, {"RS256", "HS512"}} {
		if checkAlgorithms(algs) == nil {
			t.Errorf("%q is accepted", algs)
		}
	}
}

// FuzzExactSubject checks that the subject is the string named exactly sub, or
// empty, whatever other members the claims hold.
func FuzzExactSubject(f *testing.F) {
	for _, s := range []string{
		`{"sub":"alice"}`,
		`{"sub":"alice","SUB":"mallory"}`,
		`{"SUB":"mallory","sub":"alice"}`,
		`{"sub":"alice","\u017fub":"mallory"}`,
		`{"SUB":"mallory"}`,
		`{"sub":"","SUB":"mallory"}`,
		`{"sub":null}`,
		`{"sub":1}`,
		`{"sub":"alice","sub":"bob"}`,
		`{}`,
		`null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var all map[string]jsonv1.RawMessage
		var values map[string]any
		if jsonv1.Unmarshal(b, &all) != nil || jsonv1.Unmarshal(b, &values) != nil {
			return
		}
		want, ok := values["sub"].(string)
		if !ok {
			want = ""
		}
		if got := exactSubject(all); got != want {
			t.Fatalf("subject %q, want %q", got, want)
		}
	})
}

// FuzzVerifiedIdentity checks that the identity holds the exact subject and the
// configured claim, and nothing else from the token.
func FuzzVerifiedIdentity(f *testing.F) {
	for _, s := range []struct{ claim, claims string }{
		{"", `{"sub":"alice","email":"a@example.com","email_verified":true}`},
		{"email", `{"sub":"alice","email":"a@example.com","email_verified":true,"name":"A"}`},
		{"email", `{"sub":"alice","email":"a@example.com","email_verified":"true"}`},
		{"email", `{"sub":"alice","email":"a@example.com","email_verified":null}`},
		{"email", `{"sub":"alice","EMAIL":"b@example.com","EMAIL_VERIFIED":true}`},
		{"email", `{"email":"a@example.com","email":null,"email_verified":true,"email_verified":false}`},
		{"email_verified", `{"sub":"alice","email_verified":true}`},
		{"preferred_username", `{"SUB":"mallory","sub":"alice","preferred_username":"\u00c4lice","Preferred_Username":"bob"}`},
		{"preferred_username", `{"sub":"alice","preferred_username":["a"]}`},
		{"preferred_username", `{"sub":"alice","preferred_username":"\ud800"}`},
		{"sub", `{"sub":"alice","\u017fub":"mallory"}`},
		{"name", `{}`},
		{"name", `null`},
	} {
		f.Add(s.claim, []byte(s.claims))
	}
	f.Fuzz(func(t *testing.T, claim string, b []byte) {
		var all map[string]jsonv1.RawMessage
		var values map[string]any
		if jsonv1.Unmarshal(b, &all) != nil || jsonv1.Unmarshal(b, &values) != nil {
			return
		}
		var want webui.Identity
		if subject, ok := values["sub"].(string); ok {
			want.Subject = subject
		}
		if claim != "" {
			want.Claims = map[string]any{}
			if s, ok := values[claim].(string); ok {
				want.Claims[claim] = s
			}
			if verified, ok := values["email_verified"].(bool); ok && claim == "email" {
				want.Claims["email_verified"] = verified
			}
		}
		if got := verifiedIdentity(all, claim); !reflect.DeepEqual(got, want) {
			t.Fatalf("claim %q: identity %#v, want %#v", claim, got, want)
		}
	})
}

func FuzzParseJWKS(f *testing.F) {
	const ec = `{"kty":"EC","crv":"P-256","kid":"1","use":"sig","alg":"ES256","key_ops":["verify"],"x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4","y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM"}`
	f.Add([]byte(`{"keys":[` + ec + `]}`))
	f.Add([]byte(`{"keys":[` + ec + `,{"kty":"oct","alg":"HS256","k":"AA"},{"kty":"new"}]}`))
	f.Add([]byte(`{"keys":[{"kty":"RSA","n":"AQAB","e":"AQAB"}]}`))
	f.Add([]byte(`{"keys":[{"kty":"EC","crv":"P-256","x":"AA","y":"AA"}]}`))
	f.Add([]byte(`{"keys":[1]}`))
	f.Add([]byte(`{"keys":[{"key_ops":1}]}`))
	f.Add([]byte(`{"keys":[]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[`))
	f.Fuzz(func(t *testing.T, b []byte) {
		keys, err := parseJWKS(b)
		if (err == nil) != (len(keys) > 0) {
			t.Fatalf("%d keys with error %v", len(keys), err)
		}
		for _, k := range keys {
			if k.Key == nil {
				t.Fatalf("accepted the key %+v", k)
			}
		}
	})
}
