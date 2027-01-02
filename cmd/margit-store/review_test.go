package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	reviewForge  = "https://forge.example.com"
	loginCookie  = "__Host-margit-login"
	reviewCookie = "__Host-margit-review"
)

func TestReviewForgeURLFlag(t *testing.T) {
	base := accountServeArgs(t, "http://127.0.0.1:1")
	if c, err := parseFlags(base, io.Discard); err != nil || c.reviewForgeURL != "" {
		t.Errorf("without the flag: %q, %v, want it off", c.reviewForgeURL, err)
	}
	for in, want := range map[string]string{
		reviewForge:                 reviewForge,
		reviewForge + "/":           reviewForge,
		reviewForge + ":8443":       reviewForge + ":8443",
		"https://xn--bcher-kva.com": "https://xn--bcher-kva.com",
		"https://example.com":       "https://example.com",

		// The page links to the URL as a browser writes it.
		"https://Forge.Example.com:0443/":      reviewForge,
		"https://[2001:0db8:0:0:0:0:0:1]:8443": "https://[2001:db8::1]:8443",
	} {
		if c, err := parseFlags(append(base, "-review-forge-url="+in), io.Discard); err != nil || c.reviewForgeURL != want {
			t.Errorf("%s: %q, %v, want %q", in, c.reviewForgeURL, err, want)
		}
	}

	noOIDC := only(set(oidcArgs(t, "http://127.0.0.1:1"), "oidc-issuer", ""), "")
	noAccounts := oidcArgs(t, "http://127.0.0.1:1")
	hooks := "-webhooks=" + writeFile(t, "webhooks", `{}`)
	const (
		malformed = "-review-forge-url must be https://host[:port]"
		sameHost  = "the host of -review-forge-url must differ"
		badHost   = "-review-forge-url needs a host name in ASCII"
		badPublic = "-public-url needs a host name in ASCII"
	)
	for name, tc := range map[string]struct {
		args []string
		url  string
		want string
	}{
		"empty":                   {base, "", "-review-forge-url must not be empty"},
		"no issuer":               {noOIDC, reviewForge, "-review-forge-url needs -oidc-issuer"},
		"webhooks but no issuer":  {append(noOIDC, "-public-url=https://git.example.com", hooks), reviewForge, "-review-forge-url needs -oidc-issuer"},
		"no accounts":             {noAccounts, reviewForge, "-review-forge-url needs -account-pin-file"},
		"http":                    {base, "http://forge.example.com", malformed},
		"no host":                 {base, "https://:443", malformed},
		"user":                    {base, "https://u@forge.example.com", malformed},
		"path":                    {base, reviewForge + "/forge", malformed},
		"query":                   {base, reviewForge + "?x=1", malformed},
		"empty fragment":          {base, reviewForge + "#", malformed},
		"same host":               {base, "https://git.example.com", sameHost},
		"same host, other port":   {base, "https://git.example.com:8443", sameHost},
		"same host, other case":   {base, "https://GIT.example.com", sameHost},
		"same host, final dot":    {base, "https://git.example.com.", sameHost},
		"same address":            {set(base, "public-url", "https://[::1]"), "https://[0:0:0:0:0:0:0:1]:8443", sameHost},
		"not ASCII":               {base, "https://bücher.example", badHost},
		"public URL not in ASCII": {set(base, "public-url", "https://bücher.example"), reviewForge, badPublic},

		// Browsers write U+0130 as the xn-- form here, and Unicode lower case as i.
		"dotted capital I":               {set(base, "public-url", "https://xn--i-9bb.example"), "https://\u0130.example:8443", badHost},
		"dotted capital I in public URL": {set(base, "public-url", "https://\u0130.example"), "https://xn--i-9bb.example:8443", badPublic},

		// Browsers read the first as the address in -public-url.
		"address with leading zeros": {set(base, "public-url", "https://192.0.2.1"), "https://192.0.2.001:8443", badHost},
		"public address in hex":      {set(base, "public-url", "https://0xc0000201"), "https://192.0.2.1", badPublic},
		"port too high":              {base, reviewForge + ":65536", malformed},
		"public port too high":       {set(base, "public-url", "https://git.example.com:65536"), reviewForge, "-public-url must be"},
	} {
		var stderr strings.Builder
		if _, err := parseFlags(append(tc.args[:len(tc.args):len(tc.args)], "-review-forge-url="+tc.url), &stderr); !errors.Is(err, errUsage) || !strings.HasPrefix(stderr.String(), tc.want) {
			first, _, _ := strings.Cut(stderr.String(), "\n")
			t.Errorf("%s: %v, %q, want errUsage and %q", name, err, first, tc.want)
		}
	}
}

