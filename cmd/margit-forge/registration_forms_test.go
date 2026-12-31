package main

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

type conflict struct{ error }

func (conflict) HTTPStatus() int { return http.StatusConflict }

// The page for a refusal depends on both the reason and the status.
func TestFormError(t *testing.T) {
	reasons := map[error]error{
		pulls.ErrNotPending:    webui.ErrNotPending,
		pulls.ErrOtherLogin:    webui.ErrOtherLogin,
		pulls.ErrUnregistrable: webui.ErrUnregistrable,
		pulls.ErrUnchanged:     webui.ErrUnchanged,
		pulls.ErrRebaseNeeded:  webui.ErrRebaseNeeded,
		pulls.ErrIntegrated:    webui.ErrIntegrated,
		pulls.ErrMerging:       webui.ErrMerging,
		pulls.ErrMerged:        webui.ErrMerged,
	}
	for from, to := range reasons {
		err := formError(fmt.Errorf("%w: %w", from, conflict{errors.New("refused")}))
		for _, reason := range reasons {
			if got := errors.Is(err, reason); got != (reason == to) { //nolint:errorlint // Both are values of the map.
				t.Errorf("%v: is %v: %v", from, reason, got)
			}
		}
		if e, ok := errors.AsType[conflict](err); !ok || e.HTTPStatus() != http.StatusConflict {
			t.Errorf("%v: the status is lost in %v", from, err)
		}
	}
	other := errors.New("other")
	if err := formError(other); err != other { //nolint:errorlint // It has to be the same value.
		t.Errorf("got %v, want the error as it is", err)
	}
	if err := formError(nil); err != nil {
		t.Errorf("got %v for no error", err)
	}
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)

// formIn returns the hidden fields of the form in body that posts to path, or nil.
func formIn(body, path string) url.Values {
	_, form, ok := strings.Cut(body, ` action="`+path+`" method="post">`)
	if !ok {
		return nil
	}
	form, _, _ = strings.Cut(form, "</form>")
	fields := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(form, -1) {
		fields.Set(m[1], m[2])
	}
	return fields
}

// sendForm posts form to path at base, as a page of the same site does. session can
// be nil.
func sendForm(t *testing.T, base, path string, session *http.Cookie, form url.Values) (status int, location, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if session != nil {
		req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
	}
	hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header.Get("Location"), string(b)
}

const (
	openPath    = "/acme/app/pulls"
	refreshPath = openPath + "/01JP0000000000000000000000/versions"
)

// The routes exist only with both flags. Nothing listens on the DSN's port, so with
// them a form gets as far as the first lookup of its key.
func TestServeRegistrationFormsWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+commentStorage(t, p).URL,
		"-database-dsn-file="+writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable"),
		"-reviewer-secret-file="+writeFile(t, keyText(4)))
	credential := "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5)+"\n")
	const forms = "-browser-pull-requests"
	for name, extra := range map[string][]string{
		"neither":         nil,
		"credential only": {credential},
		"forms only":      {forms},
	} {
		base, stop := startForge(t, append(slices.Clone(args), extra...))
		for _, path := range []string{openPath, refreshPath} {
			if status, _, body := sendForm(t, base, path, nil, nil); status != http.StatusMethodNotAllowed {
				t.Errorf("%s, %s: status %d, want 405:\n%s", name, path, status, body)
			}
		}
		stop()
	}

	base, stop := startForge(t, append(slices.Clone(args), credential, forms))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	for path, tt := range map[string]struct {
		action, pull, version string
		values                url.Values
		maybe                 string
	}{
		openPath: {
			"open", "", "",
			url.Values{"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/topic"}, "target_ref": {"refs/heads/main"}},
			"may have been opened",
		},
		refreshPath: {"refresh", "01JP0000000000000000000000", "01JR0000000000000000000000", nil, "may have been added"},
	} {
		if status, _, body := sendForm(t, base, path, session, nil); status != http.StatusBadRequest {
			t.Errorf("%s: empty form: status %d, want 400:\n%s", path, status, body)
		}

		// The page of a form can't be read without the database, so the first token is
		// a stale one, and the answer has the form with a new one.
		key := keyText(8)
		sum := sha512.Sum384([]byte(strings.Join([]string{key, testAccount, otherAccount, tt.action, tt.pull, tt.version}, "\x00")))
		form := url.Values{"csrf": {"stale"}, "idempotency_key": {key}, "context": {b64.EncodeToString(sum[:])}}
		if tt.version != "" {
			form.Set("version_id", tt.version)
		}
		maps.Copy(form, tt.values)
		status, _, body := sendForm(t, base, path, session, form)
		fresh := formIn(body, path)
		if status != http.StatusForbidden || fresh.Get("idempotency_key") != key {
			t.Fatalf("%s: stale token: status %d, want 403 and the form again:\n%s", path, status, body)
		}

		// pulls checks the fields before it uses the database.
		maps.Copy(fresh, tt.values)
		if tt.action == "open" {
			fresh.Set("target_ref", "refs/heads/topic")
			if status, _, body := sendForm(t, base, path, session, fresh); status != http.StatusUnprocessableEntity {
				t.Errorf("one branch: status %d, want 422:\n%s", status, body)
			}
			maps.Copy(fresh, tt.values)
		}
		status, _, body = sendForm(t, base, path, session, fresh)
		if status != http.StatusServiceUnavailable || !strings.Contains(body, tt.maybe) || formIn(body, path).Get("idempotency_key") != key {
			t.Errorf("%s: without the database: status %d, want 503 and the form again:\n%s", path, status, body)
		}
	}
	log := stop()
	wantCleanLog(t, log)
	for _, want := range []string{"open failed", "refresh failed"} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in the log:\n%s", want, log)
		}
	}
	if strings.Contains(log, "Add search") || strings.Contains(log, keyText(5)) {
		t.Errorf("the title or the credential is in the log:\n%s", log)
	}
}

