package storageapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// TestMain makes the test binary the pre-receive hook command and the git-sandbox
// subcommand.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "hook" && os.Args[2] == "pre-receive" {
		os.Exit(hook.Run(context.Background(), os.Stdin, os.Stderr, os.Getenv)) //nolint:forbidigo // the test binary is the hook process here
	}
	gitexectest.Main(m)
}

// tokens maps a bearer token to its principal, so a test picks the principal
// per request. A request without a token is anonymous.
type tokens map[string]authn.Principal

func (t tokens) Authenticate(r *http.Request) (authn.Principal, string, error) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return authn.Principal{}, "", nil
	}
	p, ok := t[strings.TrimPrefix(h, "Bearer ")]
	if !ok {
		return authn.Principal{}, "", authn.ErrUnauthenticated
	}
	return p, "", nil
}

var principals = tokens{
	"admin":     {Subject: "serviceaccount:admin", TokenID: "01JF0000000000000000000001", Scopes: []string{"host:admin"}},
	"acmeadmin": {Subject: "serviceaccount:acmeadmin", TokenID: "01JF0000000000000000000002", Scopes: []string{"acme/*:admin"}},
	"appadmin":  {Subject: "serviceaccount:appadmin", Scopes: []string{"acme/app:admin"}},
	"reader":    {Subject: "serviceaccount:reader", Scopes: []string{"acme/*:read"}},
	"appreader": {Subject: "serviceaccount:appreader", Scopes: []string{"acme/app:read"}},
	"other":     {Subject: "serviceaccount:other", Scopes: []string{"other/*:admin"}},
}

type env struct {
	t   *testing.T
	s   *fake.Store
	w   *wal.Writer
	c   *cache.Cache
	srv *httptest.Server

	// calls passes functions from the store of a running request to the test.
	calls chan func()
}

func newEnv(t *testing.T, az authz.Authorizer) *env {
	t.Helper()
	return newEnvWith(t, az, func(*storageapi.Config) {})
}

// newEnvWith is newEnv with a change to the handler's configuration.
func newEnvWith(t *testing.T, az authz.Authorizer, change func(*storageapi.Config)) *env {
	t.Helper()
	s := fake.New(nil)
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	c := cache.New(t.TempDir(), s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
	cfg := storageapi.Config{
		Store: s, Cache: c, Git: gitexectest.Runner(), Verifier: signingtest.Verifier(t, fake.New(nil)), WAL: w, Audit: audit.NewWriter(s, signingtest.Signer(), time.Now),
		Authn: principals, Authz: az, Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 16),
	}
	change(&cfg)
	if cfg.Names == nil {
		cfg.Names = names.NewCache(cfg.Store)
	}
	if cfg.Guard == nil {
		cfg.Guard = wal.NewGuard(cfg.Store, signingtest.Verifier(t, fake.New(time.Now)))
	}
	h := storageapi.New(cfg)
	// As in serve, so a response can be tightened.
	srv := httptest.NewUnstartedServer(writedeadline.Handler(requestid.Middleware(h), time.Minute))
	srv.Config.ConnContext = writedeadline.ConnContext
	srv.Start()
	t.Cleanup(srv.Close)
	return &env{t: t, s: s, w: w, c: c, srv: srv, calls: make(chan func())}
}

// org creates an organization without the API.
func (e *env) org(name string) {
	e.t.Helper()
	if _, err := createorg.Create(e.t.Context(), e.s, audit.NewWriter(e.s, signingtest.Signer(), time.Now), wal.Actor{}, name); err != nil {
		e.t.Fatal(err)
	}
}

