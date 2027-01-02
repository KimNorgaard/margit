package reviewpage_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	issuer    = "https://idp.example"
	publicURL = "https://git.example"
	cookie    = "__Host-margit-review"
	otherID   = "01JGXXX0000000000000000000"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

// pod is a handler over a repository with one registered version, which bob may approve.
type pod struct {
	t   *testing.T
	s   *fake.Store
	cfg reviewpage.Config
	key token.Key
	log bytes.Buffer

	source, base string

	denied map[authz.Action]bool
}

func newPod(t *testing.T) *pod {
	t.Helper()
	return newPodWith(t, "hello\n")
}

// newPodWith is newPod with content as the file that the version adds.
func newPodWith(t *testing.T, content string) *pod {
	t.Helper()
	key, err := token.NewKey(bytes.Repeat([]byte{7}, 48))
	if err != nil {
		t.Fatal(err)
	}
	p := &pod{t: t, s: fake.New(nil), key: key, denied: map[authz.Action]bool{}}
	guard := wal.NewGuard(p.s, signingtest.Verifier(t, fake.New(time.Now)))
	w := wal.NewWriter(p.s, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	p.fill(guard, w, content)
	p.cfg = reviewpage.Config{
		Start: func(http.ResponseWriter, *http.Request, decide.BrowserVersion) error {
			t.Error("the handler started a sign-in")
			return nil
		},
		Open: func(v string) (*margitv1.ReviewConfirmation, error) {
			return token.OpenConfirmation(token.Keys{key.ID: key}, v, time.Now())
		},
		Access: decide.BrowserAccess{
			Revoked: func(context.Context, *margitv1.AccessToken) (bool, error) { return false, nil },
			Accepts: func(context.Context, string, time.Time) (string, bool, error) { return accountID, true, nil },
			Names:   names.NewCache(p.s), Guard: guard, WAL: w,
			Authz: authz.Func(func(ctx context.Context, by authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
				if p.denied[act] {
					return false, nil
				}
				return builtin.New().Check(ctx, by, accountID, act, res)
			}),
			Lifetime: token.ConfirmationLifetime, Now: time.Now,
		},
		Decider: decide.Decider{
			Guard: guard, WAL: w, Cache: cache.New(t.TempDir(), p.s, guard, cache.Options{}), Git: gitexectest.Runner(),
		},
		ReadSlots: make(chan struct{}, 1), Origin: publicURL, ForgeURL: forgeURL, Log: slog.New(slog.NewTextHandler(&p.log, nil)),
	}
	return p
}

// fill stores the repository acme/web.app and registers alice's pull request, whose one
// commit carol pushed.
func (p *pod) fill(guard *wal.Guard, w *wal.Writer, content string) {
	t := p.t
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: 1, RepoId: repoID})
	must(err)
	_, err = p.s.Put(t.Context(), names.Key("acme", "web.app"), bytes.NewReader(claim), int64(len(claim)), objectstore.CreateOnly())
	must(err)
	_, err = w.Create(t.Context(), wal.Actor{}, repoID, "acme", "web.app", []byte("refs/heads/main"))
	must(err)

	src := t.TempDir()
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir, cmd.Stdin = src, strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	push := func(a wal.Actor, ref, oid string, introduced ...wal.IntroducedCommit) {
		t.Helper()
		name := filepath.Join(t.TempDir(), "pack")
		sum := git(oid+"\n", "pack-objects", "-q", "--revs", name)
		open := func(ext string) io.ReadSeeker {
			b, err := os.ReadFile(name + "-" + sum + ext) // #nosec G304 -- A file that git wrote for this test.
			must(err)
			return bytes.NewReader(b)
		}
		snap, err := guard.Read(t.Context(), repoID)
		must(err)
		_, err = w.PushReview(t.Context(), a, repoID, snap, []*margitv1.RefUpdate{{Ref: []byte(ref), NewOid: oid}},
			&wal.Pack{Data: open(".pack"), Index: open(".idx")}, nil, wal.Review{
				Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
					return introduced, nil
				},
			})
		must(err)
	}
	git("", "init", "-q")
	const by = "committer t <t@example.com> 1700000000 +0000\ndata 0\n"
	git("commit refs/heads/main\n"+by+"\ncommit refs/heads/dev\n"+by+"from refs/heads/main\nM 100644 inline hello.txt\n"+fmt.Sprintf("data %d\n%s\n", len(content), content), "fast-import", "--quiet")
	p.base, p.source = git("", "rev-parse", "main"), git("", "rev-parse", "dev")
	push(wal.Actor{}, "refs/heads/main", p.base)
	waltest.EnableReview(t, p.s, signingtest.Signer(), repoID, marker)
	person := func(name, account string) wal.Actor {
		return wal.Actor{Subject: strings.TrimSuffix(subject, "bob") + name, AccountID: account, TokenID: tokenID}
	}
	alice, carol := person("alice", "01JGACC000000000000000000A"), person("carol", "01JGACC000000000000000000C")
	push(carol, "refs/heads/dev", p.source, wal.IntroducedCommit{OID: p.source})
	snap, err := guard.Read(t.Context(), repoID)
	must(err)
	_, err = w.RegisterPullRequest(t.Context(), alice, repoID, snap, &margitv1.RegisterPullRequest{
		PullRequestId: pullID,
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: alice.AccountID, OpenerSubject: alice.Subject,
			SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), FirstVersionId: versionID,
		},
		FirstVersion: &margitv1.ReviewVersion{
			AuthorAccountId: alice.AccountID, AuthorSubject: alice.Subject,
			SourceOid: p.source, TargetOid: p.base, MergeBase: p.base,
		},
	}, nil)
	must(err)
}

