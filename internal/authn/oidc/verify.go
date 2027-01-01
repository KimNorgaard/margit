package oidc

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

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/requestid"
)

// ErrInvalid means an ID token fails a check.
var ErrInvalid = errors.New("oidc: invalid ID token")

// legacyPrefix started human subjects before they named the issuer. A
// revocation of a legacy subject still refuses the ID tokens it covers.
const legacyPrefix = "oidc:"

const (
	// maxAge is how old an ID token may be when it is exchanged, so the
	// groups in a new margit token are at most this old.
	maxAge = 10 * time.Minute

	// skew is how far ahead of margit an IdP's clock may run. It matches
	// token.MaxSkew, so a subject revocation covers such an IdP's tokens.
	skew = time.Minute
)

// supported lists the algorithms -oidc-algorithms may name. HMAC and none
// would let anyone who knows the client secret, or no one, sign a token.
var supported = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// DefaultAlgorithms leaves out ES256 and EdDSA. See docs/architecture.md.
var DefaultAlgorithms = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES384", "ES512"}

// CheckAlgorithms reports whether algs is a non-empty subset of the
// supported algorithms.
func CheckAlgorithms(algs []string) error {
	if len(algs) == 0 {
		return errors.New("oidc: no signature algorithms")
	}
	for _, a := range algs {
		if !slices.Contains(supported, a) {
			return fmt.Errorf("oidc: signature algorithm %q isn't one of %v", a, supported)
		}
	}
	return nil
}

// Config configures a Provider.
type Config struct {
	Issuer      string
	Algorithms  []string
	GroupsClaim string
	ScopeMap    ScopeMap
	// RevokedBefore returns the time before which a subject's tokens are
	// revoked, and whether there is one.
	RevokedBefore func(ctx context.Context, subject string) (time.Time, bool, error)
	// Accounts decides on every sign-in through this Provider. Nil turns the
	// account checks off.
	Accounts   AccountPolicy
	Now        func() time.Time
	HTTPClient *http.Client
}

// Provider verifies ID tokens from one issuer.
type Provider struct {
	cfg      Config
	provider *gooidc.Provider
	keys     *keySet
	// prefix starts the subject of every human token from this issuer.
	prefix string
	// closed is why no login is accepted. The other fields are then empty.
	closed error
}

// Closed returns a Provider that contacts no issuer and refuses every login with
// err, which means that there is no decision. The endpoints that need no login,
// such as the end of a session, keep working. err is logged.
func Closed(err error) *Provider { return &Provider{closed: err} }

// Discover fetches the issuer's discovery document. It refuses an issuer, or
// an authorization, token or JWKS endpoint, that isn't https.
func Discover(ctx context.Context, cfg Config) (*Provider, error) {
	if cfg.RevokedBefore == nil || cfg.Now == nil {
		return nil, errors.New("oidc: Config needs RevokedBefore and Now")
	}
	if err := CheckAlgorithms(cfg.Algorithms); err != nil {
		return nil, err
	}
	if err := checkHTTPS("issuer", cfg.Issuer); err != nil {
		return nil, err
	}
	p, err := gooidc.NewProvider(gooidc.ClientContext(ctx, cfg.HTTPClient), cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := p.Claims(&doc); err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	for name, u := range map[string]string{"authorization_endpoint": p.Endpoint().AuthURL, "token_endpoint": p.Endpoint().TokenURL, "jwks_uri": doc.JWKSURI} {
		if err := checkHTTPS(name, u); err != nil {
			return nil, err
		}
	}
	keys := newKeySet(doc.JWKSURI, cfg.HTTPClient, cfg.Algorithms, cfg.Now)
	return &Provider{cfg: cfg, provider: p, keys: keys, prefix: authn.HumanSubject(cfg.Issuer, "")}, nil
}

func checkHTTPS(name, s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("oidc: %s %q isn't an https URL", name, s)
	}
	return nil
}

// Endpoint returns the IdP's authorization and token endpoints.
func (p *Provider) Endpoint() oauth2.Endpoint {
	return p.provider.Endpoint()
}

// Claims is what a human's margit token asserts.
type Claims struct {
	Subject string
	Groups  []string
	Scopes  []string
}