// sessionRegisterStorage is storage for a repository with review enabled, where only
// a browser session registers.
type sessionRegisterStorage struct {
	t       *testing.T
	next    http.Handler
	subject string

	mu          sync.Mutex
	marker      any    // nil if review is off
	refuse      bool   // the next registration
	tip         string // of topic
	fastForward bool   // topic contains main
	committed   func() // runs once, after the next registration and before its answer
	sends       []string
	lookups     int
	registered  map[any]map[string]any // the first version, by pull request ID
	versions    map[string]any         // every version, by the path of its lookup
}

// newSessionRegisterStorage returns storage that registers for login-1 of p, with topic
// at commit 1.
func newSessionRegisterStorage(t *testing.T, p *fakeIdP) *sessionRegisterStorage {
	t.Helper()
	issuer := sha256.Sum256([]byte(p.URL))
	return &sessionRegisterStorage{
		t: t, next: commentStorage(t, p).Config.Handler, subject: fmt.Sprintf("oidc-%x:login-1", issuer[:16]),
		marker: "initial-" + testAccount, tip: strings.Repeat("1", 40), registered: map[any]map[string]any{},
		versions: map[string]any{},
	}
}

func (s *sessionRegisterStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const root = "/-/api/v1/repos/acme/app"
	s.mu.Lock()
	defer s.mu.Unlock()
	oid := func(digit string) string { return strings.Repeat(digit, 40) }
	route, registers := strings.CutPrefix(r.URL.Path, "/-/sessions/register-")
	switch {
	case registers:
		s.register(w, r, route)
	case r.URL.Path == root+"/refs":
		writeJSON(w, map[string]any{"refs": []any{
			map[string]any{"name": "refs/heads/main", "name_raw": []byte("refs/heads/main"), "oid": oid("2")},
			map[string]any{"name": "refs/heads/topic", "name_raw": []byte("refs/heads/topic"), "oid": s.tip},
		}})
	case r.URL.Path == root+"/compare" && r.URL.Query().Get("head") == "refs/heads/topic":
		mergeBase, behind := oid("3"), 1
		if s.fastForward {
			mergeBase, behind = oid("2"), 0
		}
		cmp := map[string]any{
			"base_oid": oid("2"), "head_oid": s.tip, "merge_base": mergeBase, "ahead_by": 1, "behind_by": behind,
			"commits": []any{map[string]any{"oid": s.tip}}, "files": []any{}, "truncated": false,
		}
		if r.URL.Query().Has("review") {
			cmp["review"] = map[string]any{"marker": s.marker}
		}
		writeJSON(w, cmp)
	case r.Method == http.MethodGet && s.versions[r.URL.Path] != nil:
		if r.Header.Get("Authorization") != "Bearer "+registerToken || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
			s.t.Errorf("%s got the wrong secrets", r.URL.Path)
		}
		s.lookups++
		writeJSON(w, s.versions[r.URL.Path])
	case strings.HasPrefix(r.URL.Path, root+"/review/"):
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	default:
		s.next.ServeHTTP(w, r)
	}
}

