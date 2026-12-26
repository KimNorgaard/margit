package oidc

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/requestid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	sessionULID  = "01JF0000000000000000000000"
	repoULID     = "01JF0000000000000000000001"
	sessionNonce = "n1"

	accountULID = "01JF0000000000000000000002"
	activeRoute = "/-/sessions/active-accounts"

	openRoute    = "/-/sessions/register-pull-request"
	versionRoute = "/-/sessions/register-version"
)

var sessionRoutes = []string{"/-/sessions", "/-/sessions/token", "/-/sessions/end", "/-/sessions/write-access", activeRoute, openRoute, versionRoute}

// b64 returns 32 bytes of c as the wire encodes a secret or a digest.
func b64(c byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{c}, 32))
}

// sessionsEnv serves the session endpoints over a store that records what it
// is asked and answers with err.
type sessionsEnv struct {
	is      *issuer
	handler http.Handler
	log     bytes.Buffer
	err     error
	// provider is the handler's, so a test can set its account policy.
	provider *Provider

	calls   int
	subject string
	scopes  []string
	write   bool
	id      string
	repo    string
	digest  []byte

	// asked are the account IDs of the last request, and active are those that the
	// store calls active.
	asked, active []string

	// registered is the last registration.
	registered SessionRegistration
}

func newSessions(t *testing.T, secrets ...string) *sessionsEnv {
	t.Helper()
	e := &sessionsEnv{is: newIssuer(t)}
	e.provider = e.is.provider(t, e.is.config(t))
	cfg := SessionsConfig{
		Provider: e.provider,
		ClientID: "forge",
		Create: func(_ context.Context, subject string, scopes []string, write bool, digest []byte) (string, time.Time, error) {
			e.calls++
			e.subject, e.scopes, e.write, e.digest = subject, scopes, write, digest
			return sessionULID, now.Add(8 * time.Hour), e.err
		},
		Exchange: func(_ context.Context, id string, digest []byte) (string, error) {
			e.calls++
			e.id, e.digest = id, digest
			return "mgt_short", e.err
		},
		End: func(_ context.Context, id string, digest []byte) error {
			e.calls++
			e.id, e.digest = id, digest
			return e.err
		},
		WriteAccess: func(_ context.Context, id string, digest []byte, org, repo string) (string, error) {
			e.calls++
			e.id, e.digest, e.repo = id, digest, org+"/"+repo
			return repoULID, e.err
		},
		ReviewerSecrets: [][]byte{bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 32)},
		ActiveAccounts: func(_ context.Context, id string, digest []byte, org, repo string, accountIDs []string) (string, []string, error) {
			e.calls++
			e.id, e.digest, e.repo, e.asked = id, digest, org+"/"+repo, accountIDs
			return repoULID, e.active, e.err
		},
		Register: func(w http.ResponseWriter, _ *http.Request, req SessionRegistration) error {
			e.calls++
			e.registered = req
			if e.err == nil {
				writeJSON(w, http.StatusOK, map[string]string{"version_id": req.Values.VersionId})
			}
			return e.err
		},
		Log: slog.New(slog.NewTextHandler(&e.log, nil)),
	}
	for _, s := range secrets {
		b, err := ParseSessionSecret(s)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Secrets = append(cfg.Secrets, b)
	}
	e.handler = requestid.Middleware(NewSessionsHandler(cfg))
	return e
}

// idToken returns an ID token for the forge, with set's claims replaced, or
// removed where the value is nil.
func (e *sessionsEnv) idToken(t *testing.T, set map[string]any) string {
	t.Helper()
	c := e.is.claimsFor()
	c["aud"], c["nonce"] = "forge", sessionNonce
	for k, v := range set {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return sign(t, keys[0], "", c)
}

// body returns a valid request body for route.
func (e *sessionsEnv) body(t *testing.T, route string) string {
	t.Helper()
	if route == sessionsPath {
		return createBody(e.idToken(t, nil), sessionNonce, b64(9))
	}
	if route == "/-/sessions/write-access" {
		return writeAccessBody(sessionULID, b64(9), "acme", "app")
	}
	if route == activeRoute {
		return activeBody(accountULID)
	}
	if route == openRoute {
		return openBody
	}
	if route == versionRoute {
		return versionBody
	}
	return `{"id":"` + sessionULID + `","digest":"` + b64(9) + `"}`
}

// versionBody and openBody are valid bodies for the routes that register.
var (
	versionBody = `{"account_id":"` + accountULID + `","repository_id":"` + repoULID + `","marker":"initial-` + repoULID + `","pull_request_id":"` + pullULID + `","version_id":"` + versionULID +
		`","source_oid":"s","target_oid":"t","merge_base":"b",` + writeAccessBody(sessionULID, b64(9), "acme", "app")[1:]
	openBody = `{"source_ref_raw":"cmVmcy9oZWFkcy9kZXY=","target_ref_raw":"cmVmcy9oZWFkcy9tYWlu",` + versionBody[1:]
)

const (
	pullULID    = "01JF0000000000000000000003"
	versionULID = "01JF0000000000000000000004"
)

func writeAccessBody(id, digest, org, repo string) string {
	return fmt.Sprintf(`{"id":%q,"digest":%q,"org":%q,"repo":%q}`, id, digest, org, repo)
}

// activeBody returns a valid body for the active accounts route, except for ids.
func activeBody(ids ...string) string {
	list, err := json.Marshal(append([]string{}, ids...))
	if err != nil {
		panic(err)
	}
	return `{"account_ids":` + string(list) + `,` + writeAccessBody(sessionULID, b64(9), "acme", "app")[1:]
}

// accountULIDs returns n account IDs.
func accountULIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("01JF%022d", i)
	}
	return ids
}