// A form counts as from storage's own page if its Origin header is what a browser
// writes for -public-url, however the flag spells it.
func TestReviewOwnOrigin(t *testing.T) {
	_, f, cfg := reviewSetup(t)
	for _, tc := range []struct{ publicURL, header string }{
		{"https://[2001:0db8:0:0:0:0:0:1]", "https://[2001:db8::1]"},
		{"https://[::ffff:192.0.2.1]:08443", "https://[::ffff:c000:201]:8443"},
		{"https://Git.Example.com:0443", "https://git.example.com"},
	} {
		f.publicURL = tc.publicURL
		h := f.reviewHandler(nil, cfg)
		for header, want := range map[string]int{
			// The request has no cookie, which is checked after the origin.
			tc.header:                   http.StatusBadRequest,
			"https://forge.example.com": http.StatusForbidden,
		} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/-/review/confirm", nil)
			r.Header.Set("Origin", header)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Errorf("%s from %s: %d, want %d", tc.publicURL, header, w.Code, want)
			}
		}
	}
}

func TestWithReview(t *testing.T) {
	answer := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	}
	get := func(h http.Handler, path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://x"+path, nil))
		return w.Code
	}
	h := withReview(answer(http.StatusTeapot), answer(http.StatusAccepted))
	for path, want := range map[string]int{
		"/-/review/approve": http.StatusAccepted, "/-/review/confirm": http.StatusAccepted, "/-/review/x": http.StatusAccepted,
		"/-/review": http.StatusTeapot, "/-/reviewx": http.StatusTeapot, "//-/review/approve": http.StatusTeapot, "/acme/review/approve": http.StatusTeapot,
	} {
		if got := get(h, path); got != want {
			t.Errorf("%s: %d, want %d", path, got, want)
		}
	}
	if got := get(withReview(answer(http.StatusTeapot), nil), "/-/review/approve"); got != http.StatusTeapot {
		t.Errorf("approval page off: %d, want git", got)
	}
}

func TestApprovalError(t *testing.T) {
	kinds := []error{oidc.ErrNoAccess, oidc.ErrRefused, oidc.ErrInvalid}
	for _, tc := range []struct{ err, want error }{
		{decide.ErrNoAccess, oidc.ErrNoAccess},
		{decide.ErrAccountRefused, oidc.ErrRefused},
		{decide.ErrNoAccount, oidc.ErrRefused},
		{authn.ErrUnauthenticated, oidc.ErrInvalid},
		{wal.ErrReviewUnavailable, nil},
		{context.DeadlineExceeded, nil},
		{errPinMismatch, nil},
		{nil, nil},
	} {
		in := tc.err
		if in != nil {
			in = fmt.Errorf("decide: %w", in)
		}
		got := approvalError(in)
		if !errors.Is(got, tc.err) {
			t.Errorf("%v: %v lost the cause", tc.err, got)
		}
		for _, kind := range kinds {
			if errors.Is(got, kind) != errors.Is(tc.want, kind) {
				t.Errorf("%v: %v, want only %v", tc.err, got, tc.want)
			}
		}
	}
}

// admitAll is an account policy that accepts every sign-in.
type admitAll struct{}

func (admitAll) Admit(context.Context, oidc.Login) error { return nil }