// repo creates org/name without the API and returns its ID.
func (e *env) repo(org, name string, public bool) string {
	e.t.Helper()
	id, err := createrepo.Create(e.t.Context(), e.s, e.w, wal.Actor{}, org, name, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if public {
		snap, err := manifest.Read(e.t.Context(), e.s, id)
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.w.SetVisibility(e.t.Context(), wal.Actor{}, id, snap, margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
			e.t.Fatal(err)
		}
	}
	return id
}

type response struct {
	status int
	header http.Header
	body   []byte
	// close says the server closes the connection after the response.
	close bool
}

// do sends a request with token as the bearer token, if set, and a JSON body,
// if set.
func (e *env) do(method, path, token, body string) response {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return e.send(req)
}

// noRedirect returns a redirect as the response, so a test sees it.
var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

// send sends req, and runs what onTest passes to it until the response is there.
func (e *env) send(req *http.Request) response {
	e.t.Helper()
	var r response
	done := make(chan error, 1)
	go func() {
		var err error
		r, err = roundTrip(req)
		done <- err
	}()
	for {
		select {
		case fn := <-e.calls:
			fn()
		case err := <-done:
			if err != nil {
				e.t.Fatal(err)
			}
			return r
		}
	}
}

func roundTrip(req *http.Request) (response, error) {
	res, err := noRedirect.Do(req)
	if err != nil {
		return response{}, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return response{res.StatusCode, res.Header, b, res.Close}, err
}

// onTest runs fn on the goroutine that waits in send for e's response, and returns when
// fn has ended. A handler's store calls it, because only the goroutine of the test may
// call t.Fatal.
func (e *env) onTest(fn func()) {
	done := make(chan struct{})
	select {
	case e.calls <- func() { defer close(done); fn() }:
		<-done
	case <-e.t.Context().Done():
	}
}

// apiTime returns a time from a response, and fails the test for null.
func apiTime(t *testing.T, v *time.Time) time.Time {
	t.Helper()
	if v == nil {
		t.Fatal("time is null")
	}
	return *v
}

// decode decodes r's body into v and fails the test if the status isn't want.
func (r response) decode(t *testing.T, want int, v any) {
	t.Helper()
	if r.status != want {
		t.Fatalf("status %d, want %d: %s", r.status, want, r.body)
	}
	if err := json.Unmarshal(r.body, v, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func TestCreateOrg(t *testing.T) {
	e := newEnv(t, builtin.New())
	r := e.do("POST", "/-/api/v1/orgs", "admin", `{"name": "acme"}`)
	var o storageapiv1.Organization
	r.decode(t, http.StatusCreated, &o)
	stored, err := createdOrg(t, e.s, "acme")
	if err != nil || o.Id != stored || o.Name != "acme" {
		t.Fatalf("got %v, stored ID %q, %v", &o, stored, err)
	}

	r = e.do("GET", "/-/api/v1/orgs/acme", "admin", "")
	var got storageapiv1.Organization
	r.decode(t, http.StatusOK, &got)
	if got != o {
		t.Errorf("GET = %v, want %v", &got, &o)
	}

	// The audit event names the caller, its token and the request.
	events := auditEvents(t, e.s)
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	ev, p := events[0], principals["admin"]
	if ev.GetActor() != p.Subject || ev.GetActorTokenId() != p.TokenID || ev.GetRequestId() == "" {
		t.Errorf("event = %v, want actor %s with token %s and a request ID", ev, p.Subject, p.TokenID)
	}
}

func createdOrg(t *testing.T, s *fake.Store, name string) (string, error) {
	t.Helper()
	o, err := org.Read(t.Context(), s, name)
	return o.GetId(), err
}

func auditEvents(t *testing.T, s *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	var out []*margitv1.AuditEvent
	for o, err := range s.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, ev, err := audit.Read(t.Context(), s, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestOrgRefused(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	for name, tc := range map[string]struct {
		method, path, token, body string
		want                      int
	}{
		"anonymous create":        {"POST", "/-/api/v1/orgs", "", `{"name": "x"}`, http.StatusUnauthorized},
		"bad token":               {"POST", "/-/api/v1/orgs", "nope", `{"name": "x"}`, http.StatusUnauthorized},
		"organization admin":      {"POST", "/-/api/v1/orgs", "acmeadmin", `{"name": "x"}`, http.StatusForbidden},
		"exists":                  {"POST", "/-/api/v1/orgs", "admin", `{"name": "acme"}`, http.StatusConflict},
		"invalid name":            {"POST", "/-/api/v1/orgs", "admin", `{"name": "Acme"}`, http.StatusUnprocessableEntity},
		"reserved name":           {"POST", "/-/api/v1/orgs", "admin", `{"name": "api"}`, http.StatusUnprocessableEntity},
		"get missing":             {"GET", "/-/api/v1/orgs/ghost", "admin", "", http.StatusNotFound},
		"get as organization":     {"GET", "/-/api/v1/orgs/acme", "acmeadmin", "", http.StatusForbidden},
		"get anonymous":           {"GET", "/-/api/v1/orgs/acme", "", "", http.StatusUnauthorized},
		"invalid name in path":    {"GET", "/-/api/v1/orgs/-acme", "admin", "", http.StatusNotFound},
		"unknown route":           {"GET", "/-/api/v1/nothing", "admin", "", http.StatusNotFound},
		"unknown version":         {"GET", "/-/api/v2/orgs/acme", "admin", "", http.StatusNotFound},
		"wrong method":            {"DELETE", "/-/api/v1/orgs/acme", "admin", "", http.StatusNotFound},
		"double slash":            {"GET", "/-/api/v1//orgs/acme", "admin", "", http.StatusNotFound},
		"double slash create":     {"POST", "/-/api/v1//orgs", "", `{"name": "x"}`, http.StatusNotFound},
		"dot segment":             {"GET", "/-/api/v1/x/../orgs/acme", "admin", "", http.StatusNotFound},
		"trailing slash":          {"GET", "/-/api/v1/orgs/acme/", "admin", "", http.StatusNotFound},
		"denied before bad body":  {"POST", "/-/api/v1/orgs", "acmeadmin", `{"nope": 1}`, http.StatusForbidden},
		"unknown field":           {"POST", "/-/api/v1/orgs", "admin", `{"name": "x", "nope": 1}`, http.StatusBadRequest},
		"malformed":               {"POST", "/-/api/v1/orgs", "admin", `{"name":`, http.StatusBadRequest},
		"anonymous before reject": {"POST", "/-/api/v1/orgs", "", `{`, http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			r := e.do(tc.method, tc.path, tc.token, tc.body)
			var msg storageapiv1.Error
			r.decode(t, tc.want, &msg)
			if msg.Message == "" || msg.RequestId != r.header.Get("X-Request-Id") {
				t.Errorf("error body %s, X-Request-Id %q", r.body, r.header.Get("X-Request-Id"))
			}
			if tc.want == http.StatusUnauthorized && r.header.Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
		})
	}
	if _, err := org.Read(t.Context(), e.s, "x"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("a refused request created an organization: %v", err)
	}
}

func TestBodyRefused(t *testing.T) {
	e := newEnv(t, builtin.New())
	for name, tc := range map[string]struct {
		contentType, body string
		want              int
	}{
		"no content type":   {"", `{"name": "x"}`, http.StatusUnsupportedMediaType},
		"form":              {"application/x-www-form-urlencoded", `name=x`, http.StatusUnsupportedMediaType},
		"text":              {"text/plain", `{"name": "x"}`, http.StatusUnsupportedMediaType},
		"too large":         {"application/json", `{"name": "` + strings.Repeat("x", 64<<10) + `"}`, http.StatusRequestEntityTooLarge},
		"json with charset": {"application/json; charset=utf-8", `{"name": "x"}`, http.StatusCreated},
		"unknown field":     {"application/json", `{"name": "x", "x": 1}`, http.StatusBadRequest},
		"duplicate field":   {"application/json", `{"name": "x", "name": "y"}`, http.StatusBadRequest},
		"case variant":      {"application/json", `{"Name": "x"}`, http.StatusBadRequest},
		"wrong type":        {"application/json", `{"name": 1}`, http.StatusBadRequest},
		"data after":        {"application/json", `{"name": "x"} {}`, http.StatusBadRequest},
		"malformed":         {"application/json", `{"name": `, http.StatusBadRequest},
		"null":              {"application/json", `null`, http.StatusBadRequest},
		"array":             {"application/json", ` [{"name": "x"}]`, http.StatusBadRequest},
		"string":            {"application/json", `"x"`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), "POST", e.srv.URL+"/-/api/v1/orgs", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer admin")
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			if r := e.send(req); r.status != tc.want {
				t.Fatalf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
		})
	}
	if n := len(auditEvents(t, e.s)); n != 1 {
		t.Errorf("%d audit events, want 1, from the accepted request", n)
	}
	// Request fields have only their proto names, never protojson's
	// lowerCamelCase JSON names.
	if r := e.do("POST", "/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "app", "defaultBranch": "refs/heads/x"}`); r.status != http.StatusBadRequest {
		t.Errorf("camelCase field: status %d, want 400", r.status)
	}
}

func TestHeaders(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "app", true)
	for _, path := range []string{"/-/api/v1/repos/acme/app", "/-/api/v1/repos/acme/ghost", "/-/api/v1/nothing", "/-/api/v1/orgs/acme"} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "https://evil.example")
		r := e.send(req)
		if r.header.Get("X-Content-Type-Options") != "nosniff" || r.header.Get("Cache-Control") != "no-store" ||
			r.header.Get("Content-Security-Policy") != "sandbox" ||
			r.header.Get("X-Request-Id") == "" || r.header.Get("Content-Type") != "application/json" {
			t.Errorf("%s (%d): headers %v", path, r.status, r.header)
		}
		for k := range r.header {
			if strings.HasPrefix(k, "Access-Control-") {
				t.Errorf("%s: CORS header %s", path, k)
			}
		}
	}
}

func TestCreateRepo(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	var repo storageapiv1.Repository
	e.do("POST", "/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "app"}`).decode(t, http.StatusCreated, &repo)
	if repo.Org != "acme" || repo.Name != "app" || repo.Visibility != "private" || repo.DefaultBranch != "refs/heads/main" {
		t.Fatalf("repository = %v", &repo)
	}
	claim, err := names.Read(t.Context(), e.s, "acme", "app")
	if err != nil || claim.GetRepoId() != repo.Id {
		t.Fatalf("claim %v, %v, want ID %s", claim, err, repo.Id)
	}
	entry := lastEntry(t, e.s, repo.Id)
	if p := principals["acmeadmin"]; entry.GetActor() != p.Subject || entry.GetActorTokenId() != p.TokenID || entry.GetRequestId() == "" {
		t.Errorf("entry = %v, want actor %s", entry, p.Subject)
	}

	var trunk storageapiv1.Repository
	e.do("POST", "/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "lib", "default_branch": "refs/heads/trunk"}`).decode(t, http.StatusCreated, &trunk)
	if trunk.DefaultBranch != "refs/heads/trunk" {
		t.Errorf("default branch = %q", trunk.DefaultBranch)
	}
}

func lastEntry(t *testing.T, s *fake.Store, repoID string) *margitv1.Entry {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repoID)
	if err != nil {
		t.Fatal(err)
	}
	es := snap.Manifest.GetEntries()
	_, entry, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(nil)), repoID, es[len(es)-1])
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestCreateRepoRefused(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.org("other")
	e.repo("acme", "taken", false)
	for name, tc := range map[string]struct {
		path, token, body string
		want              int
	}{
		"anonymous":            {"/-/api/v1/orgs/acme/repos", "", `{"name": "app"}`, http.StatusUnauthorized},
		"repository admin":     {"/-/api/v1/orgs/acme/repos", "appadmin", `{"name": "app"}`, http.StatusForbidden},
		"reader":               {"/-/api/v1/orgs/acme/repos", "reader", `{"name": "app"}`, http.StatusForbidden},
		"host admin":           {"/-/api/v1/orgs/acme/repos", "admin", `{"name": "app"}`, http.StatusForbidden},
		"other organization":   {"/-/api/v1/orgs/acme/repos", "other", `{"name": "app"}`, http.StatusForbidden},
		"exists":               {"/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "taken"}`, http.StatusConflict},
		"invalid name":         {"/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "app.git"}`, http.StatusUnprocessableEntity},
		"empty name":           {"/-/api/v1/orgs/acme/repos", "acmeadmin", `{}`, http.StatusUnprocessableEntity},
		"invalid branch":       {"/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "app", "default_branch": "main"}`, http.StatusUnprocessableEntity},
		"missing organization": {"/-/api/v1/orgs/ghost/repos", "other", `{"name": "app"}`, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			if r := e.do("POST", tc.path, tc.token, tc.body); r.status != tc.want {
				t.Fatalf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
		})
	}
	if _, err := names.Read(t.Context(), e.s, "acme", "app"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("a refused request created acme/app: %v", err)
	}

	ghost := newEnv(t, authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, nil
	}))
	if r := ghost.do("POST", "/-/api/v1/orgs/ghost/repos", "admin", `{"name": "app"}`); r.status != http.StatusNotFound {
		t.Errorf("missing organization: status %d, want 404: %s", r.status, r.body)
	}
}

func TestGetRepo(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	pub := e.repo("acme", "pub", true)

	var repo storageapiv1.Repository
	e.do("GET", "/-/api/v1/repos/acme/app", "appreader", "").decode(t, http.StatusOK, &repo)
	want := &storageapiv1.Repository{Id: id, Org: "acme", Name: "app", Visibility: "private", DefaultBranch: "refs/heads/main"}
	if repo != *want {
		t.Errorf("got %v, want %v", &repo, want)
	}
	e.do("GET", "/-/api/v1/repos/acme/pub", "", "").decode(t, http.StatusOK, &repo)
	if repo.Id != pub || repo.Visibility != "public" {
		t.Errorf("public repository = %v", &repo)
	}

	// A caller who can't read the name gets the same answer whether or not
	// the repository exists.
	for _, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusUnauthorized}, {"other", http.StatusForbidden}} {
		existing := e.do("GET", "/-/api/v1/repos/acme/app", tc.token, "")
		missing := e.do("GET", "/-/api/v1/repos/acme/ghost", tc.token, "")
		if existing.status != tc.want || missing.status != tc.want {
			t.Errorf("token %q: existing %d, missing %d, want %d", tc.token, existing.status, missing.status, tc.want)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/ghost", "reader", ""); r.status != http.StatusNotFound {
		t.Errorf("missing repository for a reader: %d, want 404", r.status)
	}
}

func TestGetRepoUnreadable(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "pub", true)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errors.New("store down"))})
	// The repository is checked as private, so an anonymous client can't tell
	// a store error from a private repository.
	if r := e.do("GET", "/-/api/v1/repos/acme/pub", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous: %d, want 401", r.status)
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/pub", "reader", ""); r.status != http.StatusInternalServerError {
		t.Errorf("reader: %d, want 500", r.status)
	}
}