func createBody(idToken, nonce, digest string) string {
	return fmt.Sprintf(`{"id_token":%q,"nonce":%q,"digest":%q}`, idToken, nonce, digest)
}

func (e *sessionsEnv) do(t *testing.T, method, target, body string, h http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	r.Header = h
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(deadlineRecorder{w}, r)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: Cache-Control %q", method, target, w.Header().Get("Cache-Control"))
	}
	return w
}

func (e *sessionsEnv) post(t *testing.T, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, target, body, forgeHeader("Bearer "+b64(1)))
}

// forgeHeader returns the headers of a forge with a valid reviewer secret, which
// only the active accounts route reads.
func forgeHeader(authorization ...string) http.Header {
	h := http.Header{"Content-Type": {"application/json"}, reviewerClientHeader: {b64(7)}}
	if len(authorization) > 0 {
		h["Authorization"] = authorization
	}
	return h
}

// refused checks a Storage API error body that holds no reason.
func refused(t *testing.T, name string, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Errorf("%s: body %q: %v", name, w.Body, err)
	}
	if w.Code != status || got["message"] == "" || got["request_id"] == "" || len(got) != 2 {
		t.Errorf("%s: %d %s, want %d with a message and a request ID", name, w.Code, w.Body, status)
	}
	if (w.Header().Get("WWW-Authenticate") != "") != (status == http.StatusUnauthorized) {
		t.Errorf("%s: %d with WWW-Authenticate %q", name, w.Code, w.Header().Get("WWW-Authenticate"))
	}
}

func TestSessionCreate(t *testing.T) {
	e := newSessions(t, b64(1))
	raw := e.idToken(t, nil)
	w := e.post(t, sessionsPath, createBody(raw, sessionNonce, b64(9)))
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(got) != 2 || got["id"] != sessionULID || got["expires_at"] != now.Add(8*time.Hour).UTC().Format(time.RFC3339) {
		t.Errorf("%d %s", w.Code, w.Body)
	}

	// Create reduces the scopes to read.
	if e.subject != e.is.alice() || !slices.Equal(e.scopes, []string{"acme/*:write", "acme/app:read"}) || !bytes.Equal(e.digest, bytes.Repeat([]byte{9}, 32)) {
		t.Errorf("created for %q with scopes %v and digest %x", e.subject, e.scopes, e.digest)
	}
	for name, s := range map[string]string{"ID token": raw, "digest": b64(9), "secret": b64(1), "email": "alice@example.com"} {
		if strings.Contains(e.log.String(), s) {
			t.Errorf("the log holds the %s: %s", name, e.log.String())
		}
	}
}