func (admitAll) Confirm(context.Context, oidc.Login, time.Time) error { return nil }

// reviewPod is a registerPod with the approval page, or without it if forgeURL is empty.
func reviewPod(t *testing.T, forgeURL string, log io.Writer) *registerPod {
	t.Helper()
	return newRegisterPod(t, func(o *podOptions) {
		o.accounts, o.forgeURL, o.log = admitAll{}, forgeURL, slog.New(slog.NewTextHandler(log, nil))
	})
}

// reviewSetup returns a reviewPod with the setup and the configuration of its handlers.
func reviewSetup(t *testing.T) (*registerPod, *authSetup, storageapi.Config) {
	t.Helper()
	var f *authSetup
	var cfg storageapi.Config
	p := newRegisterPod(t, func(o *podOptions) {
		o.accounts, o.forgeURL = admitAll{}, reviewForge
		o.keep(&f, &cfg)
	})
	return p, f, cfg
}

func (p *registerPod) approveURL() string {
	return p.srv.URL + "/-/review/approve?" + url.Values{
		"org": {"acme"}, "repo": {"app"}, "repository_id": {p.repo},
		"pull_request_id": {"01ARYZ6S41TSV4RRFFQ69G5FA1"}, "version_id": {"01ARYZ6S41TSV4RRFFQ69G5FA2"},
	}.Encode()
}

func (p *registerPod) get(target string, cookies ...*http.Cookie) reply {
	p.t.Helper()
	req := newRequest(p.t, http.MethodGet, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return send(p.t, p.srv, req)
}

func replyCookie(r reply, name string) *http.Cookie {
	for _, c := range r.cookies {
		if c.Name == name && c.MaxAge > 0 {
			return c
		}
	}
	return nil
}

// setsCookie reports whether r sets the cookie name with any lifetime. A browser keeps
// one without Max-Age for its session, and replyCookie leaves that out.
func setsCookie(r reply, name string) bool {
	return slices.ContainsFunc(r.cookies, func(c *http.Cookie) bool { return c.Name == name })
}

// signInToApprove opens the link on p's pod and returns the reply of the callback on srv,
// which can be another pod.
func (p *registerPod) signInToApprove(srv *httptest.Server) reply {
	p.t.Helper()
	return p.followApproval(p.approveURL(), srv)
}

// followApproval is signInToApprove for the link target.
func (p *registerPod) followApproval(target string, srv *httptest.Server) reply {
	p.t.Helper()
	start := p.get(target)
	login := replyCookie(start, loginCookie)
	to, err := url.Parse(start.location)
	if err != nil || start.status != http.StatusFound || login == nil || !strings.HasPrefix(start.location, p.idp.URL+"/auth?") {
		// The location and its parse error can hold the login state.
		p.t.Fatalf("start: %d with a login cookie: %t, want 302 to the IdP with one", start.status, login != nil)
	}
	q := to.Query()
	if got := q.Get("redirect_uri"); got != "https://git.example.com/-/auth/callback" {
		p.t.Errorf("redirect URI %q", got)
	}
	return p.get(srv.URL+"/-/auth/callback?"+url.Values{"state": {q.Get("state")}, "code": {q.Get("nonce")}}.Encode(), login)
}

func (p *registerPod) grants() []*margitv1.ReviewGrant {
	p.t.Helper()
	var out []*margitv1.ReviewGrant
	for _, e := range auditEvents(p.t, p.st) {
		if g := e.GetReviewGrant(); g != nil {
			out = append(out, g)
		}
	}
	return out
}

// The link, the callback and the page use the same keys, accounts and access. The
// version isn't registered, which the page tells only somebody with access.
func TestReviewSignIn(t *testing.T) {
	p := reviewPod(t, reviewForge, io.Discard)
	got := p.signInToApprove(p.srv)
	c := replyCookie(got, reviewCookie)
	if got.status != http.StatusSeeOther || got.location != "/-/review/confirm" || c == nil {
		t.Fatalf("callback: %d to %q with %v, want the page\n%s", got.status, got.location, got.cookies, got.body)
	}
	if strings.Contains(got.body, "mgt_") {
		t.Error("the callback returned an access token")
	}
	grants := p.grants()
	if len(grants) != 1 || strings.Join(grants[0].GetScopes(), ",") != "acme/app:write" {
		t.Errorf("grants %v, want one for acme/app", grants)
	}

	page := p.srv.URL + got.location
	if r := p.get(page, c); r.status != http.StatusNotFound || !strings.Contains(r.body, "registered") {
		t.Errorf("page: %d\n%s, want an unregistered version", r.status, r.body)
	}

	// The page asks the pod's own authorizer and accounts on every request.
	p.alice.denied = true
	if r := p.get(page, c); r.status != http.StatusNotFound || strings.Contains(r.body, "registered") {
		t.Errorf("page without access: %d\n%s, want no such repository", r.status, r.body)
	}
	p.alice.denied, p.alice.suspended = false, true
	if r := p.get(page, c); r.status != http.StatusForbidden {
		t.Errorf("page while suspended: %d, want 403", r.status)
	}
	if n := len(p.grants()); n != 1 {
		t.Errorf("%d grants after showing the page, want 1", n)
	}
}

// Each refusal of the access check has its own status, and leaves neither a cookie nor
// an event. The log names nobody.
func TestReviewSignInRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*registerPod)
		want   int
	}{
		"no access":  {func(p *registerPod) { p.alice.denied = true }, http.StatusNotFound},
		"suspended":  {func(p *registerPod) { p.alice.suspended = true }, http.StatusForbidden},
		"no account": {func(p *registerPod) { p.alice.account = "" }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			p := reviewPod(t, reviewForge, &log)
			tc.change(p)
			got := p.signInToApprove(p.srv)

			// Close waits for the handler, which writes the log.
			p.srv.Close()
			if got.status != tc.want || setsCookie(got, reviewCookie) || len(p.grants()) != 0 {
				t.Errorf("%d with %v and grants %v, want %d and nothing else", got.status, got.cookies, p.grants(), tc.want)
			}
			if !strings.Contains(log.String(), "login refused") || strings.Contains(log.String(), "alice") {
				t.Errorf("log %q, want the refusal without the subject", log.String())
			}
		})
	}
}