// Identity is a verified login.
type Identity struct {
	Claims Claims
	// Login is what the account policy decides on.
	Login Login
	// Email is the ID token's email claim, for the server log only.
	Email string
	// Only SSH requires a fresh authentication. Keep the exact, verified claim.
	authTime json.RawMessage
}

// claims are the ID token claims go-oidc doesn't check or expose.
type claims struct {
	// Subject comes from exactSubject.
	Subject string `json:"-"`
	// IssuedAt and IssuedAtCeil come from exactIssuedAt.
	IssuedAt     time.Time        `json:"-"`
	IssuedAtCeil time.Time        `json:"-"`
	AZP          *string          `json:"azp"`
	NBF          *json.Number     `json:"nbf"`
	Email        string           `json:"email"`
	Events       *json.RawMessage `json:"events"`
	Scope        *json.RawMessage `json:"scope"`
	SCP          *json.RawMessage `json:"scp"`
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
// Revocations compare issued, because rounding up could carry it past one. The
// skew limit compares ceil, because dropping the fraction would let a token run
// up to a second further ahead.
func exactIssuedAt(all map[string]json.RawMessage) (issued, ceil time.Time) {
	var n json.Number
	if err := json.Unmarshal(all["iat"], &n); err != nil || n == "" {
		return time.Time{}, time.Time{}
	}
	floor, ceil := parseSeconds(n.String())
	return floor.Truncate(time.Second), ceil
}

// parseSeconds reads a positive JSON number of seconds since the Unix epoch,
// rounding down and up to a nanosecond. Both results are the zero time
// from 1e18 seconds in either direction, which no check accepts. A float64 would
// round 1760000000.999999999 up.
//
// The work is linear in the length of s, whatever its exponent.
func parseSeconds(s string) (floor, ceil time.Time) {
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
	floor = time.Unix(sec, nsec)
	if rest := digits[min(max(point+9, 0), len(digits)):]; strings.Trim(rest, "0") != "" {
		nsec++
	}
	return floor, time.Unix(sec, nsec)
}

// Verify checks raw as an ID token for clientID and maps it to the claims of
// a margit token. A non-empty nonce must match the token's. A failed check
// wraps ErrInvalid. An unreachable IdP wraps ErrUnavailable, and an
// unreadable revocations object returns its own error.
func (p *Provider) Verify(ctx context.Context, raw, clientID, nonce string) (Identity, error) {
	if p.closed != nil {
		return Identity{}, p.closed
	}
	now := p.cfg.Now()
	var unavailable error
	idt, err := gooidc.NewVerifier(p.cfg.Issuer, p.keys, &gooidc.Config{
		ClientID:             clientID,
		SupportedSigningAlgs: p.cfg.Algorithms,
		Now:                  p.cfg.Now,
	}).Verify(context.WithValue(ctx, unavailableKey{}, &unavailable), raw)
	if unavailable != nil {
		return Identity{}, unavailable
	}
	if ctx.Err() != nil {
		return Identity{}, ctx.Err()
	}
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	if err := checkType(raw); err != nil {
		return Identity{}, err
	}
	var c claims
	if err := idt.Claims(&c); err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	// encoding/json reads a null as absent, so a null claim that Spec 9
	// requires to be a string, a number or absent is refused here.
	var all map[string]json.RawMessage
	if err := idt.Claims(&all); err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	for _, k := range []string{"sub", "azp", "email", "events", "scope", "scp", "nbf"} {
		if string(all[k]) == "null" {
			return Identity{}, fmt.Errorf("%w: %s is null", ErrInvalid, k)
		}
	}
	c.Subject = exactSubject(all)
	c.IssuedAt, c.IssuedAtCeil = exactIssuedAt(all)
	if err := c.check(idt, clientID, nonce, now); err != nil {
		return Identity{}, err
	}
	groups, err := p.groups(all)
	if err != nil {
		return Identity{}, err
	}

	subject := p.prefix + c.Subject
	for _, s := range []string{subject, legacyPrefix + c.Subject} {
		before, ok, err := p.cfg.RevokedBefore(ctx, s)
		if err != nil {
			return Identity{}, err
		}

		// A login after a revocation whose time is still ahead of margit's
		// clock would yield a token revoked from the start.
		if ok && (before.After(c.IssuedAt) || before.After(now)) {
			return Identity{}, fmt.Errorf("%w: subject %s is revoked", ErrInvalid, s)
		}
	}
	return Identity{
		Claims:   p.claims(subject, groups),
		Login:    Login{Issuer: p.cfg.Issuer, Subject: c.Subject, RequestID: requestid.FromContext(ctx), IDTokenIssued: c.IssuedAt},
		Email:    c.Email,
		authTime: all["auth_time"],
	}, nil
}

// checkType refuses JOSE types other than an ID token's. The signature has
// been checked, so the header is trusted.
func checkType(raw string) error {
	head, _, _ := strings.Cut(raw, ".")
	b, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return fmt.Errorf("%w: header: %w", ErrInvalid, err)
	}
	var h map[string]json.RawMessage
	if err := json.Unmarshal(b, &h); err != nil {
		return fmt.Errorf("%w: header: %w", ErrInvalid, err)
	}
	v, ok := h["typ"]
	if !ok {
		return nil
	}

	// A null typ decodes to "" and fails the comparison.
	var typ string
	if err := json.Unmarshal(v, &typ); err != nil || !strings.EqualFold(typ, "JWT") && !strings.EqualFold(typ, "application/jwt") {
		return fmt.Errorf("%w: typ %s", ErrInvalid, v)
	}
	return nil
}