func TestSessionTokenAndEnd(t *testing.T) {
	e := newSessions(t, b64(1))
	w := e.post(t, "/-/sessions/token", e.body(t, "/-/sessions/token"))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"token":"mgt_short"}` {
		t.Errorf("token: %d %s", w.Code, w.Body)
	}
	if e.id != sessionULID || !bytes.Equal(e.digest, bytes.Repeat([]byte{9}, 32)) {
		t.Errorf("token for %q, digest %x", e.id, e.digest)
	}
	if strings.Contains(e.log.String(), "mgt_") {
		t.Errorf("the log holds the token: %s", e.log.String())
	}

	e.id, e.digest = "", nil
	w = e.post(t, "/-/sessions/end", e.body(t, "/-/sessions/end"))
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Errorf("end: %d %q", w.Code, w.Body)
	}
	if e.id != sessionULID || !bytes.Equal(e.digest, bytes.Repeat([]byte{9}, 32)) {
		t.Errorf("ended %q, digest %x", e.id, e.digest)
	}
}

// Only a create that asks for write gets it.
func TestSessionCreateWrite(t *testing.T) {
	for member, want := range map[string]bool{``: false, `"write":false,`: false, `"write":true,`: true} {
		e := newSessions(t, b64(1))
		w := e.post(t, sessionsPath, "{"+member+e.body(t, sessionsPath)[1:])
		if w.Code != http.StatusOK || e.calls != 1 || e.write != want {
			t.Errorf("%q: %d %s, write %v, want %v", member, w.Code, w.Body, e.write, want)
		}
	}
}

func TestSessionWriteAccess(t *testing.T) {
	const route = "/-/sessions/write-access"
	e := newSessions(t, b64(1))
	w := e.post(t, route, e.body(t, route))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"repository_id":"`+repoULID+`"}` {
		t.Errorf("%d %s, want only the repository ID", w.Code, w.Body)
	}
	if e.id != sessionULID || !bytes.Equal(e.digest, bytes.Repeat([]byte{9}, 32)) || e.repo != "acme/app" {
		t.Errorf("asked for %q, digest %x, repository %q", e.id, e.digest, e.repo)
	}

	// The forge tells a denial from a refused secret by the code, and a missing
	// repository from a pod without the route by the message.
	e.err = fmt.Errorf("%w: detail", ErrWriteDenied)
	w = e.post(t, route, e.body(t, route))
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusForbidden || got["code"] != "write_denied" || got["message"] != "write denied" || got["request_id"] == "" || len(got) != 3 {
		t.Errorf("denied: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(e.log.String(), "status=403") || !strings.Contains(e.log.String(), "detail") {
		t.Errorf("denied: log %s, want the status and the reason", e.log.String())
	}

	e.err = ErrNoRepository
	w = e.post(t, route, e.body(t, route))
	refused(t, "no repository", w, http.StatusNotFound)
	if !strings.Contains(w.Body.String(), `"repository not found"`) {
		t.Errorf("no repository: %s", w.Body)
	}
	if strings.Contains(e.log.String(), b64(9)) {
		t.Error("the log holds the digest")
	}
}

// The answer has the active ones among the accounts asked about, in the order of
// the request, and nothing about the others.
func TestSessionActiveAccounts(t *testing.T) {
	ids := accountULIDs(maxAccountIDs)
	for name, tc := range map[string]struct {
		asked, active, want []string
	}{
		"some active":     {ids[:3], []string{ids[2], ids[0]}, []string{ids[0], ids[2]}},
		"none active":     {ids[:3], nil, []string{}},
		"unasked account": {ids[:1], ids[:2], ids[:1]},
		"no accounts":     {nil, ids[:2], []string{}},
		"100 accounts":    {ids, ids, ids},
	} {
		e := newSessions(t, b64(1))
		e.active = tc.active
		w := e.post(t, activeRoute, activeBody(tc.asked...))
		want, err := json.Marshal(map[string]any{"repository_id": repoULID, "account_ids": tc.want})
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != string(want) {
			t.Errorf("%s: %d %s, want %s", name, w.Code, w.Body, want)
		}
		if e.id != sessionULID || !bytes.Equal(e.digest, bytes.Repeat([]byte{9}, 32)) || e.repo != "acme/app" || !slices.Equal(e.asked, tc.asked) {
			t.Errorf("%s: asked for %q, digest %x, repository %q, accounts %v", name, e.id, e.digest, e.repo, e.asked)
		}
	}

	// The refusals are those of the write access route, also when the store gives
	// a list with the error.
	for err, want := range map[error]struct {
		status  int
		message string
	}{
		fmt.Errorf("%w: detail", ErrWriteDenied): {http.StatusForbidden, "write denied"},
		ErrNoRepository:                          {http.StatusNotFound, "repository not found"},
		errors.New("directory: detail"):          {http.StatusServiceUnavailable, "temporarily unavailable"},
	} {
		e := newSessions(t, b64(1))
		e.active, e.err = ids[:1], err
		got, access := e.post(t, activeRoute, activeBody(ids[0])), e.post(t, "/-/sessions/write-access", e.body(t, "/-/sessions/write-access"))
		var a, b map[string]string
		if err := errors.Join(json.Unmarshal(got.Body.Bytes(), &a), json.Unmarshal(access.Body.Bytes(), &b)); err != nil {
			t.Fatal(err)
		}
		delete(a, "request_id")
		delete(b, "request_id")
		if got.Code != want.status || access.Code != want.status || a["message"] != want.message || !maps.Equal(a, b) {
			t.Errorf("%v: %d %v, want %d %q as from the write access route, %v", err, got.Code, a, want.status, want.message, b)
		}
	}
}