func TestUpdateRepo(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	pushBranch(t, e, id, "refs/heads/trunk")

	var repo storageapiv1.Repository
	e.do("PATCH", "/-/api/v1/repos/acme/app", "appadmin", `{"visibility": "public", "default_branch": "refs/heads/trunk"}`).decode(t, http.StatusOK, &repo)
	if repo.Visibility != "public" || repo.DefaultBranch != "refs/heads/trunk" {
		t.Fatalf("repository = %v", &repo)
	}
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil || !manifest.Public(snap.Manifest.GetVisibility()) || string(snap.Manifest.GetDefaultBranch()) != "refs/heads/trunk" {
		t.Fatalf("manifest %v, %v", snap.Manifest, err)
	}
	if p, entry := principals["appadmin"], lastEntry(t, e.s, id); entry.GetSetVisibility() == nil || entry.GetActor() != p.Subject {
		t.Errorf("last entry = %v, want a SetVisibility by %s", entry, p.Subject)
	}

	// Setting the stored value writes nothing and answers with it.
	before := len(snap.Manifest.GetEntries())
	e.do("PATCH", "/-/api/v1/repos/acme/app", "appadmin", `{"visibility": "public"}`).decode(t, http.StatusOK, &repo)
	e.do("PATCH", "/-/api/v1/repos/acme/app", "appadmin", `{}`).decode(t, http.StatusOK, &repo)
	if snap, err = manifest.Read(t.Context(), e.s, id); err != nil || len(snap.Manifest.GetEntries()) != before || repo.Visibility != "public" {
		t.Errorf("no-op PATCH: %d entries, want %d, repository %v, %v", len(snap.Manifest.GetEntries()), before, &repo, err)
	}
}

