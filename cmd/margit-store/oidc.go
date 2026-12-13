package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type oidcConfig struct {
	publicURL    string
	issuer       string
	clientID     string
	secretFile   string
	cliClientID  string
	scopes       string
	groupsClaim  string
	algorithms   string
	scopeMapFile string
	issueKeyID   string
}

// registered are the claims the groups claim can't be: RFC 7519's and the
// ones OIDC Core gives an ID token.
var registered = []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "auth_time", "nonce", "acr", "amr", "azp"}

func addOIDCFlags(fs *flag.FlagSet, c *oidcConfig) {
	fs.StringVar(&c.publicURL, "public-url", "", "margit's external `URL`, https://host[:port]")
	fs.StringVar(&c.issuer, "oidc-issuer", "", "OIDC issuer `URL`; enables human login")
	fs.StringVar(&c.clientID, "oidc-client-id", "", "confidential OIDC client `ID` for the browser flow")
	fs.StringVar(&c.secretFile, "oidc-client-secret-file", "", "`file` with the browser client's secret")
	fs.StringVar(&c.cliClientID, "oidc-cli-client-id", "", "public OIDC client `ID` for the CLI device flow")
	fs.StringVar(&c.scopes, "oidc-scopes", "openid", "comma-separated `scopes` requested from the IdP")
	fs.StringVar(&c.groupsClaim, "oidc-groups-claim", "groups", "ID token `claim` with the groups")
	fs.StringVar(&c.algorithms, "oidc-algorithms", strings.Join(oidc.DefaultAlgorithms, ","), "comma-separated accepted signature `algorithms`")
	fs.StringVar(&c.scopeMapFile, "oidc-scope-map", "", "JSON `file` mapping group names to scopes")
	fs.StringVar(&c.issueKeyID, "token-issue-key-id", "", "`ID` of the key in -token-key-dir that signs human tokens and tokens issued through the Storage API")
}

// checkOIDCFlags returns what is wrong with the OIDC flags without reading a
// file or the network, or "".
func checkOIDCFlags(fs *flag.FlagSet, c *oidcConfig) string {
	if c.issuer == "" {
		var set string
		fs.Visit(func(f *flag.Flag) {
			if strings.HasPrefix(f.Name, "oidc-") && f.Name != "oidc-issuer" {
				set = f.Name
			}
		})
		if set != "" {
			return fmt.Sprintf("-%s needs -oidc-issuer", set)
		}
		return ""
	}
	for _, f := range []struct{ name, v string }{
		{"oidc-client-id", c.clientID},
		{"oidc-client-secret-file", c.secretFile},
		{"oidc-cli-client-id", c.cliClientID},
		{"oidc-scope-map", c.scopeMapFile},
		{"token-issue-key-id", c.issueKeyID},
	} {
		if f.v == "" {
			return fmt.Sprintf("-oidc-issuer needs -%s", f.name)
		}
	}
	if u, err := url.Parse(c.issuer); err != nil || u.Scheme != "https" || u.Host == "" {
		return "-oidc-issuer must be an https URL"
	}
	if c.clientID == c.cliClientID {
		return "-oidc-client-id and -oidc-cli-client-id must differ"
	}
	scopes := strings.Split(c.scopes, ",")
	if !slices.Contains(scopes, "openid") || slices.Contains(scopes, "") || len(slices.Compact(slices.Sorted(slices.Values(scopes)))) != len(scopes) {
		return "-oidc-scopes must name openid, with no empty or repeated entry"
	}
	if c.groupsClaim == "" || slices.Contains(registered, c.groupsClaim) {
		return fmt.Sprintf("-oidc-groups-claim can't be %q", c.groupsClaim)
	}
	if err := oidc.CheckAlgorithms(strings.Split(c.algorithms, ",")); err != nil {
		return fmt.Sprintf("-oidc-algorithms: %v", err)
	}
	return ""
}