// The routes pass on every value of the request, and only the answer or the error of
// Register.
func TestSessionRegister(t *testing.T) {
	want := SessionRegistration{
		ID: sessionULID, Digest: bytes.Repeat([]byte{9}, 32), Org: "acme", Repo: "app", AccountID: accountULID,
		Values: storageapiv1.RegisterPullRequestRequest{
			RepositoryId: repoULID, Marker: "initial-" + repoULID, PullRequestId: pullULID, VersionId: versionULID,
			SourceOid: "s", TargetOid: "t", MergeBase: "b",
		},
	}
	later := want
	later.Later = true
	want.Values.SourceRefRaw, want.Values.TargetRefRaw = []byte("refs/heads/dev"), []byte("refs/heads/main")
	for route, want := range map[string]SessionRegistration{openRoute: want, versionRoute: later} {
		e := newSessions(t, b64(1))
		w := e.post(t, route, e.body(t, route))
		if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"version_id":"`+versionULID+`"}` || !reflect.DeepEqual(e.registered, want) {
			t.Errorf("%s: %d %s for %+v, want %+v", route, w.Code, w.Body, e.registered, want)
		}
		for err, status := range map[error]int{ErrWriteDenied: http.StatusForbidden, ErrNoRepository: http.StatusNotFound} {
			e.err = err
			w := e.post(t, route, e.body(t, route))
			access := e.post(t, "/-/sessions/write-access", e.body(t, "/-/sessions/write-access"))
			var got, same map[string]string
			if err := errors.Join(json.Unmarshal(w.Body.Bytes(), &got), json.Unmarshal(access.Body.Bytes(), &same)); err != nil {
				t.Fatal(err)
			}
			delete(got, "request_id")
			delete(same, "request_id")
			if w.Code != status || access.Code != status || !maps.Equal(got, same) {
				t.Errorf("%s: %v: %d %v, want %d %v as from the write access route", route, err, w.Code, got, status, same)
			}
		}
		if strings.Contains(e.log.String(), b64(9)) {
			t.Errorf("%s: the log holds the digest", route)
		}
	}
}

// The active accounts route needs both secrets, and checks them before it looks
// at the query, the content type or the body.
func TestSessionReviewerSecret(t *testing.T) {
	e := newSessions(t, b64(1))
	send := func(e *sessionsEnv, authorization, target, body string, reviewer ...string) *httptest.ResponseRecorder {
		h := forgeHeader("Bearer " + authorization)
		delete(h, reviewerClientHeader)
		if len(reviewer) > 0 {
			h[reviewerClientHeader] = reviewer
		}
		if body == "" {
			h.Del("Content-Type")
		}
		return e.do(t, http.MethodPost, target, body, h)
	}
	check := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusForbidden || got["code"] != "invalid_reviewer_client" || got["message"] != "invalid client credentials" || got["request_id"] == "" || len(got) != 3 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	for name, reviewer := range map[string][]string{
		"missing":         nil,
		"empty":           {""},
		"wrong":           {b64(3)},
		"session secret":  {b64(1)},
		"with a scheme":   {"Bearer " + b64(7)},
		"padded":          {b64(7) + "="},
		"not canonical":   {b64(7)[:42] + "d"},
		"repeated header": {b64(7), b64(7)},
	} {
		check(name, send(e, b64(1), activeRoute, activeBody(accountULID), reviewer...))
		check(name+", bad request", send(e, b64(1), activeRoute+"?x=1", "", reviewer...))
	}

	// A wrong session secret has no code, whatever the reviewer secret is.
	refused(t, "swapped", send(e, b64(7), activeRoute, activeBody(accountULID), b64(1)), http.StatusForbidden)
	refused(t, "reviewer secret twice", send(e, b64(7), activeRoute, activeBody(accountULID), b64(7)), http.StatusForbidden)
	refused(t, "both wrong", send(e, b64(3), activeRoute, activeBody(accountULID), b64(3)), http.StatusForbidden)
	if e.calls != 0 {
		t.Errorf("%d calls from refused requests", e.calls)
	}
	for _, s := range []string{b64(1), b64(3), b64(7), b64(9)} {
		if strings.Contains(e.log.String(), s) {
			t.Errorf("the log holds a credential: %s", e.log.String())
		}
	}

	// Both reviewer secrets work while they rotate, and no other route needs one.
	for _, c := range []byte{7, 8} {
		if w := send(e, b64(1), activeRoute, activeBody(accountULID), b64(c)); w.Code != http.StatusOK {
			t.Errorf("secret %d: %d %s", c, w.Code, w.Body)
		}
	}
	if w := send(e, b64(1), "/-/sessions/write-access", e.body(t, "/-/sessions/write-access")); w.Code != http.StatusOK {
		t.Errorf("write access without a reviewer secret: %d %s", w.Code, w.Body)
	}
}

// Every route refuses a caller without the forge's secret before it looks at
// the body.
func TestSessionAuthentication(t *testing.T) {
	e := newSessions(t, b64(1), b64(2))
	raw := base64.StdEncoding.EncodeToString([]byte("forge:" + b64(1)))
	for _, route := range sessionRoutes {
		for name, auth := range map[string][]string{
			"none":            nil,
			"empty":           {""},
			"no secret":       {"Bearer "},
			"scheme only":     {"Bearer"},
			"secret only":     {b64(1)},
			"other secret":    {"Bearer " + b64(3)},
			"padded":          {"Bearer " + b64(1) + "="},
			"truncated":       {"Bearer " + b64(1)[:42]},
			"not canonical":   {"Bearer " + b64(1)[:42] + "F"},
			"extra space":     {"Bearer  " + b64(1)},
			"trailing space":  {"Bearer " + b64(1) + " "},
			"access token":    {"Bearer mgt_" + b64(1)},
			"Basic":           {"Basic " + raw},
			"repeated header": {"Bearer " + b64(1), "Bearer " + b64(1)},
			"oversized":       {"Bearer " + strings.Repeat("A", 1<<20)},
		} {
			refused(t, route+" "+name, e.do(t, http.MethodPost, route, e.body(t, route), forgeHeader(auth...)), http.StatusForbidden)
			refused(t, route+" "+name+", bad body", e.do(t, http.MethodPost, route, "{", forgeHeader(auth...)), http.StatusForbidden)
		}
	}
	if e.calls != 0 {
		t.Errorf("%d calls from unauthenticated requests", e.calls)
	}
	if strings.Contains(e.log.String(), b64(1)) {
		t.Error("the log holds the secret")
	}

	// Both secrets work while the forge's secret rotates.
	for _, auth := range []string{"Bearer " + b64(1), "Bearer " + b64(2), "bearer " + b64(1)} {
		for _, route := range sessionRoutes {
			if w := e.do(t, http.MethodPost, route, e.body(t, route), forgeHeader(auth)); w.Code >= 300 {
				t.Errorf("%s: %d %s", route, w.Code, w.Body)
			}
		}
	}

	// A handler without secrets lets no one in.
	none := newSessions(t)
	refused(t, "no secrets", none.post(t, "/-/sessions/end", none.body(t, "/-/sessions/end")), http.StatusForbidden)
}

func TestSessionMalformed(t *testing.T) {
	e := newSessions(t, b64(1))
	good := e.idToken(t, nil)
	const access = "/-/sessions/write-access"
	active := writeAccessBody(sessionULID, b64(9), "acme", "app")
	session := func(id, digest string) string { return fmt.Sprintf(`{"id":%q,"digest":%q}`, id, digest) }
	for name, tc := range map[string]struct{ target, body string }{
		"create query string":     {sessionsPath + "?x=1", createBody(good, sessionNonce, b64(9))},
		"create without nonce":    {sessionsPath, createBody(good, "", b64(9))},
		"create without ID token": {sessionsPath, createBody("", sessionNonce, b64(9))},
		"create without digest":   {sessionsPath, createBody(good, sessionNonce, "")},
		"create short digest":     {sessionsPath, createBody(good, sessionNonce, b64(9)[:42])},
		"create padded digest":    {sessionsPath, createBody(good, sessionNonce, b64(9)+"=")},
		"create unknown member":   {sessionsPath, `{"scope":"x",` + createBody(good, sessionNonce, b64(9))[1:]},
		"create repeated member":  {sessionsPath, `{"nonce":"n0",` + createBody(good, sessionNonce, b64(9))[1:]},
		"create null":             {sessionsPath, "null"},
		"create oversized":        {sessionsPath, createBody(good+strings.Repeat("a", maxForm), sessionNonce, b64(9))},
		"token empty body":        {"/-/sessions/token", ""},
		"token array":             {"/-/sessions/token", "[]"},
		"token trailing data":     {"/-/sessions/token", session(sessionULID, b64(9)) + "{}"},
		"token without ID":        {"/-/sessions/token", session("", b64(9))},
		"token ID as path":        {"/-/sessions/token", session("../../auth/revocations", b64(9))},
		"token lowercase ID":      {"/-/sessions/token", session(strings.ToLower(sessionULID), b64(9))},
		"token number as ID":      {"/-/sessions/token", `{"id":1,"digest":"` + b64(9) + `"}`},
		"token query string":      {"/-/sessions/token?id=x", session(sessionULID, b64(9))},
		"end bad digest":          {"/-/sessions/end", session(sessionULID, "!"+b64(9)[1:])},
		"end bad ID":              {"/-/sessions/end", session("x", b64(9))},
		"create write as text":    {sessionsPath, `{"write":"true",` + createBody(good, sessionNonce, b64(9))[1:]},
		"create write null":       {sessionsPath, `{"write":null,` + createBody(good, sessionNonce, b64(9))[1:]},
		"create write as number":  {sessionsPath, `{"write":1,` + createBody(good, sessionNonce, b64(9))[1:]},
		"access null repo":        {access, `{"repo":null,"org":"acme",` + session(sessionULID, b64(9))[1:]},
		"access without repo":     {access, session(sessionULID, b64(9))},
		"access bad org":          {access, writeAccessBody(sessionULID, b64(9), "../acme", "app")},
		"access bad repo":         {access, writeAccessBody(sessionULID, b64(9), "acme", "app.git")},
		"access bad ID":           {access, writeAccessBody("x", b64(9), "acme", "app")},
		"access bad digest":       {access, writeAccessBody(sessionULID, "", "acme", "app")},
		"active null accounts":    {activeRoute, `{"account_ids":null,` + active[1:]},
		"active without accounts": {activeRoute, active},
		"active text accounts":    {activeRoute, `{"account_ids":"` + accountULID + `",` + active[1:]},
		"active null account":     {activeRoute, `{"account_ids":[null],` + active[1:]},
		"active bad account":      {activeRoute, activeBody("x")},
		"active lowercase":        {activeRoute, activeBody(strings.ToLower(accountULID))},
		"active repeated account": {activeRoute, activeBody(accountULID, sessionULID, accountULID)},
		"active 101 accounts":     {activeRoute, activeBody(accountULIDs(maxAccountIDs + 1)...)},
		"active repeated list":    {activeRoute, `{"account_ids":[],` + activeBody()[1:]},
		"active unknown member":   {activeRoute, `{"subject":"x",` + activeBody()[1:]},
		"active query string":     {activeRoute + "?x=1", activeBody()},
		"active bad session":      {activeRoute, `{"account_ids":[],` + writeAccessBody("x", b64(9), "acme", "app")[1:]},
		"active bad digest":       {activeRoute, `{"account_ids":[],` + writeAccessBody(sessionULID, "", "acme", "app")[1:]},
		"active bad repo":         {activeRoute, `{"account_ids":[],` + writeAccessBody(sessionULID, b64(9), "acme", "app.git")[1:]},
		"access with write":       {access, `{"write":true,` + writeAccessBody(sessionULID, b64(9), "acme", "app")[1:]},
	} {
		refused(t, name, e.post(t, tc.target, tc.body), http.StatusBadRequest)
	}
	for route, body := range map[string]string{openRoute: openBody, versionRoute: versionBody} {
		for name, bad := range map[string]string{
			"unknown member":      `{"author_account_id":"` + accountULID + `",` + body[1:],
			"repeated member":     `{"version_id":"` + versionULID + `",` + body[1:],
			"without account":     strings.Replace(body, `"account_id":"`+accountULID+`",`, "", 1),
			"null account":        strings.Replace(body, `"`+accountULID+`"`, "null", 1),
			"bad repository":      strings.Replace(body, repoULID, "x", 1),
			"bad pull request":    strings.Replace(body, pullULID, "x", 1),
			"bad version":         strings.Replace(body, versionULID, strings.ToLower(versionULID), 1),
			"empty marker":        strings.Replace(body, "initial-"+repoULID, "", 1),
			"bad session":         strings.Replace(body, sessionULID, "x", 1),
			"bad digest":          strings.Replace(body, b64(9), "", 1),
			"bad repository name": strings.Replace(body, `"app"`, `"app.git"`, 1),
			"oversized":           strings.Replace(body, "initial-"+repoULID, strings.Repeat("m", maxForm), 1),
		} {
			refused(t, route+" "+name, e.post(t, route, bad), http.StatusBadRequest)
		}
		refused(t, route+" query string", e.post(t, route+"?x=1", body), http.StatusBadRequest)
	}
	refused(t, "version with refs", e.post(t, versionRoute, openBody), http.StatusBadRequest)
	refused(t, "ref not base64", e.post(t, openRoute, strings.Replace(openBody, "cmVmcy9oZWFkcy9kZXY=", "refs/heads/dev", 1)), http.StatusBadRequest)
	for _, ct := range []string{"", "text/plain", urlencoded} {
		h := forgeHeader("Bearer " + b64(1))
		h.Set("Content-Type", ct)
		for _, route := range sessionRoutes {
			refused(t, route+" content type "+ct, e.do(t, http.MethodPost, route, e.body(t, route), h), http.StatusBadRequest)
		}
	}
	if e.calls != 0 {
		t.Errorf("%d calls from malformed requests", e.calls)
	}
	if strings.Contains(e.log.String(), good) || strings.Contains(e.log.String(), b64(9)) {
		t.Error("the log holds an ID token or a digest")
	}
}

// Only a fresh ID token for the forge with the login's nonce starts a session.
func TestSessionIDToken(t *testing.T) {
	e := newSessions(t, b64(1))
	for name, raw := range map[string]string{
		"CLI audience":     e.idToken(t, map[string]any{"aud": "cli"}),
		"browser audience": e.idToken(t, map[string]any{"aud": "web"}),
		"two audiences":    e.idToken(t, map[string]any{"aud": []string{"forge", "cli"}}),
		"other azp":        e.idToken(t, map[string]any{"azp": "cli"}),
		"other nonce":      e.idToken(t, map[string]any{"nonce": "n2"}),
		"no nonce":         e.idToken(t, map[string]any{"nonce": nil}),
		"other issuer":     e.idToken(t, map[string]any{"iss": "https://other.example"}),
		"expired":          e.idToken(t, map[string]any{"exp": now.Unix()}),
		"old":              e.idToken(t, map[string]any{"iat": now.Add(-maxAge - time.Second).Unix()}),
		"garbage":          "x.y.z",
	} {
		e.log.Reset()
		refused(t, name, e.post(t, sessionsPath, createBody(raw, sessionNonce, b64(9))), http.StatusUnauthorized)
		if strings.Contains(e.log.String(), raw) || strings.Contains(e.log.String(), "https://other.example") {
			t.Errorf("%s: the log holds the ID token", name)
		}
	}
	if e.calls != 0 {
		t.Errorf("%d sessions created", e.calls)
	}

	// The IdP's outage is no decision about the token.
	down := newSessions(t, b64(1))
	down.is.failing.Store(true)
	refused(t, "JWKS down", down.post(t, sessionsPath, down.body(t, sessionsPath)), http.StatusServiceUnavailable)
	if down.calls != 0 {
		t.Error("session created without a verified ID token")
	}
}

// A refusal gives 401 and any other error 503, neither with the reason or a
// result.
func TestSessionErrors(t *testing.T) {
	for _, route := range sessionRoutes {
		for err, status := range map[error]int{
			fmt.Errorf("%w: detail", ErrInvalid): http.StatusUnauthorized,
			errors.New("store: detail"):          http.StatusServiceUnavailable,
			context.Canceled:                     http.StatusServiceUnavailable,
		} {
			e := newSessions(t, b64(1))
			e.err = err
			w := e.post(t, route, e.body(t, route))
			refused(t, route+" "+err.Error(), w, status)
			for _, s := range []string{"detail", "canceled", "mgt_", sessionULID, repoULID} {
				if strings.Contains(w.Body.String(), s) {
					t.Errorf("%s: %v: body %s", route, err, w.Body)
				}
			}
			if e.calls != 1 {
				t.Errorf("%s: %v: %d calls, want 1 without a retry", route, err, e.calls)
			}
		}
	}
}

// Other methods and paths fail, and never redirect.
func TestSessionRoutes(t *testing.T) {
	e := newSessions(t, b64(1))
	h := forgeHeader("Bearer " + b64(1))
	for _, route := range sessionRoutes {
		for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions} {
			w := e.do(t, m, route, "", h)
			if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
				t.Errorf("%s %s: %d, Allow %q", m, route, w.Code, w.Header().Get("Allow"))
			}
		}
	}
	for _, p := range []string{"/-/sessions/", "/-/sessions//token", "/-/sessions/token/", "/-/sessions/../sessions/token", "/-/sessions/" + sessionULID, "/-/sessions/END"} {
		w := e.post(t, p, e.body(t, "/-/sessions/token"))
		refused(t, p, w, http.StatusNotFound)

		// The forge tells an older pod, which lacks a route, from one that finds no
		// repository by the message.
		if !strings.Contains(w.Body.String(), `"not found"`) {
			t.Errorf("%s: %s, want the message of an unknown route", p, w.Body)
		}
	}
	if e.calls != 0 {
		t.Errorf("%d calls", e.calls)
	}
}

// The log names the route a request matched and never the path the client sent.
// The plain recorder has no read deadline, so closeUnread logs its failure too.
func TestPathsNotLogged(t *testing.T) {
	const marker = "private-7f3a"
	x := newExchange(t, nil)
	s := newSessions(t, b64(1))
	s.err = errors.New("store down")
	for _, tc := range []struct {
		name, method, target, body string
		handler                    http.Handler
		log                        *bytes.Buffer
		want                       []string
	}{
		{"auth route", http.MethodGet, "/-/auth/config?x=" + marker, "{}", x.handler, x.log, []string{`msg="set read deadline" route="GET /-/auth/config"`}},
		{"no auth route", http.MethodPost, "/-/auth/" + marker + "%0Aforged", "{}", x.handler, x.log, []string{`msg="set read deadline" route=unmatched`}},
		{"session route", http.MethodGet, "/-/sessions/token?x=" + marker, "{}", s.handler, &s.log, []string{
			`msg="browser session request refused" route=/-/sessions/token status=405`, `msg="set read deadline" route=/-/sessions/token`,
		}},
		{"no session route", http.MethodPost, "/-/sessions/" + marker + "%0Aforged", "{}", s.handler, &s.log, []string{
			`msg="browser session request refused" route=unmatched status=404`, `msg="set read deadline" route=unmatched`,
		}},
	} {
		tc.log.Reset()
		r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader(tc.body))
		tc.handler.ServeHTTP(httptest.NewRecorder(), r)
		got := tc.log.String()
		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: log %q, want %q", tc.name, got, want)
			}
		}
		if strings.Contains(got, marker) || strings.Contains(got, "forged") {
			t.Errorf("%s: the log holds the path: %q", tc.name, got)
		}
	}

	s.log.Reset()
	s.post(t, "/-/sessions/end", s.body(t, "/-/sessions/end"))
	if got, want := s.log.String(), `msg="browser session request failed" route=/-/sessions/end error="store down"`; !strings.Contains(got, want) {
		t.Errorf("failed request: log %q, want %q", got, want)
	}
}

func TestParseSessionSecret(t *testing.T) {
	b, err := ParseSessionSecret(b64(0xff))
	if err != nil || !bytes.Equal(b, bytes.Repeat([]byte{0xff}, 32)) {
		t.Errorf("%x, %v", b, err)
	}
	for name, s := range map[string]string{
		"empty":           "",
		"31 bytes":        base64.RawURLEncoding.EncodeToString(make([]byte, 31)),
		"33 bytes":        base64.RawURLEncoding.EncodeToString(make([]byte, 33)),
		"padded":          b64(1) + "=",
		"standard base64": base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 32)),
		"line break":      b64(1)[:20] + "\n" + b64(1)[21:],
		"not canonical":   b64(1)[:42] + "F",
		"hex":             strings.Repeat("ab", 32),
	} {
		b, err := ParseSessionSecret(s)
		if err == nil || b != nil {
			t.Errorf("%s: %x, %v, want an error", name, b, err)
			continue
		}
		if s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("%s: the error holds the secret", name)
		}
	}
}

// A body that stalls, or that a refused request leaves unread, doesn't hold
// the connection.
func TestSessionBodyIdle(t *testing.T) {
	old := readIdle
	readIdle = 200 * time.Millisecond
	defer func() { readIdle = old }()
	srv := httptest.NewServer(newSessions(t, b64(1)).handler)
	t.Cleanup(srv.Close)
	head := "POST /-/sessions/end HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n"
	for name, tc := range map[string]struct {
		req    string
		status int
	}{
		"stalled": {head + "Authorization: Bearer " + b64(1) + "\r\n\r\n{", http.StatusBadRequest},
		"unread":  {head + "\r\n", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			status, br := sendRaw(t, srv, tc.req)
			if status != tc.status {
				t.Fatalf("answer %d, want %d", status, tc.status)
			}
			if _, err := io.Copy(io.Discard, br); err != nil {
				t.Fatalf("connection not closed: %v", err)
			}
		})
	}
}
