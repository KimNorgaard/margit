package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

// refreshMargin is how long before expiry a token is refreshed.
const refreshMargin = 5 * time.Minute

// authConfig is the body of GET /-/auth/config (Spec 9 section 7.1).
type authConfig struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Scopes   []string `json:"scopes"`
}

// discovery is the part of the IdP's OpenID configuration the CLI uses.
type discovery struct {
	Issuer              string `json:"issuer"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
	TokenEndpoint       string `json:"token_endpoint"`
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// hostClient is the client for the margit host's auth endpoints.
func hostClient() *http.Client {
	c := newHTTPClient(headerTimeout)
	c.CheckRedirect = noRedirect
	return c
}

// idpClient never carries a margit token and follows no redirect, as the
// server's IdP client does.
func (g *globals) idpClient() *http.Client {
	t := g.idpTransport
	if t == nil {
		t = newHTTPClient(headerTimeout).Transport
	}
	return &http.Client{Transport: t, Timeout: 10 * time.Second, CheckRedirect: noRedirect}
}

// httpsURL refuses a URL that isn't https with a host, or that holds a
// control character.
func httpsURL(what, v string) error {
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return fmt.Errorf("%s %q holds a control character", what, v)
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != schemeHTTPS || u.Hostname() == "" {
		return fmt.Errorf("%s %q is not an https URL", what, v)
	}
	return nil
}

func getJSON(ctx context.Context, hc *http.Client, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), v); err != nil {
		return fmt.Errorf("GET %s: %w", u, err)
	}
	return nil
}

// exchange trades an ID token for a margit token at POST /-/auth/token
// (Spec 9 section 7.3).
func exchange(ctx context.Context, host, idToken string) (string, error) {
	form := url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {idToken},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:id_token"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/-/auth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hostClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("token exchange: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	decodeErr := json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), &body)
	switch {
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("token exchange: %s %s", resp.Status, body.Error)
	case decodeErr != nil:
		return "", fmt.Errorf("token exchange: %w", decodeErr)
	case !strings.HasPrefix(body.AccessToken, tokenPrefix) || strings.IndexFunc(body.AccessToken, unicode.IsControl) >= 0:
		return "", errors.New("token exchange: the response holds no margit token")
	}
	return body.AccessToken, nil
}

func idToken(t *oauth2.Token) string {
	if s, ok := t.Extra("id_token").(string); ok {
		return s
	}
	return ""
}

// oauthError names an IdP error by its code alone, because the IdP's body
// may say more than a terminal should show.
func oauthError(what string, err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		return fmt.Errorf("%s: the IdP answered %q", what, re.ErrorCode)
	}
	return fmt.Errorf("%s: %w", what, err)
}

func authLoginCmd(g *globals) *cobra.Command {
	var credStore string
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Log in to the host with the OIDC device flow",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if credStore != "" && !helperName.MatchString(credStore) {
				return usagef("--credential-store %q is not a helper name", credStore)
			}
			s, err := g.store()
			if err != nil {
				return err
			}
			h, err := s.load()
			if err != nil {
				return err
			}
			host, err := g.chosenHost(h)
			if err != nil {
				return err
			}
			return g.login(cmd.Context(), s, host, credStore)
		},
	}
	cmd.Flags().StringVar(&credStore, "credential-store", "", "a Docker credential helper, such as osxkeychain, to hold the tokens (default hosts.json)")
	return cmd
}

// login runs the device flow and replaces the host's entry
// (docs/adr/0041-cli-login-and-git-credentials.md).
func (g *globals) login(ctx context.Context, s *store, host, credStore string) error {
	var cfg authConfig
	if err := getJSON(ctx, hostClient(), host+"/-/auth/config", &cfg); err != nil {
		return err
	}
	if err := httpsURL("the issuer", cfg.Issuer); err != nil {
		return err
	}
	if cfg.ClientID == "" {
		return errors.New("the host names no CLI client ID")
	}
	idp := g.idpClient()
	var d discovery
	if err := getJSON(ctx, idp, strings.TrimSuffix(cfg.Issuer, "/")+"/.well-known/openid-configuration", &d); err != nil {
		return err
	}
	if d.Issuer != cfg.Issuer {
		return fmt.Errorf("the IdP's discovery names the issuer %q, not %q", d.Issuer, cfg.Issuer)
	}
	if err := httpsURL("the device authorization endpoint", d.DeviceAuthorization); err != nil {
		return err
	}
	if err := httpsURL("the token endpoint", d.TokenEndpoint); err != nil {
		return err
	}

	oc := &oauth2.Config{
		ClientID: cfg.ClientID,
		Endpoint: oauth2.Endpoint{DeviceAuthURL: d.DeviceAuthorization, TokenURL: d.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   cfg.Scopes,
	}
	ictx := context.WithValue(ctx, oauth2.HTTPClient, idp)
	da, err := oc.DeviceAuth(ictx)
	if err != nil {
		return oauthError("device authorization", err)
	}
	if err := httpsURL("the verification URI", da.VerificationURI); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(g.stderr, "Open %s and enter the code %s\n", da.VerificationURI, sanitize(da.UserCode)); err != nil {
		return err
	}
	t, err := oc.DeviceAccessToken(ictx, da)
	if err != nil {
		return oauthError("device flow", err)
	}
	if idToken(t) == "" {
		return errors.New("the IdP returned no ID token: the host's scopes need openid")
	}
	tok, err := exchange(ctx, host, idToken(t))
	if err != nil {
		return err
	}

	e := &entry{CredentialStore: credStore, Issuer: cfg.Issuer, ClientID: cfg.ClientID, TokenEndpoint: d.TokenEndpoint}
	if err := g.saveLogin(ctx, s, host, e, secret{tok, t.RefreshToken}); err != nil {
		return err
	}
	subject := "an unknown subject"
	if c, err := decodeToken(tok); err == nil {
		subject = c.GetSubject()
	}
	_, err = fmt.Fprintf(g.stderr, "logged in to %s as %s\n", host, sanitize(subject))
	return err
}

// saveLogin replaces host's entry with e and sec. A helper holds the secret
// before the file names the helper, and a helper the host used before loses
// its copy only after that.
func (g *globals) saveLogin(ctx context.Context, s *store, host string, e *entry, sec secret) error {
	err := s.update(ctx, func(h *hostsFile) error {
		var oldStore string
		if old := h.Hosts[host]; old != nil {
			oldStore = old.CredentialStore
		}
		if e.CredentialStore == "" {
			e.Token, e.RefreshToken = sec.Token, sec.RefreshToken
		} else {
			// The file must take the new IdP fields once the helper holds
			// the new tokens, or a refresh sends them to the old IdP.
			if err := s.write(h); err != nil {
				return err
			}
			if err := dockerHelper(e.CredentialStore).store(ctx, host, sec); err != nil {
				return err
			}
		}
		h.Hosts[host] = e
		if err := s.write(h); err != nil {
			return err
		}
		// The erase runs under the lock, so it can't remove what another
		// login just stored in the old helper.
		if oldStore != "" && oldStore != e.CredentialStore {
			if err := dockerHelper(oldStore).erase(ctx, host); err != nil {
				_, _ = fmt.Fprintf(g.stderr, "margit: %s still holds the old tokens: %s\n", helperPrefix+oldStore, sanitize(err.Error()))
			}
		}
		return errUnchanged
	})
	if errors.Is(err, errUnchanged) {
		err = nil
	}
	return err
}

// needsRefresh reports whether tok is missing or expires within the margin.
func needsRefresh(tok string) bool {
	c, err := decodeToken(tok)
	return err != nil || time.Until(c.GetExpiresAt().AsTime()) < refreshMargin
}

// errLogin asks the user for a new login.
var errLogin = errors.New("run margit auth login")

// A helper failure can quote the secret it tried to store. The approval
// command reports the failed write without repeating the helper's text.
type refreshWriteError struct{ error }

func (e refreshWriteError) Unwrap() error { return e.error }

// refresh gets a new token for host with its stored refresh token, under the
// store's lock (docs/adr/0041-cli-login-and-git-credentials.md).
func (g *globals) refresh(ctx context.Context, s *store, host string) (string, error) {
	var tok string
	var result error
	err := s.update(ctx, func(h *hostsFile) error {
		e := h.Hosts[host]
		if e == nil {
			return fmt.Errorf("not logged in to %s: %w", host, errLogin)
		}
		sec, err := e.secret(ctx, host)
		if err != nil {
			return err
		}
		// Another process may have refreshed while this one waited.
		if !needsRefresh(sec.Token) || sec.RefreshToken == "" {
			tok = sec.Token
			return errUnchanged
		}
		save := func() error {
			var writeErr error
			if e.CredentialStore != "" {
				// An interrupt must not lose a refresh token the IdP has
				// already rotated.
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				writeErr = dockerHelper(e.CredentialStore).store(sctx, host, sec)
			} else {
				e.Token, e.RefreshToken = sec.Token, sec.RefreshToken
				writeErr = s.write(h)
			}
			if writeErr != nil {
				return refreshWriteError{writeErr}
			}
			return nil
		}
		// The IdP may spend the refresh token, so the store must take the
		// new one before the IdP sees the old.
		if err := save(); err != nil {
			return fmt.Errorf("the store can't be written, so the token isn't refreshed: %w", err)
		}
		tok, result = g.refreshGrant(ctx, host, e, &sec, save)
		return errUnchanged
	})
	if errors.Is(err, errUnchanged) {
		err = result
	}
	return tok, err
}

// errUnchanged ends a store update without a final write.
var errUnchanged = errors.New("unchanged")

// refreshGrant runs the refresh grant and the exchange. It saves each new
// token as soon as it has it.
func (g *globals) refreshGrant(ctx context.Context, host string, e *entry, sec *secret, save func() error) (string, error) {
	if err := httpsURL("the stored token endpoint", e.TokenEndpoint); err != nil {
		return "", err
	}
	oc := &oauth2.Config{
		ClientID: e.ClientID,
		Endpoint: oauth2.Endpoint{TokenURL: e.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
	}
	ictx := context.WithValue(ctx, oauth2.HTTPClient, g.idpClient())
	t, err := oc.TokenSource(ictx, &oauth2.Token{RefreshToken: sec.RefreshToken}).Token()
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
		sec.RefreshToken = ""
		if err := save(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("the IdP rejected the refresh token for %s: %w", host, errLogin)
	}
	if err != nil {
		return "", oauthError("refresh", err)
	}
	sec.RefreshToken = t.RefreshToken
	if err := save(); err != nil {
		return "", err
	}
	if idToken(t) == "" {
		return "", fmt.Errorf("the IdP's refresh returned no ID token for %s: %w", host, errLogin)
	}
	tok, err := exchange(ctx, host, idToken(t))
	if err != nil {
		return "", err
	}
	sec.Token = tok
	return tok, save()
}