func (s *sessionRegisterStorage) register(w http.ResponseWriter, r *http.Request, route string) {
	if r.Header.Get("Authorization") != "Bearer "+keyText(1) || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
		s.t.Errorf("%s got the wrong secrets", r.URL.Path)
	}
	var reg map[string]any
	if err := json.UnmarshalRead(r.Body, &reg); err != nil {
		s.t.Error(err)
	}
	if reg["id"] != "01J00000000000000000000000" || reg["org"] != "acme" || reg["repo"] != "app" || reg["account_id"] != testAccount {
		s.t.Errorf("%s got the wrong session, repository or account", r.URL.Path)
	}
	for _, name := range []string{"id", "digest", "org", "repo", "account_id"} {
		delete(reg, name)
	}
	s.sends = append(s.sends, route)
	if s.refuse {
		s.refuse = false
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if err := json.MarshalWrite(w, map[string]string{"message": "sentinel", "request_id": otherAccount, "code": client.CodeRegistrationRefused}); err != nil {
			s.t.Error(err)
		}
		return
	}

	// The answer repeats every value of the request.
	id := reg["pull_request_id"]
	if route == "pull-request" {
		maps.Copy(reg, map[string]any{
			"opener_account_id": testAccount, "opener_subject": s.subject, "first_version_id": reg["version_id"],
			"source_ref": "refs/heads/topic", "target_ref": "refs/heads/main",
		})
		s.registered[id] = reg
	} else {
		for _, name := range []string{"opener_account_id", "opener_subject", "first_version_id", "source_ref", "source_ref_raw", "target_ref", "target_ref_raw"} {
			reg[name] = s.registered[id][name]
		}
	}
	maps.Copy(reg, map[string]any{"author_account_id": testAccount, "author_subject": s.subject})
	s.versions[fmt.Sprintf("/-/api/v1/repos/acme/app/review/pull-requests/%v/versions/%v", id, reg["version_id"])] = reg
	if s.committed != nil {
		s.committed()
		s.committed = nil
	}
	writeJSON(w, reg)
}

// change changes s between two requests.
func (s *sessionRegisterStorage) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *sessionRegisterStorage) wantLookups(name string, want int) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lookups != want {
		s.t.Errorf("%s: storage got %d lookups, want %d", name, s.lookups, want)
	}
	s.lookups = 0
}

func (s *sessionRegisterStorage) wantSends(name string, want ...string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.sends, want) {
		s.t.Errorf("%s: storage got the registrations %q, want %q", name, s.sends, want)
	}
	s.sends = nil
}

