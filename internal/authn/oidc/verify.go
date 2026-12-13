package oidc

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ErrInvalid means an ID token fails a check.
var ErrInvalid = errors.New("oidc: invalid ID token")

// legacyPrefix started human subjects before they named the issuer. A
// revocation of a legacy subject still refuses the ID tokens it covers.
const legacyPrefix = "oidc:"

// issuerKey identifies an issuer in a human subject, as 32 lowercase hex
// characters of the SHA-256 of the exact -oidc-issuer string.
func issuerKey(issuer string) string {
	sum := sha256.Sum256([]byte(issuer))
	return hex.EncodeToString(sum[:16])
}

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
	Now           func() time.Time
	HTTPClient    *http.Client
}

// Provider verifies ID tokens from one issuer.
type Provider struct {
	cfg      Config
	provider *gooidc.Provider
	keys     keySet
	// prefix starts the subject of every human token from this issuer.
	prefix string
}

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
	remote := gooidc.NewRemoteKeySet(gooidc.ClientContext(context.Background(), cfg.HTTPClient), doc.JWKSURI)
	return &Provider{cfg: cfg, provider: p, keys: keySet{remote}, prefix: "oidc-" + issuerKey(cfg.Issuer) + ":"}, nil
}

// keySet records a failed JWKS fetch in the context's slot, because go-oidc
// wraps key set errors with %v and loses ErrUnavailable. go-oidc v3 starts
// every fetch error, a status, a redirect or bad JSON among them, with
// "fetching keys".
type keySet struct{ inner gooidc.KeySet }

type unavailableKey struct{}

func (k keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := k.inner.VerifySignature(ctx, jwt)
	slot, ok := ctx.Value(unavailableKey{}).(*error)
	if ok && err != nil && (errors.Is(err, ErrUnavailable) || strings.HasPrefix(err.Error(), "fetching keys")) {
		*slot = fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return payload, err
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
	// Email is the ID token's email claim, for the server log only.
	Email string
}

// claims are the ID token claims go-oidc doesn't check or expose.
type claims struct {
	Subject string           `json:"sub"`
	AZP     *string          `json:"azp"`
	NBF     *json.Number     `json:"nbf"`
	Email   string           `json:"email"`
	Events  *json.RawMessage `json:"events"`
	Scope   *json.RawMessage `json:"scope"`
	SCP     *json.RawMessage `json:"scp"`
}

// Verify checks raw as an ID token for clientID and maps it to the claims of
// a margit token. A non-empty nonce must match the token's. A failed check
// wraps ErrInvalid. An unreachable IdP wraps ErrUnavailable, and an
// unreadable revocations object returns its own error.
func (p *Provider) Verify(ctx context.Context, raw, clientID, nonce string) (Identity, error) {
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
		if ok && (before.After(idt.IssuedAt) || before.After(now)) {
			return Identity{}, fmt.Errorf("%w: subject %s is revoked", ErrInvalid, s)
		}
	}
	return Identity{Claims: p.claims(subject, groups), Email: c.Email}, nil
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
	case idt.IssuedAt.Before(now.Add(-maxAge)):
		return fmt.Errorf("%w: issued at %v, over %v ago", ErrInvalid, idt.IssuedAt, maxAge)
	case idt.IssuedAt.After(now.Add(skew)):
		return fmt.Errorf("%w: issued at %v, in the future", ErrInvalid, idt.IssuedAt)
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