// The callback asks for each action by itself, and a denied one gets the page of a
// repository that has another ID. alice may approve the version otherwise, and the
// refused sign-ins leave no approval in the log.
func TestReviewSignInNoAccessSame(t *testing.T) {
	h := newReviewHost(t, "alice")
	var lacks authz.Action
	srv := h.pod(h.b, h.st, func(c *storageapi.Config) {
		allowed := c.Authz
		c.Authz = authz.Func(func(ctx context.Context, by authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
			if lacks != 0 && act == lacks {
				return false, nil
			}
			return allowed.Check(ctx, by, accountID, act, res)
		})
	})
	registered := h.read().Version
	unapproved := func(after string) {
		t.Helper()
		if got := h.approvals(); len(got) != 0 || h.read().Version != registered {
			t.Errorf("%s: approvals %v, or another commit", after, got)
		}
	}

	other := strings.Replace(h.approveURL(), h.repo, "01ARYZ6S41TSV4RRFFQ69G5FA9", 1)
	missing := h.followApproval(other, srv)
	if missing.status != http.StatusNotFound || setsCookie(missing, reviewCookie) {
		t.Fatalf("other repository ID: %d with %v, want 404 and no confirmation\n%s", missing.status, missing.cookies, missing.body)
	}
	unapproved("other repository ID")
	account := h.binding("alice").GetAccountId()
	if account == "" {
		t.Fatal("alice has no account after her first sign-in")
	}
	for name, act := range map[string]authz.Action{"Read": authz.Read, "Write": authz.Write, "ReadSelf": authz.ReadSelf} {
		lacks = act
		got := h.signInToApprove(srv)
		if got.status != missing.status || got.body != missing.body || got.location != "" || setsCookie(got, reviewCookie) {
			t.Errorf("no %s: %d to %q with %v\n%s, want the page of a missing repository", name, got.status, got.location, got.cookies, got.body)
		}
		if strings.Contains(got.body, account) || strings.Contains(got.body, "alice") {
			t.Errorf("no %s: the page names the person\n%s", name, got.body)
		}
		unapproved("no " + name)
	}
	if g := h.grants(); len(g) != 0 {
		t.Errorf("grants %v, want none", g)
	}

	// The same sign-in passes once she has all three again, and its form approves.
	lacks = 0
	got := h.signInToApprove(srv)
	c, _ := h.confirmed(got)
	if g := h.grants(); len(g) != 1 {
		t.Errorf("with access: grants %v, want one", g)
	}
	unapproved("with access")
	if r := h.submit(srv, c, approvalFields(h.get(srv.URL+got.location, c))); r.status != http.StatusOK {
		t.Fatalf("form: %d\n%s", r.status, r.body)
	}
	if a := h.approvals(); len(a) != 1 || a[0].GetActorAccountId() != account {
		t.Errorf("approvals %v, want only alice's", a)
	}
}

