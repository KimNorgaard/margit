package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/KimNorgaard/margit/internal/transport/webui"
)

const (
	idpTimeout = 10 * time.Second

	// maxIdPResponse bounds the body of every response from the IdP.
	maxIdPResponse = 1 << 20

	// maxTokenAge and maxTokenSkew match storage, which verifies the same ID
	// token again.
	maxTokenAge  = 10 * time.Minute
	maxTokenSkew = time.Minute
)

var (
	// errUnavailable means the IdP couldn't be reached or sent an unusable
	// answer, so the sign-in fails with 503 and not as refused.
	errUnavailable = errors.New("identity provider unavailable")

	// errIDToken is the only error for a token that fails a check. go-oidc's
	// errors quote claims, which must not reach the log.
	errIDToken = fmt.Errorf("%w: invalid ID token", webui.ErrSignInRefused)
)

// supportedAlgorithms lists what -oidc-algorithms may name. HMAC and none
// would let anyone who knows the client secret, or no one, sign a token.
var supportedAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// defaultAlgorithms leaves out ES256 and EdDSA. See docs/architecture.md.
var defaultAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES384", "ES512"}

func checkAlgorithms(algs []string) error {
	if len(algs) == 0 {
		return errors.New("no signature algorithms")
	}
	for _, a := range algs {
		if !slices.Contains(supportedAlgorithms, a) {
			return fmt.Errorf("signature algorithm %q isn't one of %v", a, supportedAlgorithms)
		}
	}
	return nil
}

// newIdPClient returns the client for every request to the IdP. It follows no
// redirect, so a redirect can't carry a code, verifier or secret elsewhere.
func newIdPClient() *http.Client {
	return &http.Client{
		Timeout:   idpTimeout,
		Transport: idpTransport{http.DefaultTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the identity provider redirected")
		},
	}
}

// idpTransport wraps network errors and 5xx replies in errUnavailable, and
// bounds response bodies, which go-oidc reads whole.
type idpTransport struct{ next http.RoundTripper }

func (t idpTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnavailable, err)
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s %s", errUnavailable, r.URL.Redacted(), resp.Status)
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxIdPResponse)
	return resp, nil
}

// idTokenVerifier verifies ID tokens from one issuer for one client, by the
// rules of docs/spec/09-auth.md section 7.2. Storage applies the groups claim
// and revocations when it creates the session.
type idTokenVerifier struct {
	clientID    string
	handleClaim string
	oidc        *gooidc.IDTokenVerifier
	now         func() time.Time
}

// newVerifier discovers the issuer. It refuses an issuer, or an authorization,
// token or JWKS endpoint, that isn't https.
func newVerifier(ctx context.Context, c authConfig, hc *http.Client, now func() time.Time) (*idTokenVerifier, oauth2.Endpoint, error) {
	var none oauth2.Endpoint
	algs := c.allowedAlgorithms()
	if err := checkAlgorithms(algs); err != nil {
		return nil, none, err
	}
	if err := checkHTTPS("issuer", c.issuer); err != nil {
		return nil, none, err
	}
	p, err := gooidc.NewProvider(gooidc.ClientContext(ctx, hc), c.issuer)
	if err != nil {
		return nil, none, fmt.Errorf("oidc discovery: %w", err)
	}
	var doc struct {
		JWKSURI string   `json:"jwks_uri"`
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := p.Claims(&doc); err != nil {
		return nil, none, fmt.Errorf("oidc discovery: %w", err)
	}
	endpoint := p.Endpoint()
	// Auto-detection retries a single-use code even after a lost reply.
	switch {
	case doc.Methods == nil || slices.Contains(doc.Methods, "client_secret_basic"):
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	case slices.Contains(doc.Methods, "client_secret_post"):
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil, none, errors.New("oidc: token endpoint does not accept a client secret")
	}
	for name, u := range map[string]string{"authorization_endpoint": endpoint.AuthURL, "token_endpoint": endpoint.TokenURL, "jwks_uri": doc.JWKSURI} {
		if err := checkHTTPS(name, u); err != nil {
			return nil, none, err
		}
	}
	v := gooidc.NewVerifier(c.issuer, newKeySet(doc.JWKSURI, hc, algs, now), &gooidc.Config{
		ClientID:             c.clientID,
		SupportedSigningAlgs: algs,
		Now:                  now,
	})
	return &idTokenVerifier{clientID: c.clientID, handleClaim: c.handleClaim, oidc: v, now: now}, endpoint, nil
}

func checkHTTPS(name, s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != httpsScheme || u.Host == "" {
		return fmt.Errorf("oidc: %s %q isn't an https URL", name, s)
	}
	return nil
}

// verify returns the identity in a valid token, and errIDToken for a token that
// fails a check. An unreachable IdP wraps errUnavailable, and an ended request
// returns the context's error.
func (v *idTokenVerifier) verify(ctx context.Context, raw, nonce string) (webui.Identity, error) {
	var none webui.Identity
	now := v.now()
	var unavailable error
	t, err := v.oidc.Verify(context.WithValue(ctx, unavailableKey{}, &unavailable), raw)
	var all map[string]json.RawMessage
	switch {
	case unavailable != nil:
		return none, unavailable
	case ctx.Err() != nil:
		return none, ctx.Err()
	case err != nil || !validType(raw) || t.Claims(&all) != nil || !v.validClaims(t, all, nonce, now):
		return none, errIDToken
	}
	return verifiedIdentity(all, v.handleClaim), nil
}

// verifiedIdentity reads the subject and handleClaim, by exact name, from the
// claims of a verified token. It leaves out a missing or mistyped claim, which
// must not block the sign-in.
func verifiedIdentity(all map[string]json.RawMessage, handleClaim string) webui.Identity {
	id := webui.Identity{Subject: exactSubject(all)}
	if handleClaim == "" {
		return id
	}
	id.Claims = map[string]any{}

	// A null decodes to a nil pointer, and a missing claim fails to decode.
	var s *string
	if err := json.Unmarshal(all[handleClaim], &s); err == nil && s != nil {
		id.Claims[handleClaim] = *s
	}
	if handleClaim == "email" {
		var verified *bool
		if err := json.Unmarshal(all["email_verified"], &verified); err == nil && verified != nil {
			id.Claims["email_verified"] = *verified
		}
	}
	return id
}

// validType refuses JOSE types other than an ID token's. The signature has
// been checked, so the header is trusted.
func validType(raw string) bool {
	head, _, _ := strings.Cut(raw, ".")
	b, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return false
	}
	var h map[string]json.RawMessage
	if err := json.Unmarshal(b, &h); err != nil {
		return false
	}
	v, ok := h["typ"]
	if !ok {
		return true
	}

	// A null typ decodes to "" and fails the comparison.
	var typ string
	err = json.Unmarshal(v, &typ)
	return err == nil && (strings.EqualFold(typ, "JWT") || strings.EqualFold(typ, "application/jwt"))
}