func (c claims) check(idt *gooidc.IDToken, clientID, nonce string, now time.Time) error {
	switch {
	// go-oidc accepts exp equal to now.
	case !now.Before(idt.Expiry):
		return fmt.Errorf("%w: expired", ErrInvalid)
	case c.Events != nil || c.Scope != nil || c.SCP != nil:
		return fmt.Errorf("%w: an access or logout token", ErrInvalid)
	case c.AZP != nil && *c.AZP != clientID:
		return fmt.Errorf("%w: azp %q", ErrInvalid, *c.AZP)
	case len(idt.Audience) > 1 && c.AZP == nil:
		return fmt.Errorf("%w: several audiences without azp", ErrInvalid)
	case c.Subject == "":
		return fmt.Errorf("%w: no subject", ErrInvalid)
	// A missing iat reads as the zero time, so it fails here.
	case c.IssuedAt.Before(now.Add(-maxAge)):
		return fmt.Errorf("%w: issued at %v, over %v ago", ErrInvalid, c.IssuedAt, maxAge)
	case c.IssuedAtCeil.After(now.Add(skew)):
		return fmt.Errorf("%w: issued at %v, in the future", ErrInvalid, c.IssuedAtCeil)
	case nonce != "" && idt.Nonce != nonce:
		return fmt.Errorf("%w: nonce", ErrInvalid)
	}
	if c.NBF != nil {
		nbf, err := c.NBF.Float64()
		if err != nil {
			return fmt.Errorf("%w: nbf: %w", ErrInvalid, err)
		}
		if float64(now.UnixNano())/1e9 < nbf {
			return fmt.Errorf("%w: not valid before %v", ErrInvalid, nbf)
		}
	}
	return nil
}

// groups returns the groups claim from all, which is absent or an array of
// non-empty strings. encoding/json would turn null into nil and a null element into "".
func (p *Provider) groups(all map[string]json.RawMessage) ([]string, error) {
	raw, ok := all[p.cfg.GroupsClaim]
	if !ok {
		return nil, nil
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil || elems == nil {
		return nil, fmt.Errorf("%w: %s isn't an array", ErrInvalid, p.cfg.GroupsClaim)
	}
	groups := make([]string, 0, len(elems))
	for _, e := range elems {
		var g string
		if err := json.Unmarshal(e, &g); err != nil || g == "" {
			return nil, fmt.Errorf("%w: %s holds %s", ErrInvalid, p.cfg.GroupsClaim, e)
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// claims keeps the groups in the scope map and grants the union of their
// scopes, both sorted and without duplicates.
func (p *Provider) claims(subject string, groups []string) Claims {
	var mapped, scopes []string
	for _, g := range groups {
		if s, ok := p.cfg.ScopeMap[g]; ok {
			mapped = append(mapped, g)
			scopes = append(scopes, s...)
		}
	}
	slices.Sort(mapped)
	slices.Sort(scopes)
	return Claims{Subject: subject, Groups: slices.Compact(mapped), Scopes: slices.Compact(scopes)}
}