// slowReads delays each read of a key that contains part by took, whatever its context
// says.
type slowReads struct {
	objectstore.Getter
	part string
	took time.Duration
}

func (s slowReads) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Getter.Get(ctx, key, v)
	if err == nil && strings.Contains(key, s.part) {
		time.Sleep(s.took)
	}
	return o, err
}

// A lookup that succeeds too late is no decision, so the callback issues nothing.
func TestReviewSignInDeadline(t *testing.T) {
	p, setup, _ := reviewSetup(t)
	for took, want := range map[time.Duration]error{
		writeAccessTimeout - time.Nanosecond: nil,
		writeAccessTimeout:                   context.DeadlineExceeded,
	} {
		synctest.Test(t, func(t *testing.T) {
			guard := wal.NewGuard(slowReads{p.st, "/review/", took}, signingtest.Verifier(t, fake.New(nil)))
			f := *setup
			f.useRepos(repoAccess{names.NewCache(p.st), guard, p.alice}, reviewForge, token.NewRevocationCache(p.st, time.Now),
				wal.NewWriter(p.st, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{p.repo: sessionMarker}))
			var hc oidc.HandlerConfig
			f.addApprovals(&hc, nil)
			start := time.Now()
			seq, err := hc.Approvals.LatestWithdrawal(t.Context(), oidc.Claims{Subject: authn.HumanSubject(p.idp.URL, "alice"), Scopes: []string{"acme/app:write"}}, start,
				oidc.Approval{Org: "acme", Repo: "app", RepoID: p.repo, PullRequestID: "01ARYZ6S41TSV4RRFFQ69G5FA1", VersionID: "01ARYZ6S41TSV4RRFFQ69G5FA2"})
			if !errors.Is(err, want) || seq != 0 || time.Since(start) != took {
				t.Errorf("%d, %v after %v, want %v after %v", seq, err, time.Since(start), want, took)
			}
		})
	}
}

// Without the flag nothing serves the routes, and the callback refuses the login state of
// a pod that has it.
func TestReviewOff(t *testing.T) {
	on := reviewPod(t, reviewForge, io.Discard)
	start := on.get(on.approveURL())
	to, err := url.Parse(start.location)
	if err != nil {
		t.Fatal(err)
	}
	q := to.Query()

	off := reviewPod(t, "", io.Discard)
	if r := off.get(off.approveURL()); r.status != http.StatusNotFound || len(r.cookies) != 0 {
		t.Errorf("approve: %d with %v, want git's 404", r.status, r.cookies)
	}
	r := off.get(off.srv.URL+"/-/auth/callback?"+url.Values{"state": {q.Get("state")}, "code": {q.Get("nonce")}}.Encode(), replyCookie(start, loginCookie))
	if r.status != http.StatusBadRequest || len(r.cookies) != 0 || len(off.grants()) != 0 {
		t.Errorf("callback: %d with %v, want 400 and no cookie", r.status, r.cookies)
	}
}

