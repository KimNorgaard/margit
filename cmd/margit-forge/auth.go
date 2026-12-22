package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// authConfig holds the sign-in flags. Sign-in is off when all are empty.
type authConfig struct {
	scopes, algorithms string
	publicURL          string
	issuer             string
	clientID           string
	clientSecretFile   string
	sessionSecretFile  string
	loginKeyFile       string
	csrfKeyFile        string
}

func addAuthFlags(fs *flag.FlagSet, c *authConfig) {
	fs.StringVar(&c.publicURL, "public-url", "", "external `URL` of the web UI, https://host[:port]; sign-in needs this flag, the issuer, client ID and secret, -session-secret-file, -login-key-file and -csrf-key-file")
	fs.StringVar(&c.scopes, "oidc-scopes", "", "comma-separated login scopes (default openid)")
	fs.StringVar(&c.algorithms, "oidc-algorithms", "", "comma-separated allowed ID token signature algorithms (defaults as on storage)")
	fs.StringVar(&c.issuer, "oidc-issuer", "", "OIDC issuer `URL`, the same as the store's")
	fs.StringVar(&c.clientID, "oidc-client-id", "", "confidential OIDC client `ID` of the web UI")
	fs.StringVar(&c.clientSecretFile, "oidc-client-secret-file", "", "`file` with the OIDC client's secret")
	fs.StringVar(&c.sessionSecretFile, "session-secret-file", "", "`file` with the secret for the store's session endpoints")
	fs.StringVar(&c.loginKeyFile, "login-key-file", "", "`file` with the key that seals login cookies")
	fs.StringVar(&c.csrfKeyFile, "csrf-key-file", "", "`file` with the key of the sign-out form's tokens")
}

// check returns whether sign-in is on, and what is wrong with the flags or "".
func (c *authConfig) check() (enabled bool, msg string) {
	missing := ""
	for _, f := range []struct{ name, value string }{
		{"public-url", c.publicURL},
		{"oidc-issuer", c.issuer},
		{"oidc-client-id", c.clientID},
		{"oidc-client-secret-file", c.clientSecretFile},
		{"session-secret-file", c.sessionSecretFile},
		{"login-key-file", c.loginKeyFile},
		{"csrf-key-file", c.csrfKeyFile},
	} {
		if f.value != "" {
			enabled = true
		} else if missing == "" {
			missing = f.name
		}
	}
	switch {
	case !enabled && c.scopes == "" && c.algorithms == "":
		return false, ""
	case missing != "":
		return true, "sign-in needs -" + missing
	}
	scopes := c.loginScopes()
	if !slices.Contains(scopes, "openid") || slices.Contains(scopes, "") || len(slices.Compact(slices.Sorted(slices.Values(scopes)))) != len(scopes) {
		return true, "-oidc-scopes needs openid and no empty or duplicate scopes"
	}
	if err := oidc.CheckAlgorithms(c.allowedAlgorithms()); err != nil {
		return true, "-oidc-algorithms: " + err.Error()
	}
	return true, checkURL("public-url", c.publicURL)
}

func (c authConfig) loginScopes() []string {
	if c.scopes == "" {
		return []string{"openid"}
	}
	return strings.Split(c.scopes, ",")
}

func (c authConfig) allowedAlgorithms() []string {
	if c.algorithms == "" {
		return oidc.DefaultAlgorithms
	}
	return strings.Split(c.algorithms, ",")
}

// origin returns the origin of a URL that checkURL accepts, as a browser
// writes it: in lower case and without the default port.
func origin(checked string) (string, error) {
	u, err := url.Parse(checked)
	if err != nil {
		return "", err
	}
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443"), nil
}