// idTokenClaims are the claims go-oidc doesn't check or expose.
type idTokenClaims struct {
	AZP    *string          `json:"azp"`
	NBF    *json.Number     `json:"nbf"`
	Email  string           `json:"email"`
	Events *json.RawMessage `json:"events"`
	Scope  *json.RawMessage `json:"scope"`
	SCP    *json.RawMessage `json:"scp"`
}

// exactSubject returns the claim named exactly sub, or "" if it is missing or
// not a string. encoding/json matches struct fields in any case, so a struct,
// go-oidc's IDToken included, can hold the value of SUB instead.
func exactSubject(all map[string]json.RawMessage) string {
	var sub string
	if err := json.Unmarshal(all["sub"], &sub); err != nil {
		return ""
	}
	return sub
}

// exactIssuedAt returns the claim named exactly iat, once without its fraction
// and once rounded up to a nanosecond. Both are the zero time if the claim is
// missing or not a number. go-oidc's IssuedAt can hold the value of IAT instead,
// for the reason exactSubject gives. The accepted forms are go-oidc's, a number
// or a string that holds one.
//
// The age limit compares issued, as storage does. The skew limit compares ceil,
// because dropping the fraction would let a token run up to a second further
// ahead.
func exactIssuedAt(all map[string]json.RawMessage) (issued, ceil time.Time) {
	var n json.Number
	if err := json.Unmarshal(all["iat"], &n); err != nil || n == "" {
		return time.Time{}, time.Time{}
	}
	return parseSeconds(n.String())
}

// parseSeconds reads the JSON number s as seconds since the Unix epoch, without
// its fraction and rounded up to a nanosecond. Both results are the zero time
// from 1e18 seconds in either direction, which no check accepts. It matches
// storage, which reads iat again. A float64 would round 1760000000.999999999 up,
// and storage could then refuse a token that the forge accepts.
//
// The work is linear in the length of s, whatever its exponent.
func parseSeconds(s string) (issued, ceil time.Time) {
	mantissa, exponent := s, "0"
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, exponent = s[:i], s[i+1:]
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")

	// Atoi returns the nearest int for an exponent out of range. Past the
	// limit, the number is too large or under a nanosecond for any digits.
	exp, _ := strconv.Atoi(exponent)
	limit := len(s) + 20
	point := len(digits) - len(fraction) + min(max(exp, -limit), limit)
	if digits != "" && point > 18 {
		return time.Time{}, time.Time{}
	}

	// digit returns the digit at i, with zeros on both sides of digits.
	digit := func(i int) int64 {
		if i < 0 || i >= len(digits) {
			return 0
		}
		return int64(digits[i] - '0')
	}
	var sec, nsec int64
	for i := range point {
		sec = sec*10 + digit(i)
	}
	for i := range 9 {
		nsec = nsec*10 + digit(point+i)
	}
	if negative {
		return time.Unix(-sec, 0), time.Unix(-sec, -nsec)
	}
	if rest := digits[min(max(point+9, 0), len(digits)):]; strings.Trim(rest, "0") != "" {
		nsec++
	}
	return time.Unix(sec, 0), time.Unix(sec, nsec)
}

// validClaims checks the claims of t, which all holds by exact name.
func (v *idTokenVerifier) validClaims(t *gooidc.IDToken, all map[string]json.RawMessage, nonce string, now time.Time) bool {
	var c idTokenClaims
	if t.Claims(&c) != nil {
		return false
	}

	// encoding/json reads a null as absent, so a null is refused here.
	for _, k := range []string{"sub", "azp", "email", "events", "scope", "scp", "nbf"} {
		if string(all[k]) == "null" {
			return false
		}
	}
	issued, ceil := exactIssuedAt(all)
	switch {
	// go-oidc accepts exp equal to now.
	case !now.Before(t.Expiry):
		return false
	// An access or logout token.
	case c.Events != nil || c.Scope != nil || c.SCP != nil:
		return false
	case c.AZP != nil && *c.AZP != v.clientID:
		return false
	case len(t.Audience) > 1 && c.AZP == nil:
		return false
	case exactSubject(all) == "":
		return false
	// A missing iat reads as the zero time, so it fails here.
	case issued.Before(now.Add(-maxTokenAge)) || ceil.After(now.Add(maxTokenSkew)):
		return false
	case nonce == "" || t.Nonce != nonce:
		return false
	case c.NBF == nil:
		return true
	}

	// go-oidc allows 5 minutes of leeway on nbf.
	nbf, err := c.NBF.Float64()
	return err == nil && float64(now.UnixNano())/1e9 >= nbf
}
