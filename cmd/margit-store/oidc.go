package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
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

	// The browser sessions of the web UI are off without forgeClientID.
	forgeClientID         string
	sessionSecretFile     string
	prevSessionSecretFile string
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
	fs.StringVar(&c.forgeClientID, "oidc-forge-client-id", "", "confidential OIDC client `ID` of margit-forge; enables browser sessions")
	fs.StringVar(&c.sessionSecretFile, "session-secret-file", "", "`file` with the secret margit-forge authenticates with, 32 random bytes in unpadded URL-safe base64")
	fs.StringVar(&c.prevSessionSecretFile, "previous-session-secret-file", "", "`file` with a second accepted secret, for rotating -session-secret-file")
}

// checkOIDCFlags returns what is wrong with the OIDC flags without reading a
// file or the network, or "".
func checkOIDCFlags(fs *flag.FlagSet, c *oidcConfig) string {
	if c.issuer == "" {
		var set string
		fs.Visit(func(f *flag.Flag) {
			if strings.HasPrefix(f.Name, "oidc-") && f.Name != "oidc-issuer" || strings.HasSuffix(f.Name, "session-secret-file") {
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
	return checkSessionFlags(c)
}

// checkSessionFlags returns what is wrong with the browser session flags, or
// "". The forge needs an audience of its own, so an ID token for the CLI or
// for storage's browser login never starts a session.
func checkSessionFlags(c *oidcConfig) string {
	switch {
	case c.forgeClientID == "" && c.sessionSecretFile != "":
		return "-session-secret-file needs -oidc-forge-client-id"
	case c.forgeClientID != "" && c.sessionSecretFile == "":
		return "-oidc-forge-client-id needs -session-secret-file"
	case c.prevSessionSecretFile != "" && c.sessionSecretFile == "":
		return "-previous-session-secret-file needs -session-secret-file"
	case c.forgeClientID != "" && (c.forgeClientID == c.clientID || c.forgeClientID == c.cliClientID):
		return "-oidc-forge-client-id must differ from -oidc-client-id and -oidc-cli-client-id"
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

	// sessionSecrets are the forge's accepted secrets.
	sessionSecrets [][]byte

	// reviewerSecrets are the forge's accepted secrets for the two active accounts
	// routes.
	reviewerSecrets [][]byte

	// repos decides on write access for the session routes.
	repos repoAccess

	// approvals checks access for an approval in the browser, and reviewForgeURL is
	// where its pages link to. useRepos sets both. While approvals is nil, the callback
	// refuses such a sign-in and reviewHandler returns nil.
	approvals      *decide.BrowserAccess
	reviewForgeURL string

	// mergeClients are the forge clients whose merges a person can confirm in the
	// browser. While it or approvals is nil, browser merges are off.
	mergeClients *forgeclient.Clients

	// The SSH listener and its login page share the registry reader and
	// signature settings. A nil writer leaves both routes and sign-in off.
	sshLogin      *sshlogin.Writer
	sshSignatures []string

	// registrar answers the session routes that register.
	registrar *storageapi.SessionRegistrar

	// useAccounts sets these, which all use repo. closeAccounts sets the others and
	// leaves repo nil. While accounts are off they must be plain nils, because an
	// interface that holds a nil pointer counts as on.
	// accounts decides on every sign-in, checker on every human credential and on
	// which accounts are active, lookup names the caller's account, admin suspends
	// and reactivates accounts, and actors finds the owner of signer keys.
	repo     *accounts.Repository
	accounts oidc.AccountPolicy
	checker  interface {
		token.AccountChecker
		Active(ctx context.Context, ids []string) ([]string, error)
		CountApprovals(ctx context.Context, review reviewindex.MergeReview) (int, error)
	}
	lookup interface {
		LookupHuman(ctx context.Context, principal string) (string, error)
	}
	admin interface {
		Suspend(ctx context.Context, actor wal.Actor, subject string) (accounts.AccountStatus, error)
		Reactivate(ctx context.Context, actor wal.Actor, subject, suspension string) (accounts.AccountStatus, error)
	}
	actors interface {
		ActorAccount(ctx context.Context, a wal.Actor) (string, error)
	}

	// signerKeys is nil unless useAccounts set it.
	signerKeys *signerkeys.Repository
}

// readOIDCFiles reads the secrets and the scope map and finds the issuing
// key.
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
	if f.scopeMap, err = oidc.ParseScopeMap(b, builtin.CheckGroupScope); err != nil {
		return f, fmt.Errorf("oidc scope map %s: %w", c.scopeMapFile, err)
	}
	f.sessionSecrets, err = readForgeSecrets("session secret", c.sessionSecretFile, c.prevSessionSecretFile)
	return f, err
}

// readForgeSecrets reads the secrets that the forge authenticates with from
// files and skips empty names. what names the secret in errors.
func readForgeSecrets(what string, files ...string) ([][]byte, error) {
	var secrets [][]byte
	for _, file := range files {
		if file == "" {
			continue
		}
		b, err := os.ReadFile(file) // #nosec G304 -- The paths come only from the operator's secret file flags.
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		s, err := oidc.ParseSessionSecret(string(bytes.TrimRight(b, " \t\r\n")))
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", what, file, err)
		}
		secrets = append(secrets, s)
	}
	return secrets, nil
}

// handlers discovers the issuer, unless accounts are closed, and returns the
// /-/auth/ endpoints and the provider for sessionsHandler. Both are nil without an
// issuer.
func (f authSetup) handlers(ctx context.Context, revs *token.RevocationCache, aw *audit.Writer, log *slog.Logger) (auth http.Handler, p *oidc.Provider, err error) {
	if f.issuer == "" {
		return nil, nil, nil
	}
	if p, err = f.provider(ctx, revs, oidc.NewHTTPClient()); err != nil {
		return nil, nil, err
	}
	return f.authHandler(p, aw, revs, log), p, nil
}

func (f authSetup) provider(ctx context.Context, revs *token.RevocationCache, client *http.Client) (*oidc.Provider, error) {
	// The issuer can be the wrong flag, so its discovery must not stop the pod.
	if _, ok := f.accounts.(closedAccounts); ok {
		return oidc.Closed(errPinMismatch), nil
	}
	return oidc.Discover(ctx, oidc.Config{
		Issuer:        f.issuer,
		Algorithms:    strings.Split(f.algorithms, ","),
		GroupsClaim:   f.groupsClaim,
		ScopeMap:      f.scopeMap,
		RevokedBefore: revs.SubjectBefore,
		Accounts:      f.accounts,
		Now:           time.Now,
		HTTPClient:    client,
	})
}

// apiHandlers returns the Storage API, and the /-/sessions and /-/review/ endpoints,
// which are nil when they are off. All of them write to repositories through c.
func (f authSetup) apiHandlers(p *oidc.Provider, st store, revs *token.RevocationCache, c storageapi.Config) (api, sessions, review http.Handler, err error) {
	if f.merges() {
		if err := checkMergeRules(c); err != nil {
			return nil, nil, nil, err
		}
	}
	f.registrar = storageapi.NewSessionRegistrar(c)
	if f.merges() {
		c.SealMergeTicket = f.sealMergeTicket
	}
	return storageapi.New(c), f.sessionsHandler(p, st, revs, c.Audit, c.Log), f.reviewHandler(p, c), nil
}

// sessionsHandler returns the /-/sessions endpoints, or nil when they are off. Only
// the routes that register use f.registrar.
func (f authSetup) sessionsHandler(p *oidc.Provider, st store, revs *token.RevocationCache, aw *audit.Writer, log *slog.Logger) http.Handler {
	if f.forgeClientID == "" {
		return nil
	}
	s := &token.Sessions{Store: st, Keys: f.keys, IssueKey: f.key, Revocations: revs, Accounts: f.checker, Audit: aw, Now: time.Now}

	// writable returns the session's person and the ID of org/repo, if they may write
	// to it.
	writable := func(ctx context.Context, id string, digest []byte, org, repo string) (wal.Actor, string, error) {
		p, accountID, err := s.Principal(ctx, id, digest)
		if err != nil {
			return wal.Actor{}, "", sessionError(err)
		}

		// Without accounts nobody has one, but that is a setting of the server and no
		// answer about the person.
		if f.checker == nil {
			return wal.Actor{}, "", errors.New("write access of a session needs accounts")
		}
		if !authn.IsHuman(p.Subject) || accountID == "" {
			return wal.Actor{}, "", fmt.Errorf("%w: session %s has no human account", oidc.ErrWriteDenied, id)
		}
		repoID, err := f.repos.writable(ctx, p, accountID, org, repo)
		return wal.Actor{Subject: p.Subject, TokenID: p.TokenID, RequestID: requestid.FromContext(ctx), AccountID: accountID}, repoID, err
	}
	return oidc.NewSessionsHandler(oidc.SessionsConfig{
		Provider:        p,
		ClientID:        f.forgeClientID,
		Secrets:         f.sessionSecrets,
		ReviewerSecrets: f.reviewerSecrets,
		Create: func(ctx context.Context, subject string, scopes []string, write bool, digest []byte) (string, time.Time, error) {
			id, expires, err := s.Create(ctx, subject, scopes, write, digest)
			return id, expires, sessionError(err)
		},
		Exchange: func(ctx context.Context, id string, digest []byte) (string, error) {
			tok, err := s.Exchange(ctx, id, digest)
			return tok, sessionError(err)
		},
		End: func(ctx context.Context, id string, digest []byte) error {
			return sessionError(s.End(ctx, id, digest))
		},
		WriteAccess: func(ctx context.Context, id string, digest []byte, org, repo string) (string, error) {
			// Principal's own limit ends when it returns, before the repository is read.
			ctx, cancel := context.WithTimeout(ctx, writeAccessTimeout)
			defer cancel()
			_, repoID, err := writable(ctx, id, digest, org, repo)
			return repoID, err
		},
		ActiveAccounts: func(ctx context.Context, id string, digest []byte, org, repo string, accountIDs []string) (string, []string, error) {
			ctx, cancel := context.WithTimeout(ctx, writeAccessTimeout)
			defer cancel()
			_, repoID, err := writable(ctx, id, digest, org, repo)

			// An empty list only checks the session.
			if err != nil || len(accountIDs) == 0 {
				return repoID, nil, err
			}
			active, err := f.checker.Active(ctx, accountIDs)
			if err != nil {
				return "", nil, fmt.Errorf("active accounts: %w", err)
			}
			return repoID, active, nil
		},
		Register: func(w http.ResponseWriter, r *http.Request, req oidc.SessionRegistration) error {
			return f.registrar.Register(w, r, func(ctx context.Context) (wal.Actor, string, error) {
				ctx, cancel := context.WithTimeout(ctx, writeAccessTimeout)
				defer cancel()
				a, repoID, err := writable(ctx, req.ID, req.Digest, req.Org, req.Repo)
				if err == nil && a.AccountID != req.AccountID {
					err = fmt.Errorf("%w: session %s belongs to another account", oidc.ErrWriteDenied, req.ID)
				}
				return a, repoID, err
			}, req.Values, req.Later)
		},
		Log: log,
	})
}

// writeAccessTimeout bounds one write access check, from the session's record to
// the repository's manifest, and the read of account states that can follow it.
const writeAccessTimeout = 30 * time.Second

// repoAccess decides which repositories a principal may write to.
type repoAccess struct {
	names *names.Cache
	guard *wal.Guard
	authz authz.Authorizer
}

// writable returns the ID of org/repo if p, with the checked accountID, may write
// to it. As in the Storage API, the check comes before any answer about the
// repository, so a refusal doesn't tell whether it exists.
func (a repoAccess) writable(ctx context.Context, p authn.Principal, accountID, org, repo string) (string, error) {
	id, lookupErr := a.names.Resolve(ctx, org, repo)
	res := authz.Resource{Org: org, Repo: repo, RepoID: id}
	missing := errors.Is(lookupErr, objectstore.ErrNotFound)
	if lookupErr == nil {
		// A repository whose manifest can't be read is checked as private.
		var snap manifest.Snapshot
		if snap, lookupErr = a.guard.Read(ctx, id); lookupErr == nil {
			res.Public = manifest.Public(snap.Manifest.GetVisibility())
		}
	}
	allowed, err := a.authz.Check(ctx, p, accountID, authz.Write, res)
	switch {
	case err != nil:
		return "", fmt.Errorf("check write access: %w", err)
	case !allowed:
		return "", fmt.Errorf("%w: session %s may not write to the repository", oidc.ErrWriteDenied, p.TokenID)
	case missing:
		return "", oidc.ErrNoRepository
	case lookupErr != nil:
		return "", lookupErr
	}
	return id, nil
}

// sessionError marks a refusal by package token as one by package oidc, which
// doesn't import it.
func sessionError(err error) error {
	if errors.Is(err, token.ErrInvalid) {
		return fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
	}
	return err
}

// authHandler returns the /-/auth/ endpoints.
func (f authSetup) authHandler(p *oidc.Provider, aw *audit.Writer, revs *token.RevocationCache, log *slog.Logger) http.Handler {
	hc := f.handlerConfig(p, aw, log)
	hc.SSH = f.sshConfig(aw, revs)
	return oidc.NewHandler(hc)
}

// handlerConfig returns the configuration of the /-/auth/ endpoints, which
// reviewHandler starts its sign-ins with.
func (f authSetup) handlerConfig(p *oidc.Provider, aw *audit.Writer, log *slog.Logger) oidc.HandlerConfig {
	c, keys := f.oidcConfig, f.keys
	hc := oidc.HandlerConfig{
		Provider:     p,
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
	}
	f.addApprovals(&hc, aw)
	f.addMerges(&hc, aw)
	return hc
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