// A two-field PATCH publishes the branch first. A failed visibility
// write must leave the new branch and the old visibility observable.
func TestUpdateRepoPartialFailure(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	pushBranch(t, e, id, "refs/heads/release/next")
	e.s.Add(fake.Rule{
		Op: fake.OpPut, Key: manifest.Key(id), Cond: fake.CondIfMatch,
		Skip: 1, Times: 1, Fault: fake.Fail(errors.New("store down")),
	})

	const path = "/-/api/v1/repos/acme/app"
	r := e.do("PATCH", path, "appadmin", `{"default_branch":"refs/heads/release/next","visibility":"public"}`)
	if r.status != http.StatusInternalServerError {
		t.Fatalf("PATCH status %d, want 500: %s", r.status, r.body)
	}
	var repo storageapiv1.Repository
	e.do("GET", path, "appadmin", "").decode(t, http.StatusOK, &repo)
	if repo.Id != id || repo.DefaultBranch != "refs/heads/release/next" || repo.Visibility != "private" {
		t.Fatalf("repository after failed PATCH = %v", &repo)
	}
}

// accountTokens is tokens with the account ID that authentication returns for
// each token.
type accountTokens struct {
	tokens
	accounts map[string]string
}

func (a accountTokens) Authenticate(r *http.Request) (authn.Principal, string, error) {
	p, _, err := a.tokens.Authenticate(r)
	if err != nil {
		return p, "", err
	}
	return p, a.accounts[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")], nil
}

// Every kind of check gets the account ID that authentication returned. The
// directory binds alice, so a lookup by subject would fill in the empty one.
func TestCheckedAccount(t *testing.T) {
	type check struct {
		accountID string
		res       authz.Resource
	}
	var mu sync.Mutex
	var checks []check
	record := authz.Func(func(_ context.Context, _ authn.Principal, accountID string, _ authz.Action, res authz.Resource) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		checks = append(checks, check{accountID, res})
		return true, nil
	})
	who := authn.Principal{Subject: alice}
	e := newEnvWith(t, record, func(c *storageapi.Config) {
		c.Authn = accountTokens{tokens{"checked": who, "unchecked": who}, map[string]string{"checked": aliceID}}
		c.Accounts = &directory{}
	})
	e.org("acme")
	app := authz.Resource{Org: "acme", Repo: "app", RepoID: e.repo("acme", "app", false)}
	for token, accountID := range map[string]string{"checked": aliceID, "unchecked": ""} {
		for _, tc := range []struct {
			method, path string
			want         []check
		}{
			{"GET", callerPath, []check{{accountID, authz.Resource{}}}},
			{"GET", "/-/api/v1/repos/acme/app", []check{{accountID, app}}},
			{"GET", "/-/api/v1/repos/acme/missing", []check{{accountID, authz.Resource{Org: "acme", Repo: "missing"}}}},
			{"GET", "/-/api/v1/orgs/acme/repos", []check{{accountID, app}}},
			{"GET", allReposPath, []check{{accountID, app}}},
			{"DELETE", keysPath + "/invalid", []check{{accountID, authz.Resource{}}, {accountID, authz.Resource{}}}},
		} {
			e.do(tc.method, tc.path, token, "")
			mu.Lock()
			if !slices.Equal(checks, tc.want) {
				t.Errorf("%s, %s %s: checked %+v, want %+v", token, tc.method, tc.path, checks, tc.want)
			}
			checks = nil
			mu.Unlock()
		}
	}
}