// Unless a pod has both the approval page and the forge clients for merges, it issues no
// ticket, starts no sign-in for one, has no page to merge, and refuses the login state of a
// pod that has all of them.
func TestReviewMergeOff(t *testing.T) {
	ticketFor := func(p *registerPod) string {
		return "/-/review/merge?" + url.Values{"ticket": {p.sealTicket(p.repo, "web-1", time.Now().Add(15*time.Minute), make([]byte, 48))}}.Encode()
	}
	on := mergePod(t)
	start := on.get(on.srv.URL + ticketFor(on))
	login := replyCookie(start, loginCookie)
	to, err := url.Parse(start.location)
	if err != nil || start.status != http.StatusFound || login == nil {
		t.Fatalf("start: %d with a login cookie: %t, want 302 with one", start.status, login != nil)
	}
	callback := "/-/auth/callback?" + url.Values{"state": {to.Query().Get("state")}, "code": {to.Query().Get("nonce")}}.Encode()

	for name, tc := range map[string]struct {
		forgeURL string
		clients  *forgeclient.Clients
	}{
		"neither":            {"", nil},
		"only approvals":     {reviewForge, nil},
		"only forge clients": {"", &forgeclient.Clients{}},
	} {
		p := newRegisterPod(t, func(o *podOptions) {
			o.accounts, o.forgeURL = admitAll{}, tc.forgeURL
			setup := o.setup
			o.setup = func(f *authSetup) {
				setup(f)
				f.mergeClients = tc.clients
			}
		})
		ask := newRequest(t, http.MethodPost, p.srv.URL+mergeTicketRoute, nil)
		ask.Header.Set(forgeclient.Header, "forge:"+forgeSecret(7))
		if r := send(t, p.srv, ask); r.status != http.StatusNotImplemented {
			t.Errorf("%s: ticket route %d, want 501", name, r.status)
		}
		if r := p.get(p.srv.URL + ticketFor(p)); r.status != http.StatusNotFound || r.location != "" || len(r.cookies) != 0 {
			t.Errorf("%s: %d with a redirect: %t and %d cookies, want 404", name, r.status, r.location != "", len(r.cookies))
		}
		if r := p.get(p.srv.URL+callback, login); r.status != http.StatusBadRequest || len(r.cookies) != 0 || len(p.grants()) != 0 {
			t.Errorf("%s: callback %d with %d cookies, want 400, no cookie and no grant", name, r.status, len(r.cookies))
		}
		if r := p.get(p.srv.URL + "/-/review/merge/confirm"); r.status != http.StatusNotFound || len(r.cookies) != 0 {
			t.Errorf("%s: page %d with %v, want 404", name, r.status, r.cookies)
		}
		req := newRequest(t, http.MethodPost, p.srv.URL+"/-/review/merge/confirm", url.Values{"form_token": {"x"}})
		req.Header.Set("Origin", p.srv.URL)
		if r := send(t, p.srv, req); r.status != http.StatusNotFound || len(r.cookies) != 0 {
			t.Errorf("%s: form %d with %v, want 404", name, r.status, r.cookies)
		}
	}
}

// A pod whose accounts are closed starts no sign-in, although the flag is on.
func TestReviewAccountsClosed(t *testing.T) {
	p := newRegisterPod(t, func(o *podOptions) {
		o.forgeURL = reviewForge
		setup := o.setup
		o.setup = func(f *authSetup) {
			setup(f)
			f.closeAccounts()
		}
	})
	if r := p.get(p.approveURL()); r.status != http.StatusInternalServerError || r.location != "" || len(r.cookies) != 0 {
		t.Errorf("%d to %q with %v, want 500", r.status, r.location, r.cookies)
	}
}