// confirmation is the value of bob's cookie, issued at the given age.
func (p *pod) confirmation(age time.Duration, edit func(*margitv1.ReviewConfirmation)) string {
	p.t.Helper()
	id := ulid.New(time.Now().Add(-age))
	rc := &margitv1.ReviewConfirmation{
		SchemaVersion: token.ConfirmationSchemaVersion, Org: "acme", Repo: "web.app",
		RepoId: repoID, PullRequestId: pullID, VersionId: versionID, OperationId: opID,
		Subject: subject, TokenId: id, IssuedAt: timestamppb.New(ulid.Time(id)),
		FormToken: base64.RawURLEncoding.EncodeToString(make([]byte, 32)), Scope: "acme/web.app:write",
	}
	if edit != nil {
		edit(rc)
	}
	v, err := token.SealConfirmation(p.key, rc)
	if err != nil {
		p.t.Fatal(err)
	}
	return v
}

func (p *pod) send(target string, cookies ...string) *httptest.ResponseRecorder {
	p.t.Helper()
	r := httptest.NewRequestWithContext(p.t.Context(), http.MethodGet, target, nil)
	r.Header.Set("Authorization", "Bearer "+token.Prefix+"ignored")
	for _, c := range cookies {
		r.Header.Add("Cookie", c)
	}
	w := httptest.NewRecorder()
	reviewpage.NewHandler(p.cfg).ServeHTTP(w, r)
	return w
}

// refused checks that w is an error page with the security headers, which sets no cookie
// and names neither the person nor the version.
func refused(t *testing.T, w *httptest.ResponseRecorder, status int, text string) {
	t.Helper()
	if w.Code != status || !strings.Contains(html.UnescapeString(w.Body.String()), text) {
		t.Errorf("status %d, want %d with %q\n%s", w.Code, status, text, w.Body)
	}
	for name, want := range map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
		"Set-Cookie":              "", "Location": "",
	} {
		if got := w.Header().Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	for _, secret := range []string{accountID, subject, "acme", repoID, pullID, versionID, otherID, forgeClient, "<form", "hello"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Errorf("the page holds %q\n%s", secret, w.Body)
		}
	}
}

func query() url.Values {
	return url.Values{"org": {"acme"}, "repo": {"web.app"}, "repository_id": {repoID}, "pull_request_id": {pullID}, "version_id": {versionID}}
}

// discovery answers the discovery request in-process.
type discovery struct{}

func (discovery) RoundTrip(r *http.Request) (*http.Response, error) {
	const doc = `{"issuer":"` + issuer + `","authorization_endpoint":"` + issuer + `/auth","token_endpoint":"` + issuer + `/token","jwks_uri":"` + issuer + `/keys","keys":[]}`
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(doc)), Request: r,
	}, nil
}