// Each repository change signs the account that authenticated the request, and
// no response shows it. The directory binds alice, so a lookup by subject would
// find an account for the unchecked token too.
func TestEntryAccount(t *testing.T) {
	admin := authn.Principal{Subject: alice, Scopes: []string{"acme/*:admin"}}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Authn = accountTokens{tokens{"checked": admin, "unchecked": admin}, map[string]string{"checked": aliceID}}
		c.Accounts = &directory{}
	})
	e.org("acme")
	for token, want := range map[string]string{"checked": aliceID, "unchecked": ""} {
		check := func(change string, r response, id string) {
			t.Helper()
			entry := lastEntry(t, e.s, id)
			if entry.GetActor() != alice || entry.GetActorAccountId() != want {
				t.Errorf("%s, %s: entry by %q with account %q, want %q", token, change, entry.GetActor(), entry.GetActorAccountId(), want)
			}
			wal := e.do("GET", "/-/api/v1/repos/acme/"+token+"/wal", token, "")
			if wal.status != http.StatusOK || bytes.Contains(wal.body, []byte(aliceID)) || bytes.Contains(r.body, []byte(aliceID)) {
				t.Errorf("%s, %s: status %d, or a response holds the account: %s, %s", token, change, wal.status, r.body, wal.body)
			}
		}
		var repo storageapiv1.Repository
		r := e.do("POST", "/-/api/v1/orgs/acme/repos", token, `{"name": "`+token+`"}`)
		r.decode(t, http.StatusCreated, &repo)
		check("create", r, repo.Id)

		pushBranch(t, e, repo.Id, "refs/heads/trunk")
		for _, body := range []string{`{"default_branch": "refs/heads/trunk"}`, `{"visibility": "public"}`} {
			r := e.do("PATCH", "/-/api/v1/repos/acme/"+token, token, body)
			r.decode(t, http.StatusOK, &repo)
			check(body, r, repo.Id)
		}
		check("ref policy", e.do("PUT", "/-/api/v1/repos/acme/"+token+"/ref-policy", token, policyBody("")), repo.Id)
	}
}

