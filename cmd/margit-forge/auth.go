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

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

const oidcIssuerFlag = "oidc-issuer"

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

	// handleClaim names the ID token claim that Redeem returns for profile
	// handles, or is empty for none. It comes from the profile flags.
	handleClaim string
}

func addAuthFlags(fs *flag.FlagSet, c *authConfig) {
	fs.StringVar(&c.publicURL, "public-url", "", "external `URL` of the web UI, https://host[:port]; sign-in needs this flag, the issuer, client ID and secret, -session-secret-file, -login-key-file and -csrf-key-file")
	fs.StringVar(&c.scopes, "oidc-scopes", "", "comma-separated login scopes (default openid)")
	fs.StringVar(&c.algorithms, "oidc-algorithms", "", "comma-separated allowed ID token signature algorithms (defaults as on storage)")
	fs.StringVar(&c.issuer, oidcIssuerFlag, "", "OIDC issuer `URL`, the same as the store's")
	fs.StringVar(&c.clientID, "oidc-client-id", "", "confidential OIDC client `ID` of the web UI")
	fs.StringVar(&c.clientSecretFile, "oidc-client-secret-file", "", "`file` with the OIDC client's secret")
	fs.StringVar(&c.sessionSecretFile, "session-secret-file", "", "`file` with the secret for the store's session endpoints")
	fs.StringVar(&c.loginKeyFile, "login-key-file", "", "`file` with the key that seals login cookies")
	fs.StringVar(&c.csrfKeyFile, "csrf-key-file", "", "`file` with the key of the web UI's form tokens and the pull request API's intent values")
}

// check returns whether sign-in is on, and what is wrong with the flags or "".
func (c *authConfig) check() (enabled bool, msg string) {
	missing := ""
	for _, f := range []struct{ name, value string }{
		{"public-url", c.publicURL},
		{oidcIssuerFlag, c.issuer},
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
	if err := checkAlgorithms(c.allowedAlgorithms()); err != nil {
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
		return defaultAlgorithms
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

// authSecrets holds the content of the sign-in secret files. A mounted Secret can
// change at any time, so each file is read once, and the values that are compared
// with the forge's other secrets are the ones in use.
type authSecrets struct {
	client               string // the OIDC client's, as sent to the identity provider
	clientFile           string // the whole file that client comes from
	session, login, csrf [32]byte
}

// readSecrets reads the secret files, whose keys must all differ.
func (c authConfig) readSecrets() (authSecrets, error) {
	var none, s authSecrets
	var err error
	if s.client, s.clientFile, err = readClientSecret(c.clientSecretFile); err != nil {
		return none, err
	}
	if s.session, err = readKey("session-secret-file", c.sessionSecretFile); err != nil {
		return none, err
	}
	if s.login, err = readKey("login-key-file", c.loginKeyFile); err != nil {
		return none, err
	}
	if s.csrf, err = readKey("csrf-key-file", c.csrfKeyFile); err != nil {
		return none, err
	}
	if s.session == s.login || s.session == s.csrf || s.login == s.csrf {
		return none, errors.New("the session secret, the login key and the csrf key must differ")
	}
	return s, nil
}

// newAuth discovers the issuer. The secrets come from c.readSecrets.
func newAuth(ctx context.Context, c authConfig, secrets authSecrets, storageURL string, storage *http.Client) (*webui.Auth, error) {
	self, err := origin(c.publicURL)
	if err != nil {
		return nil, fmt.Errorf("-public-url: %w", err)
	}

	p, err := newIdentityProvider(ctx, c, oauth2.Config{
		ClientID:     c.clientID,
		ClientSecret: secrets.client,
		RedirectURL:  self + "/-/callback",
		Scopes:       c.loginScopes(),
	})
	switch {
	case errors.Is(err, errUnavailable):
		return nil, &settingError{oidcIssuerFlag, "can't reach the identity provider", err}
	case err != nil:
		return nil, &settingError{oidcIssuerFlag, "must be an https URL with a valid discovery document for a confidential client", err}
	}
	return &webui.Auth{
		Origin:      self,
		AuthCodeURL: p.authCodeURL,
		Redeem:      p.redeem,
		Issuer:      c.issuer,
		Sessions:    client.NewSessions(storageURL, base64.RawURLEncoding.EncodeToString(secrets.session[:]), storage),
		LoginKey:    secrets.login,
		CSRFKey:     secrets.csrf,
		Now:         time.Now,
	}, nil
}

// identityProvider runs the authorization code flow with one issuer.
type identityProvider struct {
	oauth2   oauth2.Config
	verifier *idTokenVerifier
	client   *http.Client
}

func newIdentityProvider(ctx context.Context, c authConfig, conf oauth2.Config) (*identityProvider, error) {
	hc := newIdPClient()
	v, endpoint, err := newVerifier(ctx, c, hc, time.Now)
	if err != nil {
		return nil, err
	}
	conf.Endpoint = endpoint
	return &identityProvider{oauth2: conf, verifier: v, client: hc}, nil
}

func (p *identityProvider) authCodeURL(state, nonce, verifier string) string {
	return p.oauth2.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce))
}

// redeem implements webui.Auth.Redeem. An oauth2 error can hold the token
// endpoint's response, so none of its text is passed on.
func (p *identityProvider) redeem(ctx context.Context, code, nonce, verifier string) (string, webui.Identity, error) {
	var none webui.Identity
	t, err := p.oauth2.Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(verifier))
	var refused *oauth2.RetrieveError
	switch {
	case errors.As(err, &refused):
		return "", none, fmt.Errorf("%w: the token endpoint answered with status %d", webui.ErrSignInRefused, refused.Response.StatusCode)
	case errors.Is(err, errUnavailable):
		return "", none, errUnavailable
	case err != nil:
		return "", none, errors.New("the token endpoint sent an invalid response")
	}
	raw, ok := t.Extra("id_token").(string)
	if !ok {
		return "", none, fmt.Errorf("%w: no id_token in the token response", webui.ErrSignInRefused)
	}
	id, err := p.verifier.verify(ctx, raw, nonce)
	if err != nil {
		return "", none, err
	}
	return raw, id, nil
}

// readClientSecret reads the OIDC client's secret. It returns the secret without
// trailing whitespace, and the whole content of the file.
func readClientSecret(file string) (secret, content string, err error) {
	b, err := os.ReadFile(file) // #nosec G304 -- The path comes only from the operator's -oidc-client-secret-file flag.
	if err != nil {
		return "", "", fileError("oidc-client-secret-file", err)
	}
	content = string(b)
	secret = strings.TrimRight(content, " \t\r\n")
	if secret == "" {
		return "", "", errors.New("-oidc-client-secret-file: the file is empty")
	}
	return secret, content, nil
}

// readKey reads the file of the setting name, 32 random bytes in unpadded
// base64url with an optional newline after them. Its errors hold neither the path
// nor the content.
func readKey(name, file string) ([32]byte, error) {
	var key [32]byte
	b, err := os.ReadFile(file) // #nosec G304 -- The path comes only from the operator's key and secret file flags.
	if err != nil {
		return key, fileError(name, err)
	}
	key, ok := parseKey(string(b))
	if !ok {
		return key, &settingError{name: name, reason: "the file must hold 32 bytes in unpadded base64url"}
	}
	return key, nil
}

// parseKey decodes the text of a file for readKey.
func parseKey(s string) (key [32]byte, ok bool) {
	s = strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")
	k, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(k) != len(key) || len(s) != base64.RawURLEncoding.EncodedLen(len(key)) {
		return key, false
	}
	copy(key[:], k)
	return key, true
}