// checkPublicURL returns what is wrong with -public-url, which OIDC and
// webhooks need and nothing else reads, or "". It trims a trailing slash.
func checkPublicURL(fs *flag.FlagSet, publicURL *string, needed bool) string {
	if !needed {
		set := false
		fs.Visit(func(f *flag.Flag) { set = set || f.Name == "public-url" })
		if set {
			return "-public-url needs -oidc-issuer or -webhooks"
		}
		return ""
	}
	u, err := url.Parse(*publicURL)
	// url.Parse drops an empty fragment, so the raw string is checked for #.
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(*publicURL, "#") || (u.Path != "" && u.Path != "/") {
		return "-public-url must be https://host[:port] with no user, path, query or fragment"
	}
	*publicURL = strings.TrimSuffix(*publicURL, "/")
	return ""
}

// authSetup holds the OIDC flags and what they name on disk.
type authSetup struct {
	oidcConfig
	secret   string
	scopeMap oidc.ScopeMap
	key      token.Key
	keys     token.Keys
}

// readOIDCFiles reads the client secret and the scope map and finds the
// issuing key.
func readOIDCFiles(c oidcConfig, keys token.Keys) (authSetup, error) {
	f := authSetup{oidcConfig: c, keys: keys}
	k, ok := keys[c.issueKeyID]
	if !ok {
		return f, fmt.Errorf("-token-issue-key-id %s isn't in -token-key-dir", c.issueKeyID)
	}
	f.key = k
	b, err := os.ReadFile(c.secretFile)
	if err != nil {
		return f, fmt.Errorf("oidc client secret: %w", err)
	}
	f.secret = string(bytes.TrimRight(b, " \t\r\n"))
	if f.secret == "" {
		return f, fmt.Errorf("oidc client secret %s is empty", c.secretFile)
	}
	b, err = os.ReadFile(c.scopeMapFile)
	if err != nil {
		return f, fmt.Errorf("oidc scope map: %w", err)
	}
	if f.scopeMap, err = oidc.ParseScopeMap(b, builtin.CheckScope); err != nil {
		return f, fmt.Errorf("oidc scope map %s: %w", c.scopeMapFile, err)
	}
	return f, nil
}

// handler discovers the issuer and returns the /-/auth/ endpoints.
func (f authSetup) handler(ctx context.Context, revs *token.RevocationCache, aw *audit.Writer, client *http.Client, log *slog.Logger) (http.Handler, error) {
	c, keys := f.oidcConfig, f.keys
	p, err := oidc.Discover(ctx, oidc.Config{
		Issuer:        c.issuer,
		Algorithms:    strings.Split(c.algorithms, ","),
		GroupsClaim:   c.groupsClaim,
		ScopeMap:      f.scopeMap,
		RevokedBefore: revs.SubjectBefore,
		Now:           time.Now,
		HTTPClient:    client,
	})
	if err != nil {
		return nil, err
	}
	return oidc.NewHandler(oidc.HandlerConfig{
		Provider:     p,
		Issuer:       c.issuer,
		WebClientID:  c.clientID,
		ClientSecret: f.secret,
		CLIClientID:  c.cliClientID,
		Scopes:       strings.Split(c.scopes, ","),
		PublicURL:    c.publicURL,
		Issue: func(ctx context.Context, cl oidc.Claims) (string, string, error) {
			return issueAudited(ctx, f.key, aw, cl, time.Now())
		},
		SealLogin: func(ls *margitv1.LoginState) (string, error) { return token.SealLogin(f.key, ls) },
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenLogin(keys, s, time.Now()) },
		Now:       time.Now,
		Log:       log,
	}), nil
}

// issueAudited issues a human token for cl and records it in aw before it
// returns the token, so no token leaves without an event ([ADR 0026]).
//
// [ADR 0026]: docs/adr/0026-audit-log.md
func issueAudited(ctx context.Context, k token.Key, aw *audit.Writer, cl oidc.Claims, now time.Time) (tok, id string, err error) {
	tok, id, err = token.Issue(k, token.Claims{Subject: cl.Subject, Groups: cl.Groups, Scopes: cl.Scopes}, now, oidc.TokenLifetime)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
	}
	err = aw.Write(ctx, &margitv1.AuditEvent{
		Actor:     cl.Subject,
		RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_TokenIssued{TokenIssued: &margitv1.TokenIssued{
			TokenId: id, Subject: cl.Subject, Scopes: cl.Scopes, Expires: timestamppb.New(ulid.Time(id).Add(oidc.TokenLifetime)),
		}},
	})
	if err != nil {
		return "", "", err
	}
	return tok, id, nil
}