// The sign-in is bound to the version in the link. The handler has no repository here,
// so it can't have looked the version up, and a confirmation doesn't replace the sign-in.
func TestApprove(t *testing.T) {
	p := &pod{t: t}
	var err error
	if p.key, err = token.NewKey(bytes.Repeat([]byte{7}, 48)); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	provider, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer: issuer, Algorithms: oidc.DefaultAlgorithms, Now: time.Now, HTTPClient: &http.Client{Transport: discovery{}},
		RevokedBefore: func(context.Context, string) (time.Time, bool, error) { return time.Time{}, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	client := oidc.HandlerConfig{
		Provider: provider, WebClientID: "web", Scopes: []string{"openid"}, PublicURL: publicURL, Now: time.Now, Log: log,
		SealApprovalLogin: func(ls *margitv1.LoginState) (string, error) { return token.SealApprovalLogin(p.key, ls) },
	}
	p.cfg = reviewpage.Config{
		Start: func(w http.ResponseWriter, r *http.Request, v decide.BrowserVersion) error {
			return oidc.StartApproval(client, w, r, oidc.Approval{Org: v.Org, Repo: v.Repo, RepoID: v.RepositoryID, PullRequestID: v.PullRequestID, VersionID: v.VersionID})
		},
		ReadSlots: make(chan struct{}, 1), Origin: publicURL, Log: log,
	}
	w := p.send("/-/review/approve?"+query().Encode(), cookie+"="+p.confirmation(0, nil))
	loc, err := w.Result().Location()
	if err != nil || w.Code != http.StatusFound || loc.Host != "idp.example" || loc.Query().Get("redirect_uri") != publicURL+"/-/auth/callback" {
		t.Fatalf("status %d to %v, %v, want a redirect to the IdP", w.Code, loc, err)
	}
	if strings.Contains(loc.String(), pullID) || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("redirect to %v with headers %v", loc, w.Header())
	}
	set := w.Result().Cookies()
	if len(set) != 1 || set[0].Name != "__Host-margit-login" {
		t.Fatalf("cookies %v, want only the login state", set)
	}
	ls, err := token.OpenApprovalLogin(token.Keys{p.key.ID: p.key}, set[0].Value, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if ls.GetOrg() != "acme" || ls.GetRepo() != "web.app" || ls.GetRepoId() != repoID || ls.GetPullRequestId() != pullID || ls.GetVersionId() != versionID {
		t.Errorf("login state %v, want the version in the link", ls)
	}
}

func TestApproveRefused(t *testing.T) {
	started := 0
	p := &pod{t: t, cfg: reviewpage.Config{
		Start: func(http.ResponseWriter, *http.Request, decide.BrowserVersion) error {
			started++
			return errors.New("boom")
		},
		ReadSlots: make(chan struct{}, 1), Origin: publicURL, Log: slog.New(slog.DiscardHandler),
	}}
	queries := map[string]string{
		"none": "", "unknown parameter": query().Encode() + "&next=x", "malformed": query().Encode() + "&%zz", "semicolon": query().Encode() + ";",
	}
	for name := range query() {
		q := query()
		q.Del(name)
		queries["no "+name] = q.Encode()
		q.Set(name, "")
		queries["empty "+name] = q.Encode()
		q.Set(name, "../X")
		queries["bad "+name] = q.Encode()
		q = query()
		q.Add(name, q.Get(name))
		queries["two of "+name] = q.Encode()
	}
	q := query()
	q.Set("version_id", strings.ToLower(versionID))
	queries["lower case ID"] = q.Encode()
	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			refused(t, p.send("/-/review/approve?"+query), http.StatusBadRequest, "one version")
		})
	}
	if started != 0 {
		t.Errorf("%d sign-ins started", started)
	}
	refused(t, p.send("/-/review/approve?"+query().Encode()), http.StatusInternalServerError, "can't start")
}