func TestUpdateRepoUnsetVisibility(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "app", false)
	var repo storageapiv1.Repository
	e.do("PATCH", "/-/api/v1/repos/acme/app", "appadmin", `{"visibility": "private"}`).decode(t, http.StatusOK, &repo)
	if repo.Visibility != "private" {
		t.Errorf("visibility = %q, want private", repo.Visibility)
	}
}

// pushBranch adds ref at a made-up commit to the manifest, as a push would.
func pushBranch(t *testing.T, e *env, repoID, ref string) {
	t.Helper()
	snap, err := manifest.Read(t.Context(), e.s, repoID)
	if err != nil {
		t.Fatal(err)
	}
	update := &margitv1.RefUpdate{Ref: []byte(ref), NewOid: strings.Repeat("a", 40)}
	if _, err := e.w.Push(t.Context(), wal.Actor{}, repoID, snap, []*margitv1.RefUpdate{update}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateRepoRefused(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	pushBranch(t, e, id, "refs/heads/trunk")
	e.repo("acme", "pub", true)
	for name, tc := range map[string]struct {
		path, token, body string
		want              int
	}{
		"anonymous":             {"/-/api/v1/repos/acme/app", "", `{"visibility": "public"}`, http.StatusUnauthorized},
		"anonymous on public":   {"/-/api/v1/repos/acme/pub", "", `{"visibility": "private"}`, http.StatusUnauthorized},
		"reader":                {"/-/api/v1/repos/acme/app", "appreader", `{"visibility": "public"}`, http.StatusForbidden},
		"host admin":            {"/-/api/v1/repos/acme/app", "admin", `{"visibility": "public"}`, http.StatusForbidden},
		"missing":               {"/-/api/v1/repos/acme/ghost", "acmeadmin", `{"visibility": "public"}`, http.StatusNotFound},
		"missing, not admin":    {"/-/api/v1/repos/acme/ghost", "appadmin", `{"visibility": "public"}`, http.StatusForbidden},
		"unknown visibility":    {"/-/api/v1/repos/acme/app", "appadmin", `{"visibility": "internal"}`, http.StatusUnprocessableEntity},
		"invalid branch":        {"/-/api/v1/repos/acme/app", "appadmin", `{"default_branch": "main"}`, http.StatusUnprocessableEntity},
		"branch not a ref":      {"/-/api/v1/repos/acme/app", "appadmin", `{"default_branch": "refs/heads/nope"}`, http.StatusUnprocessableEntity},
		"valid branch, bad vis": {"/-/api/v1/repos/acme/app", "appadmin", `{"default_branch": "refs/heads/trunk", "visibility": "publc"}`, http.StatusUnprocessableEntity},
		"bad branch, valid vis": {"/-/api/v1/repos/acme/app", "appadmin", `{"default_branch": "refs/heads/nope", "visibility": "public"}`, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			if r := e.do("PATCH", tc.path, tc.token, tc.body); r.status != tc.want {
				t.Fatalf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
		})
	}
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil || len(snap.Manifest.GetEntries()) != 2 || manifest.Public(snap.Manifest.GetVisibility()) || string(snap.Manifest.GetDefaultBranch()) != "refs/heads/main" {
		t.Errorf("a refused request changed acme/app: %v, %v", snap.Manifest, err)
	}
}

func TestUnknownOutcome(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "orgs/*/org", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "names/*/*", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	for _, tc := range []struct{ path, token, body string }{
		{"/-/api/v1/orgs", "admin", `{"name": "new"}`},
		{"/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name": "app"}`},
	} {
		if r := e.do("POST", tc.path, tc.token, tc.body); r.status != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503: %s", tc.path, r.status, r.body)
		}
	}
}

// list fetches path and returns the repository names and the Link header.
func (e *env) list(path, token string) ([]string, string) {
	e.t.Helper()
	var l storageapiv1.RepositoryList
	r := e.do("GET", path, token, "")
	r.decode(e.t, http.StatusOK, &l)
	if !strings.Contains(string(r.body), `"repositories"`) {
		e.t.Errorf("body %s has no repositories field", r.body)
	}
	out := make([]string, 0, len(l.Repositories))
	for _, repo := range l.Repositories {
		out = append(out, repo.Name)
	}
	return out, r.header.Get("Link")
}

func TestListRepos(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.org("other")
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		e.repo("acme", n, n == "b" || n == "d")
	}
	e.repo("other", "x", true)

	for _, tc := range []struct {
		name, path, token, wantLink string
		want                        []string
	}{
		{"reader sees all", "/-/api/v1/orgs/acme/repos", "reader", "", []string{"a", "b", "c", "d", "e"}},
		{"anonymous sees public", "/-/api/v1/orgs/acme/repos", "", "", []string{"b", "d"}},
		{"first page", "/-/api/v1/orgs/acme/repos?limit=2", "reader", "</-/api/v1/orgs/acme/repos?cursor=b&limit=2>; rel=\"next\"", []string{"a", "b"}},
		{"next page", "/-/api/v1/orgs/acme/repos?limit=2&cursor=b", "reader", "</-/api/v1/orgs/acme/repos?cursor=d&limit=2>; rel=\"next\"", []string{"c", "d"}},
		{"last page", "/-/api/v1/orgs/acme/repos?limit=2&cursor=d", "reader", "", []string{"e"}},
		// Only private repositories follow d, so no Link tells an anonymous
		// client that they exist.
		{"no link before unreadable", "/-/api/v1/orgs/acme/repos?limit=2", "", "", []string{"b", "d"}},
		{"anonymous page", "/-/api/v1/orgs/acme/repos?limit=1", "", "</-/api/v1/orgs/acme/repos?cursor=b&limit=1>; rel=\"next\"", []string{"b"}},
		{"missing organization", "/-/api/v1/orgs/ghost/repos", "reader", "", nil},
		{"other organization's reader", "/-/api/v1/orgs/acme/repos", "other", "", []string{"b", "d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, link := e.list(tc.path, tc.token)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") || link != tc.wantLink {
				t.Errorf("got %v, Link %q, want %v, %q", got, link, tc.want, tc.wantLink)
			}
		})
	}

	for _, limit := range []string{"", "0", "101", "x", "-1"} {
		if r := e.do("GET", "/-/api/v1/orgs/acme/repos?limit="+limit, "reader", ""); r.status != http.StatusUnprocessableEntity {
			t.Errorf("limit %s: status %d, want 422", limit, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/orgs/acme/repos", "nope", ""); r.status != http.StatusUnauthorized {
		t.Errorf("bad token: status %d, want 401", r.status)
	}

	// Listing enumerates names/<org>/ and nothing else, so it never lists
	// repos/. The first matching rule wins, and a zero Fault lets the call
	// through.
	e.s.Add(fake.Rule{Op: fake.OpList, Key: "names/*/"})
	e.s.Add(fake.Rule{Op: fake.OpList, Fault: fake.Fail(errors.New("listed outside names/<org>/"))})
	if got, _ := e.list("/-/api/v1/orgs/acme/repos", "reader"); strings.Join(got, ",") != "a,b,c,d,e" {
		t.Errorf("with only names/<org>/ listable: %v, want a to e", got)
	}
}

func TestListReposFailures(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	e.repo("acme", "priv", false)
	e.repo("acme", "pub", true)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errors.New("store down"))})

	// The failing repositories are checked as private, so an anonymous
	// client sees an empty list and a reader gets 500.
	if got, _ := e.list("/-/api/v1/orgs/acme/repos", ""); len(got) != 0 {
		t.Errorf("anonymous: %v, want none", got)
	}
	if r := e.do("GET", "/-/api/v1/orgs/acme/repos", "reader", ""); r.status != http.StatusInternalServerError {
		t.Errorf("reader: status %d, want 500", r.status)
	}

	broken := newEnv(t, authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return false, errors.New("no decision")
	}))
	broken.org("acme")
	broken.repo("acme", "pub", true)
	if r := broken.do("GET", "/-/api/v1/orgs/acme/repos", "", ""); r.status != http.StatusInternalServerError {
		t.Errorf("Check error: status %d, want 500", r.status)
	}

	listing := newEnv(t, builtin.New())
	listing.s.Add(fake.Rule{Op: fake.OpList, Fault: fake.Fail(errors.New("store down"))})
	if r := listing.do("GET", "/-/api/v1/orgs/acme/repos", "", ""); r.status != http.StatusInternalServerError {
		t.Errorf("List error: status %d, want 500", r.status)
	}
}

type authnFunc func(*http.Request) (authn.Principal, error)

func (f authnFunc) Authenticate(r *http.Request) (authn.Principal, string, error) {
	p, err := f(r)
	return p, "", err
}

// An authentication error other than ErrUnauthenticated, such as unreadable
// revocations, fails the request. Treating it as anonymous would serve
// public repositories to a revoked token.
func TestAuthenticateFails(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		want int
	}{
		"unauthenticated":        {fmt.Errorf("token expired: %w", authn.ErrUnauthenticated), http.StatusUnauthorized},
		"revocations unreadable": {errors.New("revocations unreadable"), http.StatusInternalServerError},
	} {
		e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
			c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) { return authn.Principal{}, tt.err })
		})
		e.org("acme")
		e.repo("acme", "pub", true)
		if r := e.do("GET", "/-/api/v1/repos/acme/pub", "", ""); r.status != tt.want {
			t.Errorf("%s: status %d, want %d", name, r.status, tt.want)
		}
	}
}

// No refusal or failure writes the request's credentials to the log.
func TestCredentialsNotLogged(t *testing.T) {
	const bearer, password, cookie = "bearer-secret-7f3a", "basic-secret-91c2", "cookie-secret-4e8d"
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice"}, nil
	})
	expired := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("token expired: %w", authn.ErrUnauthenticated)
	})
	broken := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, errors.New("revocations unreadable")
	})
	fails := authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return false, errors.New("openfga unreachable")
	})
	for _, tc := range []struct {
		name  string
		authn authn.Authenticator
		authz authz.Authorizer
		want  int
	}{
		{"credentials refused", expired, builtin.New(), http.StatusUnauthorized},
		{"authentication fails", broken, builtin.New(), http.StatusInternalServerError},
		{"check fails", alice, fails, http.StatusInternalServerError},
		{"denied", alice, authz.DenyAll, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			var bodies strings.Builder
			e := newEnvWith(t, tc.authz, func(c *storageapi.Config) {
				c.Authn = tc.authn
				c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
			})
			e.org("acme")
			e.repo("acme", "app", false)
			basic := base64.StdEncoding.EncodeToString([]byte("alice:" + password))
			for _, auth := range []string{"Bearer " + bearer, "Basic " + basic} {
				req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+"/-/api/v1/repos/acme/app", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", auth)
				req.Header.Set("Cookie", "margit_login="+cookie)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if res.StatusCode != tc.want {
					t.Fatalf("%s: status %d, want %d", auth, res.StatusCode, tc.want)
				}
				bodies.Write(b)
			}

			// A 500 is logged, so a test that sees no log line proves nothing.
			out := log.String()
			if tc.want == http.StatusInternalServerError && out == "" {
				t.Fatal("nothing logged")
			}
			out += bodies.String()
			for _, secret := range []string{bearer, password, cookie, basic} {
				if strings.Contains(out, secret) {
					t.Errorf("log holds %q:\n%s", secret, out)
				}
			}
		})
	}
}

// Refused tokens and denied requests are logged with the token's subject and ID
// and the route. A denied request also has the repository's ID if the name
// resolved, even if the manifest can't be read. Anonymous requests aren't
// logged.
func TestRefusalsLogged(t *testing.T) {
	alice := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "alice", TokenID: "T1"}, nil
	})
	revoked := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{}, fmt.Errorf("%w: %w", authn.ErrUnauthenticated, &authn.RefusedError{Subject: "alice", TokenID: "T1", Reason: "is revoked"})
	})
	for _, tc := range []struct {
		name       string
		authn      authn.Authenticator
		repo       string
		unreadable bool
		want       string
	}{
		{"anonymous", authn.Anonymous, "app", false, ""},
		{"revoked token", revoked, "app", false, `level=WARN msg="credentials refused" route="GET /-/api/v1/repos/{org}/{repo}" reason="is revoked" subject=alice token_id=T1`},
		{"denied", alice, "app", false, `level=WARN msg="request denied" route="GET /-/api/v1/repos/{org}/{repo}" repo=REPO_ID subject=alice token_id=T1`},
		{"denied, manifest unreadable", alice, "app", true, `level=WARN msg="request denied" route="GET /-/api/v1/repos/{org}/{repo}" repo=REPO_ID subject=alice token_id=T1`},
		{"denied, unknown name", alice, "ghost", false, `level=WARN msg="request denied" route="GET /-/api/v1/repos/{org}/{repo}" subject=alice token_id=T1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log lockedBuffer
			logger := slog.New(slog.NewTextHandler(&log, nil))
			e := newEnvWith(t, authz.DenyAll, func(c *storageapi.Config) {
				c.Authn = tc.authn
				c.Log = logger
			})
			e.org("acme")
			id := e.repo("acme", "app", false)
			if tc.unreadable {
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errors.New("store down"))})
			}
			e.do("GET", "/-/api/v1/repos/acme/"+tc.repo, "", "")
			got := log.String()
			want := strings.ReplaceAll(tc.want, "REPO_ID", id)
			if want == "" && got != "" || !strings.Contains(got, want) || strings.Count(got, "\n") != min(len(want), 1) {
				t.Errorf("log %q, want %q", got, want)
			}
		})
	}
}