// newAuth reads the secret files and discovers the issuer.
func newAuth(ctx context.Context, c authConfig, storageURL string) (*webui.Auth, error) {
	self, err := origin(c.publicURL)
	if err != nil {
		return nil, fmt.Errorf("-public-url: %w", err)
	}
	b, err := os.ReadFile(c.clientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("oidc client secret: %w", err)
	}
	clientSecret := strings.TrimRight(string(b), " \t\r\n")
	if clientSecret == "" {
		return nil, fmt.Errorf("oidc client secret %s is empty", c.clientSecretFile)
	}
	sessionSecret, err := readKey(c.sessionSecretFile)
	if err != nil {
		return nil, fmt.Errorf("session secret: %w", err)
	}
	loginKey, err := readKey(c.loginKeyFile)
	if err != nil {
		return nil, fmt.Errorf("login key: %w", err)
	}
	csrfKey, err := readKey(c.csrfKeyFile)
	if err != nil {
		return nil, fmt.Errorf("csrf key: %w", err)
	}
	if sessionSecret == loginKey || sessionSecret == csrfKey || loginKey == csrfKey {
		return nil, errors.New("the session secret, the login key and the csrf key must differ")
	}

	p, err := newIdentityProvider(ctx, c, oauth2.Config{
		ClientID:     c.clientID,
		ClientSecret: clientSecret,
		RedirectURL:  self + "/-/callback",
		Scopes:       c.loginScopes(),
	})
	if err != nil {
		return nil, err
	}
	return &webui.Auth{
		Origin:      self,
		AuthCodeURL: p.authCodeURL,
		Redeem:      p.redeem,
		Sessions:    client.NewSessions(storageURL, base64.RawURLEncoding.EncodeToString(sessionSecret[:]), nil),
		LoginKey:    loginKey,
		CSRFKey:     csrfKey,
		Now:         time.Now,
	}, nil
}

// identityProvider runs the authorization code flow with one issuer.
type identityProvider struct {
	oauth2   oauth2.Config
	verifier *oidc.Provider
	client   *http.Client
}

func newIdentityProvider(ctx context.Context, c authConfig, conf oauth2.Config) (*identityProvider, error) {
	hc := oidc.NewHTTPClient()
	p, err := oidc.Discover(ctx, oidc.Config{
		Issuer:     c.issuer,
		Algorithms: c.allowedAlgorithms(),

		// Storage verifies the ID token again, and applies its groups claim,
		// scope map and revocations when it creates the session.
		RevokedBefore: func(context.Context, string) (time.Time, bool, error) { return time.Time{}, false, nil },
		Now:           time.Now,
		HTTPClient:    hc,
	})
	if err != nil {
		return nil, err
	}
	conf.Endpoint = p.Endpoint()
	return &identityProvider{oauth2: conf, verifier: p, client: hc}, nil
}

func (p *identityProvider) authCodeURL(state, nonce, verifier string) string {
	return p.oauth2.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce))
}

// redeem implements webui.Auth.Redeem. An oauth2 error can hold the token
// endpoint's response, so none of its text is passed on.
func (p *identityProvider) redeem(ctx context.Context, code, nonce, verifier string) (string, error) {
	t, err := p.oauth2.Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(verifier))
	var refused *oauth2.RetrieveError
	switch {
	case errors.As(err, &refused):
		return "", fmt.Errorf("%w: the token endpoint answered with status %d", webui.ErrSignInRefused, refused.Response.StatusCode)
	case errors.Is(err, oidc.ErrUnavailable):
		return "", oidc.ErrUnavailable
	case err != nil:
		return "", errors.New("the token endpoint sent an invalid response")
	}
	raw, ok := t.Extra("id_token").(string)
	if !ok {
		return "", fmt.Errorf("%w: no id_token in the token response", webui.ErrSignInRefused)
	}
	_, err = p.verifier.Verify(ctx, raw, p.oauth2.ClientID, nonce)
	if errors.Is(err, oidc.ErrInvalid) {
		// Verifier errors can quote claims from the token.
		return "", fmt.Errorf("%w: invalid ID token", webui.ErrSignInRefused)
	}
	if err != nil {
		return "", err
	}
	return raw, nil
}

// readKey reads 32 random bytes in unpadded base64url, with an optional
// newline after them. Its errors hold nothing of the content.
func readKey(file string) ([32]byte, error) {
	var key [32]byte
	b, err := os.ReadFile(file)
	if err != nil {
		return key, err
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	k, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(k) != len(key) || len(s) != base64.RawURLEncoding.EncodedLen(len(key)) {
		return key, fmt.Errorf("%s isn't 32 bytes in unpadded base64url", file)
	}
	copy(key[:], k)
	return key, nil
}