// TestServeRegistrationForms opens and refreshes with the forms of the pages.
func TestServeRegistrationForms(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	p := newIdP(t)
	storage := newSessionRegisterStorage(t, p)
	storage.refuse = true
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()

	// Requests go only to -storage-url, so a link target elsewhere gets no connection.
	public := httptest.NewUnstartedServer(http.NotFoundHandler())
	public.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			t.Error("a connection to -storage-public-url")
		}
	}
	public.StartTLS()
	defer public.Close()
	base, stop := startForge(t, append(flags(authArgs(t, p.URL)), "-storage-url="+srv.URL, "-storage-public-url="+public.URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-browser-pull-requests",
		"-forge-credential-file="+writeFile(t, "forge:"+keyText(5)+"\n")))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")

	fill := func(page, path string) url.Values {
		t.Helper()
		status, body := getPage(t, base, page, session)
		form := formIn(body, path)
		if status != http.StatusOK || form == nil {
			t.Fatalf("%s: status %d, want 200 and a form for %s:\n%s", page, status, path, body)
		}
		return form
	}
	fillOpen := func() url.Values {
		t.Helper()
		form := fill(openPath, openPath)
		maps.Copy(form, url.Values{
			"title": {"Add search"}, "description": {"Finds\r\nfiles."}, "source_ref": {"refs/heads/topic"}, "target_ref": {"refs/heads/main"},
		})
		return form
	}
	refused := func(name string, form url.Values, want int, text string) {
		t.Helper()
		status, _, body := sendForm(t, base, openPath, session, form)
		if status != want || !strings.Contains(body, text) || formIn(body, openPath) != nil {
			t.Errorf("%s: status %d, want %d, %q and no form:\n%s", name, status, want, text, body)
		}
		if _, body := getPage(t, base, openPath, session); !strings.Contains(body, "No pull requests found.") {
			t.Errorf("%s: the list has a pull request:\n%s", name, body)
		}
	}
	accepted := func(path string, form url.Values) (location string) {
		t.Helper()
		status, location, body := sendForm(t, base, path, session, form)
		if status != http.StatusSeeOther {
			t.Fatalf("%s: status %d, want 303:\n%s", path, status, body)
		}
		return location
	}
	wantVersion := func(id, tip string) {
		t.Helper()
		pr, err := pulls.Get(t.Context(), db, otherAccount, id)
		if err != nil || !pr.Registered || pr.Version.SourceOID != tip || pr.Description != "Finds\nfiles." || pr.Opener.AccountID != testAccount {
			t.Errorf("got %+v, %v, want a registered version at %s", pr, err, tip)
		}
	}
	wantLink := func(name, id string, linked bool) {
		t.Helper()
		pr, err := pulls.Get(t.Context(), db, otherAccount, id)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if linked {
			want = public.URL + "/-/review/approve?" + url.Values{
				"org": {"acme"}, "repo": {"app"}, "repository_id": {otherAccount}, "pull_request_id": {id}, "version_id": {pr.Version.ID},
			}.Encode()
		}
		if status, body := getPage(t, base, openPath+"/"+id, session); status != http.StatusOK || approvalLink(body) != want {
			t.Errorf("%s: status %d, link %q, want 200 and %q", name, status, approvalLink(body), want)
		}
	}

	refused("storage refuses", fillOpen(), http.StatusConflict, "Registration refused")
	storage.wantSends("storage refuses", "pull-request")
	marker := storage.marker
	storage.change(func() { storage.marker = nil })
	refused("review is off", fillOpen(), http.StatusUnprocessableEntity, "Can&#39;t open it here")
	storage.wantSends("review is off")
	storage.change(func() { storage.marker = marker })

	// The same form again gets the first result and registers nothing.
	form := fillOpen()
	pull := accepted(openPath, form)
	id, ok := strings.CutPrefix(pull, openPath+"/")
	if again := accepted(openPath, form); !ok || again != pull {
		t.Fatalf("Location %q and then %q, want one pull request", pull, again)
	}
	storage.wantSends("open", "pull-request")
	wantVersion(id, strings.Repeat("1", 40))
	wantLink("opened", id, true)

	recorded, moved := strings.Repeat("1", 40), strings.Repeat("4", 40)
	storage.change(func() { storage.tip = moved })
	wantLink("outdated", id, false)
	form = fill(pull, pull+"/versions")

	// The branch moves back after the page was made, which leaves the key unused.
	storage.change(func() { storage.tip = recorded })
	status, _, body := sendForm(t, base, pull+"/versions", session, form)
	if status != http.StatusUnprocessableEntity || !strings.Contains(body, "Nothing to refresh") || formIn(body, pull+"/versions") != nil {
		t.Errorf("unchanged: status %d, want 422, the reason and no form:\n%s", status, body)
	}
	storage.wantSends("unchanged")
	wantVersion(id, recorded)

	// A merge is reserved after storage registers the version and before the forge
	// publishes it. The page keeps the key, which finishes the registration after a
	// cancellation.
	setState := func(state string) {
		if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET state = $1 WHERE id = $2`, state, id); err != nil {
			t.Errorf("set the state %s: %v", state, err)
		}
	}
	storage.change(func() {
		storage.tip = moved
		storage.committed = func() { setState("merging") }
	})
	for _, name := range []string{"merge during the refresh", "merge still pending"} {
		status, _, body := sendForm(t, base, pull+"/versions", session, form)
		again := formIn(body, pull+"/versions")
		if status != http.StatusConflict || !strings.Contains(body, "Merge pending") || again.Get("idempotency_key") != form.Get("idempotency_key") {
			t.Fatalf("%s: status %d, want 409, the reason and the same key:\n%s", name, status, body)
		}
		form = again
	}
	storage.wantSends("pending merge", "version")
	storage.wantLookups("pending merge", 0)
	wantVersion(id, recorded)

	setState("open")
	for range 2 {
		if location := accepted(pull+"/versions", form); location != pull {
			t.Errorf("refresh: Location %q, want %q", location, pull)
		}
	}
	storage.wantSends("canceled merge")
	storage.wantLookups("canceled merge", 1)
	wantVersion(id, moved)
	wantLink("refreshed", id, true)
	accepted(pull+"/close", fill(pull, pull+"/close"))
	wantLink("closed", id, false)

	log := stop()
	wantCleanLog(t, log)
	for _, s := range []string{"Add search", "Finds", keyText(1), keyText(5)} {
		if strings.Contains(log, s) {
			t.Errorf("%q in the log:\n%s", s, log)
		}
	}
}