// The page shows what the cookie names, and gives its read slot back.
func TestConfirm(t *testing.T) {
	p := newPod(t)
	w := p.send("/-/review/confirm", "__Host-margit-login=x; "+cookie+"="+p.confirmation(0, nil))
	body := w.Body.String()
	if w.Code != http.StatusOK || len(p.cfg.ReadSlots) != 0 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("status %d, %d slots taken, cookies %v\n%s\n%s", w.Code, len(p.cfg.ReadSlots), w.Result().Cookies(), body, &p.log)
	}
	for _, want := range []string{accountID, subject, repoID, pullID, versionID, opID, p.source, p.base, "hello", `<form action="/-/review/confirm" method="post"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "style-src 'sha256-") {
		t.Errorf("security policy %q, want that of the page", csp)
	}
}

// Only a confirmation counts, and one that doesn't verify reaches no check.
func TestConfirmCookie(t *testing.T) {
	p := newPod(t)
	p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) {
		t.Error("the access check ran")
		return true, nil
	}
	login, err := token.SealApprovalLogin(p.key, &margitv1.LoginState{
		SchemaVersion: token.ApprovalLoginSchemaVersion, State: "s", Nonce: "n", CodeVerifier: "v", ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
		Org: "acme", Repo: "web.app", RepoId: repoID, PullRequestId: pullID, VersionId: versionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	access, _, err := token.Issue(p.key, token.Claims{Subject: subject, Scopes: []string{"acme/web.app:write"}}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	valid := p.confirmation(0, nil)
	for name, tc := range map[string]struct{ target, cookies string }{
		"none":         {"/-/review/confirm", ""},
		"garbage":      {"/-/review/confirm", cookie + "=garbage"},
		"changed":      {"/-/review/confirm", cookie + "=" + valid[:len(valid)-2]},
		"expired":      {"/-/review/confirm", cookie + "=" + p.confirmation(token.ConfirmationLifetime, nil)},
		"login state":  {"/-/review/confirm", cookie + "=" + login},
		"access token": {"/-/review/confirm", cookie + "=" + access},
		"other cookie": {"/-/review/confirm", "__Host-margit-login=" + valid},
		"two":          {"/-/review/confirm", cookie + "=" + valid + "; " + cookie + "=" + valid},
		"query":        {"/-/review/confirm?version_id=" + otherID, cookie + "=" + valid},
		"empty query":  {"/-/review/confirm?", cookie + "=" + valid},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, p.send(tc.target, tc.cookies), http.StatusBadRequest, "no valid sign-in")
		})
	}
}

// bob may approve the version otherwise, and a refused GET commits nothing.
func TestConfirmRefused(t *testing.T) {
	boom := errors.New("boom " + subject)
	const noRepository = "no such repository"
	for name, tc := range map[string]struct {
		change func(*pod)
		edit   func(*margitv1.ReviewConfirmation)
		status int
		text   string
	}{
		"no Read":     {func(p *pod) { p.denied[authz.Read] = true }, nil, http.StatusNotFound, noRepository},
		"no Write":    {func(p *pod) { p.denied[authz.Write] = true }, nil, http.StatusNotFound, noRepository},
		"no ReadSelf": {func(p *pod) { p.denied[authz.ReadSelf] = true }, nil, http.StatusNotFound, noRepository},
		"no repository": {nil, func(rc *margitv1.ReviewConfirmation) {
			rc.Repo, rc.Scope = "gone", "acme/gone:write"
		}, http.StatusNotFound, noRepository},
		"other repository ID": {nil, func(rc *margitv1.ReviewConfirmation) { rc.RepoId = otherID }, http.StatusNotFound, noRepository},
		"other pull request":  {nil, func(rc *margitv1.ReviewConfirmation) { rc.PullRequestId = otherID }, http.StatusNotFound, "isn't registered"},
		"other version":       {nil, func(rc *margitv1.ReviewConfirmation) { rc.VersionId = otherID }, http.StatusNotFound, "isn't registered"},
		"revoked": {func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return true, nil }
		}, nil, http.StatusBadRequest, "no valid sign-in"},
		"suspended": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return accountID, false, nil }
		}, nil, http.StatusForbidden, "Your account"},
		"no account": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return "", true, nil }
		}, nil, http.StatusForbidden, "Your account"},
		"other account after git": {func(p *pod) {
			accounts := []string{accountID, otherID}
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) {
				id := accounts[0]
				accounts = accounts[1:]
				return id, true, nil
			}
		}, nil, http.StatusForbidden, "Your account"},
		"no decision": {func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return false, boom }
		}, nil, http.StatusInternalServerError, "couldn't complete"},
		"timeout": {func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return false, context.DeadlineExceeded }
		}, nil, http.StatusServiceUnavailable, "too long"},
		"no review": {func(p *pod) {
			p.cfg.Decider.WAL = wal.NewWriter(p.s, p.cfg.Access.Guard, signingtest.Signer(), time.Now)
		}, nil, http.StatusConflict, "Review isn't available"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t)
			if tc.change != nil {
				tc.change(p)
			}
			p.unchanged(func() {
				refused(t, p.send("/-/review/confirm", cookie+"="+p.confirmation(0, tc.edit)), tc.status, tc.text)
			})
			if len(p.cfg.ReadSlots) != 0 {
				t.Error("a read slot is still taken")
			}
		})
	}
}

// Every answer for a repository without access is the same, headers included.
func TestConfirmNoAccessSame(t *testing.T) {
	p := newPod(t)
	missing := p.send("/-/review/confirm", cookie+"="+p.confirmation(0, func(rc *margitv1.ReviewConfirmation) {
		rc.Repo, rc.Scope = "gone", "acme/gone:write"
	}))
	p.denied[authz.Write] = true
	denied := p.send("/-/review/confirm", cookie+"="+p.confirmation(0, nil))
	if missing.Code != denied.Code || missing.Body.String() != denied.Body.String() || !maps.EqualFunc(missing.Header(), denied.Header(), func(a, b []string) bool {
		return strings.Join(a, "\n") == strings.Join(b, "\n")
	}) {
		t.Errorf("%d %v %s\nand %d %v %s", missing.Code, missing.Header(), missing.Body, denied.Code, denied.Header(), denied.Body)
	}
}

// Every refusal by the account gets the same answer, which suggests a reload. The cookie
// stays valid, so the reload shows the page once the pod knows the new account.
func TestConfirmAccountRefusedSame(t *testing.T) {
	type account struct {
		id     string
		active bool
	}
	p := newPod(t)
	v := p.confirmation(0, nil)

	// current is what the directory says about bob, and a request that reads the manifest
	// for the page changes it to next.
	var current, next account
	p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) {
		return current.id, current.active, nil
	}
	p.cfg.Decider.Guard = wal.NewGuard(&hookStore{Store: p.s, get: func() error {
		current = next
		return nil
	}}, signingtest.Verifier(t, fake.New(time.Now)))
	send := func(before, after account) *httptest.ResponseRecorder {
		current, next = before, after
		return p.send("/-/review/confirm", cookie+"="+v)
	}

	unknown, bob := account{"", true}, account{accountID, true}
	suspended, other := account{"", false}, account{otherID, true}
	first := send(unknown, unknown)
	refused(t, first, http.StatusForbidden, "wait 10 seconds and reload this page")
	for name, tc := range map[string]struct{ before, after account }{
		"suspended":              {suspended, suspended},
		"suspended after access": {bob, suspended},
		"other account":          {bob, other},
	} {
		w := send(tc.before, tc.after)
		if w.Code != first.Code || w.Body.String() != first.Body.String() || !maps.EqualFunc(w.Header(), first.Header(), slices.Equal) {
			t.Errorf("%s: %d %v %s\nand %d %v %s", name, w.Code, w.Header(), w.Body, first.Code, first.Header(), first.Body)
		}
	}
	if w := send(bob, bob); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<form") {
		t.Errorf("status %d after the reload, want the page\n%s", w.Code, w.Body)
	}
}

// Git waits for the slots that fetches use, and runs none without one.
func TestConfirmBusy(t *testing.T) {
	defer reviewpage.SetReadWait(10 * time.Millisecond)()
	p := newPod(t)
	reg := metrics.NewRegistry()
	wait, depth := reg.Histogram("wait", "Wait.", metrics.DefBuckets, "queue", "result"), reg.Gauge("depth", "Depth.", "queue")
	p.cfg.ReadQueue = metrics.NewQueue("read_slot", wait, depth)
	p.cfg.ReadSlots <- struct{}{}
	w := p.send("/-/review/confirm", cookie+"="+p.confirmation(0, nil))
	refused(t, w, http.StatusTooManyRequests, "busy")
	if w.Header().Get("Retry-After") != "10" || w.Header().Get("Connection") != "close" || len(p.cfg.ReadSlots) != 1 {
		t.Errorf("headers %v, %d slots taken", w.Header(), len(p.cfg.ReadSlots))
	}
	if v, _ := depth.Value("read_slot"); v != 0 || wait.Count("read_slot", "timeout") != 1 {
		t.Errorf("depth %v after %d timeouts, want 0 after 1", v, wait.Count("read_slot", "timeout"))
	}
}

// A client that has left ends the wait for a slot.
func TestConfirmClientLeft(t *testing.T) {
	p := newPod(t)
	p.cfg.ReadSlots <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel)
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/-/review/confirm", nil)
	r.Header.Set("Cookie", cookie+"="+p.confirmation(0, nil))
	w := httptest.NewRecorder()
	reviewpage.NewHandler(p.cfg).ServeHTTP(w, r)
	refused(t, w, http.StatusServiceUnavailable, "Reload")
}

func TestNewHandlerPanics(t *testing.T) {
	for name, cfg := range map[string]reviewpage.Config{
		"no read slots": {Origin: publicURL},
		"no origin":     {ReadSlots: make(chan struct{}, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			reviewpage.NewHandler(cfg)
		})
	}
}