// lockedBuffer is a log destination that the test reads while the handler
// writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// A repository whose manifest has a newer schema version isn't served
// (Spec 4 section 2.1).
func TestNewerManifestRefused(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", true)
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil {
		t.Fatal(err)
	}
	newer := proto.CloneOf(snap.Manifest)
	newer.SchemaVersion = manifest.AutomaticSchemaVersion + 1
	b, err := proto.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ method, path, token, body string }{
		{"GET", "/-/api/v1/repos/acme/app", "appreader", ""},
		{"GET", "/-/api/v1/repos/acme/app/refs", "appreader", ""},
		{"GET", "/-/api/v1/repos/acme/app/wal", "appreader", ""},
		{"PATCH", "/-/api/v1/repos/acme/app", "acmeadmin", `{"visibility": "private"}`},
	} {
		if got := e.do(r.method, r.path, r.token, r.body); got.status != http.StatusInternalServerError {
			t.Errorf("%s %s: status %d, want 500: %s", r.method, r.path, got.status, got.body)
		}
	}
}

// TestForgedManifest checks that the repository lookup doesn't authorize on
// a forged state: an anonymous read of a private repository forged public is
// asked to authenticate.
func TestForgedManifest(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", false)
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil {
		t.Fatal(err)
	}
	m := proto.CloneOf(snap.Manifest)
	m.WriterToken = []byte("forged")
	m.Visibility = margitv1.Visibility_VISIBILITY_PUBLIC
	b, err := manifest.Encode(id, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app", "", ""); r.status != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401: %s", r.status, r.body)
	}
}
