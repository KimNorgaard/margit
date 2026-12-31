package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

const reviewerRepo = "01JR0000000000000000000000"

// reviewerRoutes has every route of package reviewers.
var reviewerRoutes = []struct{ method, path string }{
	{http.MethodGet, "/reviewers"},
	{http.MethodGet, "/reviewers/self"},
	{http.MethodPost, "/reviewers/self"},
	{http.MethodDelete, "/reviewers/self"},
	{http.MethodGet, "/pulls/" + otherAccount + "/reviewers"},
	{http.MethodPost, "/pulls/" + otherAccount + "/reviewers"},
	{http.MethodDelete, "/pulls/" + otherAccount + "/reviewers/bob"},
}

// reviewerStorage has the repository acme/app. mgt_alice and mgt_bob can write
// to it, and mgt_reader can only read it.
func reviewerStorage(t *testing.T) *httptest.Server {
	t.Helper()
	accounts := map[string]string{"mgt_alice": testAccount, "mgt_bob": otherAccount, "mgt_reader": reviewerRepo}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		account, ok := accounts[tok]
		switch {
		case !ok:
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/-/api/v1/caller":
			writeJSON(w, map[string]any{"kind": "human", "subject": "oidc-0123456789abcdef0123456789abcdef:sentinel", "account_id": account})
		case r.URL.Path == "/-/api/v1/repos/acme/app":
			writeJSON(w, map[string]string{"id": reviewerRepo, "org": "acme", "name": "app", "visibility": "public", "default_branch": "refs/heads/main"})
		case r.URL.Path != "/-/api/v1/repos/acme/app/active-accounts":
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("Margit-Reviewer-Client") != keyText(4) || tok == "mgt_reader":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"forbidden","request_id":"`+reviewerRepo+`"}`)
		default:
			var in struct {
				AccountIDs []string `json:"account_ids"`
			}
			if err := json.UnmarshalRead(r.Body, &in); err != nil {
				t.Error(err)
			}
			writeJSON(w, map[string]any{"repository_id": reviewerRepo, "account_ids": in.AccountIDs})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// apiRequest is a request for a path below that of the repository.
type apiRequest struct {
	method, path, tok, body string
	header                  map[string]string
}

// sendAPI follows no redirect.
func sendAPI(t *testing.T, base string, r apiRequest) (status int, got string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), r.method, base+pulls.PathPrefix+"repos/acme/app"+r.path, strings.NewReader(r.body))
	if err != nil {
		t.Fatal(err)
	}
	if r.tok != "" {
		req.Header.Set("Authorization", "Bearer "+r.tok)
	}
	if r.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range r.header {
		req.Header.Set(name, value)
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
	return resp.StatusCode, string(b)
}

func TestWithAPI(t *testing.T) {
	name := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) })
	}
	h := withAPI(name("pulls"), name("reviewers"), name("ui"))
	const repo = pulls.PathPrefix + "repos/acme/app"
	for path, want := range map[string]string{
		"/":                             "ui",
		"/acme/app/reviewers":           "ui",
		"/-/forge/v1":                   "ui",
		pulls.PathPrefix:                "pulls",
		repo + "/write-intent":          "pulls",
		repo + "/write-intent/checked":  "pulls",
		repo + "/pulls":                 "pulls",
		repo + "/pulls/1":               "pulls",
		repo + "/pulls/1/close":         "pulls",
		repo + "/pulls/reviewers":       "pulls",
		repo + "/pulls/a%2Freviewers":   "pulls",
		repo + "/reviewersx":            "pulls",
		repo + "/pulls/1/x/reviewers":   "pulls",
		repo + "/reviewers":             "reviewers",
		repo + "/reviewers/":            "reviewers",
		repo + "/reviewers/self":        "reviewers",
		repo + "/pulls/1/reviewers":     "reviewers",
		repo + "/pulls/1/reviewers/bob": "reviewers",
		repo + "/pulls/a%2Fb/reviewers": "reviewers",

		// A mux decodes each segment before it compares it, and an encoded slash
		// separates nothing.
		repo + "/%72eviewers":                           "reviewers",
		repo + "/%72eviewers/self":                      "reviewers",
		repo + "/reviewers/s%65lf":                      "reviewers",
		repo + "/%70ulls/1/%72eviewers/bob":             "reviewers",
		"/-/forge/v1/%72epos/acme/app/reviewers":        "reviewers",
		"/%2D/forge/v1/repos/acme/app/reviewers":        "reviewers",
		repo + "/reviewers%2Fself":                      "pulls",
		repo + "/pulls/1%2Freviewers":                   "pulls",
		repo + "/pulls%2F1/reviewers":                   "pulls",
		repo + "%2Freviewers":                           "pulls",
		pulls.PathPrefix + "repos/acme%2Fapp/reviewers": "pulls",

		pulls.PathPrefix + "repos/reviewers/pulls/reviewers": "reviewers",
		pulls.PathPrefix + "repos/acme/reviewers/pulls":      "pulls",
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if got := w.Body.String(); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
}

// Nothing listens on the DSN's port. The routes exist only with the reviewer
// secret.
func TestServeReviewersWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	args := append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+reviewerStorage(t).URL,
		"-database-dsn-file="+writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable"))

	base, stop := startForge(t, args)
	for _, route := range reviewerRoutes {
		want := http.StatusMethodNotAllowed
		if route.method == http.MethodGet {
			want = http.StatusNotFound
		}
		if status, _ := sendAPI(t, base, apiRequest{method: route.method, path: route.path, tok: "mgt_bob"}); status != want {
			t.Errorf("%s %s without the reviewer secret: status %d, want %d", route.method, route.path, status, want)
		}
	}
	stop()

	base, stop = startForge(t, append(args, "-reviewer-secret-file="+writeFile(t, keyText(4))))
	header := map[string]string{
		"Idempotency-Key":         "key",
		"Margit-Reviewer-Consent": reviewers.ConsentValue(csrfKey, otherAccount, reviewerRepo),
		"Margit-Write-Intent":     pulls.WriteIntent(csrfKey, otherAccount, reviewerRepo),
	}
	for path, want := range map[string]int{
		"/%72eviewers/self": http.StatusOK, "/reviewers/s%65lf": http.StatusOK,
		"/reviewers%2Fself": http.StatusNotFound, "/reviewers/": http.StatusNotFound, "//reviewers/self": http.StatusNotFound,
	} {
		if status, got := sendAPI(t, base, apiRequest{method: http.MethodGet, path: path, tok: "mgt_bob"}); status != want {
			t.Errorf("GET %s: status %d, want %d: %s", path, status, want, got)
		}
	}
	for _, route := range reviewerRoutes {
		body := ""
		if route.method == http.MethodPost && strings.HasPrefix(route.path, "/pulls/") {
			body = `{"handle":"bob"}`
		}
		down := http.StatusServiceUnavailable
		if route.method == http.MethodGet && route.path == "/reviewers/self" {
			down = http.StatusOK // It uses no database.
		}
		for tok, want := range map[string]int{
			"": http.StatusUnauthorized, "mgt_unknown": http.StatusUnauthorized, "mgt_reader": http.StatusForbidden, "mgt_bob": down,
		} {
			if status, got := sendAPI(t, base, apiRequest{route.method, route.path, tok, body, header}); status != want {
				t.Errorf("%s %s as %q: status %d, want %d: %s", route.method, route.path, tok, status, want, got)
			}
		}
	}
	wantCleanLog(t, stop())
}

// documentedSQL returns the SQL block of docs/how-to/deploy-forge.md that holds text.
func documentedSQL(t *testing.T, text string) string {
	t.Helper()
	doc, err := os.ReadFile("../../docs/how-to/deploy-forge.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(doc), "```sql\n")[1:] {
		if block, _, ok := strings.Cut(part, "```"); ok && strings.Contains(block, text) {
			return block
		}
	}
	t.Fatalf("docs/how-to/deploy-forge.md has no SQL block with %q", text)
	return ""
}

// querier is a database or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryStrings(t *testing.T, db querier, query string, args ...any) (got []string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// The forge serves every reviewer route with only the documented grants. After
// the documented restore steps it refuses the requests from before.
func TestServeReviewers(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	var super bool
	if err := db.QueryRowContext(t.Context(), `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("creating a role needs a superuser")
	}
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	createRole := func(options string) string {
		t.Helper()
		name := "margit_test_" + strings.ToLower(rand.Text())
		exec("CREATE ROLE " + name + options)
		t.Cleanup(func() {
			for _, query := range []string{"DROP OWNED BY " + name, "DROP ROLE " + name} {
				if _, err := db.ExecContext(context.WithoutCancel(t.Context()), query); err != nil {
					t.Errorf("%s: %v", query, err)
				}
			}
		})
		return name
	}
	password := rand.Text()
	role := createRole(" LOGIN PASSWORD '" + password + "'")
	documented := func(text string) string { return strings.ReplaceAll(documentedSQL(t, text), "forge_serve", role) }
	exec(documented("profiles TO forge_serve"))
	exec("GRANT SELECT, INSERT ON margit_collaboration.idempotency_keys TO " + role) // from an earlier version
	exec(documented("reviewer_listings TO forge_serve"))

	// The documented check lists nothing for the documented grants. It lists every
	// other privilege, also when it comes from PUBLIC and covers one column, and
	// every grant option.
	check := documented("has_column_privilege('forge_serve'")
	check = "SELECT object || ' ' || privilege FROM (" + strings.TrimSuffix(strings.TrimSpace(check), ";") + ") AS c"
	if got := queryStrings(t, db, check); len(got) != 0 {
		t.Fatalf("the documented check with only the documented grants lists %q", got)
	}
	excess := func(grant string) []string {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(t.Context(), grant); err != nil {
			t.Fatalf("%s: %v", grant, err)
		}
		return queryStrings(t, tx, check)
	}
	const held, missing = "held", "missing"
	privileges := queryStrings(t, db, `
WITH tables AS (
	SELECT oid, relname FROM pg_class WHERE relnamespace = 'margit_collaboration'::regnamespace AND relkind = 'r'
), privileges (has, target, line) AS (
	SELECT has_column_privilege($1, t.oid, attnum, p), format('%s (%I) ON margit_collaboration.%I', p, attname, relname),
		format('column %s.%s %s', relname, attname, p)
	FROM tables t JOIN pg_attribute ON attrelid = t.oid AND attnum > 0 AND NOT attisdropped,
		unnest('{SELECT, INSERT, UPDATE, REFERENCES}'::text[]) AS p
	UNION ALL
	SELECT has_table_privilege($1, t.oid, p), format('%s ON margit_collaboration.%I', p, relname), format('table %s %s', relname, p)
	FROM tables t, unnest('{DELETE, TRUNCATE, TRIGGER}'::text[]
		|| CASE WHEN current_setting('server_version_num')::int >= 170000 THEN '{MAINTAIN}'::text[] ELSE '{}' END) AS p
	UNION ALL
	SELECT has_schema_privilege($1, 'margit_collaboration', p), p || ' ON SCHEMA margit_collaboration', 'schema margit_collaboration ' || p
	FROM unnest('{CREATE, USAGE}'::text[]) AS p
)
SELECT concat_ws('|', CASE WHEN has THEN 'held' ELSE 'missing' END, target, line) FROM privileges`, role)
	for _, want := range []string{
		missing + "|UPDATE (assigner_subject) ON margit_collaboration.reviewer_assignments|column reviewer_assignments.assigner_subject UPDATE",
		missing + "|DELETE ON margit_collaboration.idempotency_keys|table idempotency_keys DELETE",
		held + "|SELECT (account_id) ON margit_collaboration.reviewer_listings|column reviewer_listings.account_id SELECT",
	} {
		if !slices.Contains(privileges, want) {
			t.Errorf("the privileges lack %s", want)
		}
	}
	for _, p := range privileges {
		state, target, _ := strings.Cut(p, "|")
		target, line, _ := strings.Cut(target, "|")
		want := []string{line + " WITH GRANT OPTION"}
		if state == missing {
			if got := excess("GRANT " + target + " TO PUBLIC"); !slices.Equal(got, []string{line}) {
				t.Errorf("the documented check with public %s lists %q, want %q", target, got, line)
			}
			want = []string{line, line + " WITH GRANT OPTION"}
		}
		// PUBLIC can't hold a grant option.
		if got := excess("GRANT " + target + " TO " + role + " WITH GRANT OPTION"); !slices.Equal(got, want) {
			t.Errorf("the documented check with a grant option for %s lists %q, want %q", target, got, want)
		}
	}

	// has_column_privilege misses a role that needs SET ROLE, so the check
	// lists every membership.
	parent := createRole("")
	exec("GRANT UPDATE (account_id) ON margit_collaboration.reviewer_listings TO " + parent)
	exec("ALTER ROLE " + role + " NOINHERIT")
	exec("GRANT " + parent + " TO " + role)
	var inherited, member bool
	if err := db.QueryRowContext(t.Context(), `SELECT has_column_privilege($1, 'margit_collaboration.reviewer_listings', 'account_id', 'UPDATE'),
		pg_has_role($1, $2, 'MEMBER')`, role, parent).Scan(&inherited, &member); err != nil || inherited || !member {
		t.Fatalf("a membership without inheritance: inherited %t, member %t, %v", inherited, member, err)
	}
	if got, line := queryStrings(t, db, check), "role "+parent+" MEMBER"; !slices.Equal(got, []string{line}) {
		t.Errorf("the documented check with a membership lists %q, want %q", got, line)
	}
	exec("REVOKE " + parent + " FROM " + role)
	exec("ALTER ROLE " + role + " INHERIT")
	if got := queryStrings(t, db, check); len(got) != 0 {
		t.Errorf("the documented check after every REVOKE lists %q", got)
	}

	exec(`INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice'), ($2, 'bob')`, testAccount, otherAccount)

	dsn, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: reviewerRepo, Opener: pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"},
		IdempotencyKey: "open", Title: "Add search", SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}

	args := append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+reviewerStorage(t).URL,
		"-database-dsn-file="+writeFile(t, u.String()), "-reviewer-secret-file="+writeFile(t, keyText(4)))
	base, stop := startForge(t, args)
	want := func(method, path, tok, body string, header map[string]string, status int, text string) {
		t.Helper()
		if got, response := sendAPI(t, base, apiRequest{method, path, tok, body, header}); got != status || !strings.Contains(response, text) {
			t.Fatalf("%s %s as %s: status %d, %s, want %d and %q", method, path, tok, got, response, status, text)
		}
	}
	value := func(path, field, tok string) string {
		t.Helper()
		status, body := sendAPI(t, base, apiRequest{method: http.MethodGet, path: path, tok: tok})
		var got map[string]string
		if err := json.Unmarshal([]byte(body), &got); status != http.StatusOK || err != nil || got[field] == "" {
			t.Fatalf("%s: status %d, %s, %v, want a value", path, status, body, err)
		}
		return got[field]
	}
	const post, del, get, self = http.MethodPost, http.MethodDelete, http.MethodGet, "/reviewers/self"
	assigned := "/pulls/" + pr.ID + "/reviewers"
	consent, intent := value(self, "consent", "mgt_bob"), value("/write-intent", "intent", "mgt_alice")
	consented := func(key string) map[string]string {
		return map[string]string{"Idempotency-Key": key, "Margit-Reviewer-Consent": consent}
	}
	intended := func(key string) map[string]string {
		return map[string]string{"Idempotency-Key": key, "Margit-Write-Intent": intent}
	}
	const handle, none = `{"handle":"bob"}`, `{"reviewers":[]}`

	want(get, "/reviewers", "mgt_alice", "", nil, http.StatusOK, none)
	want(post, assigned, "mgt_alice", handle, intended("assign"), http.StatusUnprocessableEntity, "nobody")
	want(post, self, "mgt_bob", "", consented("list"), http.StatusOK, "expires_at")
	want(post, self, "mgt_bob", "", consented("renew"), http.StatusOK, "expires_at")
	want(get, "/reviewers?q=bo", "mgt_alice", "", nil, http.StatusOK, handle)
	want(post, assigned, "mgt_alice", handle, intended("assign"), http.StatusCreated, handle)
	want(post, assigned, "mgt_alice", handle, intended("keep"), http.StatusOK, handle)
	want(del, self, "mgt_bob", "", consented("withdraw"), http.StatusNoContent, "")
	want(get, "/reviewers", "mgt_alice", "", nil, http.StatusOK, none)
	want(get, assigned, "mgt_alice", "", nil, http.StatusOK, handle)
	want(get, assigned, "mgt_reader", "", nil, http.StatusForbidden, "")
	want(del, assigned+"/bob", "mgt_alice", "", intended("remove"), http.StatusNoContent, "")
	want(get, assigned, "mgt_alice", "", nil, http.StatusOK, none)
	log := stop()
	wantCleanLog(t, log)
	if strings.Contains(log, `"level":"ERROR"`) {
		t.Errorf("an error in the log:\n%s", log)
	}

	// The role gets nothing that the forge doesn't need.
	limited, err := pgx.ParseConfig(u.String())
	if err != nil {
		t.Fatal(err)
	}
	serve := stdlib.OpenDB(*limited)
	defer func() { _ = serve.Close() }()
	for _, query := range []string{
		`UPDATE margit_collaboration.reviewer_listings SET account_id = account_id`,
		`SELECT assigner_subject FROM margit_collaboration.reviewer_assignments`,
		`SELECT assigner_account_id FROM margit_collaboration.reviewer_assignments`,
		`SELECT created_at FROM margit_collaboration.reviewer_assignments`,
		`UPDATE margit_collaboration.reviewer_assignments SET account_id = account_id`,
		`INSERT INTO margit_collaboration.reviewer_assignments (created_at) VALUES (now())`,
		`TRUNCATE margit_collaboration.reviewer_listings`,
		`TRUNCATE margit_collaboration.reviewer_assignments`,
		`SELECT assignment_subject FROM margit_collaboration.idempotency_keys`,
		`UPDATE margit_collaboration.idempotency_keys SET listing_subject = NULL`,
		`DELETE FROM margit_collaboration.idempotency_keys`,
	} {
		_, err := serve.ExecContext(t.Context(), query)
		if pgErr, ok := errors.AsType[interface {
			error
			SQLState() string
		}](err); !ok || pgErr.SQLState() != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", query, err)
		}
	}

	// The API is off during a restore, and then the CSRF key is new. The restored
	// database lacks the keys of the requests from before.
	off := slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return strings.HasPrefix(arg, "-reviewer-secret-file=") })
	base, stop = startForge(t, off)
	want(post, self, "mgt_bob", "", consented("list"), http.StatusMethodNotAllowed, "")
	want(post, assigned, "mgt_alice", handle, intended("assign"), http.StatusMethodNotAllowed, "")
	stop()
	exec(`DELETE FROM margit_collaboration.reviewer_listings`)
	exec(`DELETE FROM margit_collaboration.idempotency_keys WHERE idempotency_key <> 'open'`)

	base, stop = startForge(t, append(args, "-csrf-key-file="+writeFile(t, keyText(5))))
	const staleConsent, staleIntent = "consent value is stale", "intent value is stale"
	want(post, self, "mgt_bob", "", consented("list"), http.StatusConflict, staleConsent)
	want(del, self, "mgt_bob", "", consented("withdraw"), http.StatusConflict, staleConsent)
	want(post, assigned, "mgt_alice", handle, intended("assign"), http.StatusConflict, staleIntent)
	want(del, assigned+"/bob", "mgt_alice", "", intended("remove"), http.StatusConflict, staleIntent)
	want(get, "/reviewers", "mgt_alice", "", nil, http.StatusOK, none)
	want(get, assigned, "mgt_alice", "", nil, http.StatusOK, none)

	consent, intent = value(self, "consent", "mgt_bob"), value("/write-intent", "intent", "mgt_alice")
	want(post, self, "mgt_bob", "", consented("list-2"), http.StatusOK, "expires_at")
	want(post, assigned, "mgt_alice", handle, intended("assign-2"), http.StatusCreated, handle)
	wantCleanLog(t, stop())
}

// The documented removal by hand deletes only what the person asked for and the
// operator has seen, and its commit is synchronous even if the role's default is
// not.
func TestRemoveReviewerByHand(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	const otherRepo = "01JR0000000000000000000001"
	subject := []byte("oidc-0123456789abcdef0123456789abcdef:sentinel")
	exec(`INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'alice'), ($2, 'bob')`, testAccount, otherAccount)
	names := map[string]string{reviewerRepo: "repo", otherRepo: "other", testAccount: "alice", otherAccount: "bob"}
	var first, second string
	for _, p := range []struct {
		repo, name string
		id         *string
	}{{reviewerRepo, "first", &first}, {reviewerRepo, "second", &second}, {reviewerRepo, "third", new(string)}, {otherRepo, "fourth", new(string)}} {
		pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
			RepositoryID: p.repo, Opener: pulls.Actor{AccountID: reviewerRepo, Subject: string(subject)},
			IdempotencyKey: p.name, Title: p.name, SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
			SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
		})
		if err != nil {
			t.Fatal(err)
		}
		*p.id, names[pr.ID] = pr.ID, p.name
		exec(`INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
			SELECT $1, $2, account_id, $3, $4 FROM margit_collaboration.profiles`, p.repo, pr.ID, reviewerRepo, subject)
	}
	exec(`INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
		SELECT r, account_id, $3, now() + interval '1 day' FROM margit_collaboration.profiles, unnest(ARRAY[$1, $2]) AS r`, reviewerRepo, otherRepo, subject)

	// The deferred triggers read the setting that the commit uses.
	exec(`CREATE FUNCTION public.require_synchronous_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF current_setting('synchronous_commit') <> 'on' THEN
		RAISE EXCEPTION 'asynchronous commit';
	END IF;
	RETURN NULL;
END $$`)
	for _, table := range []string{"reviewer_listings", "reviewer_assignments"} {
		exec(`CREATE CONSTRAINT TRIGGER require_synchronous_commit AFTER DELETE ON margit_collaboration.` + table + `
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.require_synchronous_commit()`)
	}
	exec(`DO $$ BEGIN EXECUTE format('ALTER ROLE CURRENT_USER IN DATABASE %I SET synchronous_commit = off', current_database()); END $$`)

	// A role default applies only to new connections.
	dsn, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(strings.TrimSpace(string(dsn)))
	if err != nil {
		t.Fatal(err)
	}
	async := stdlib.OpenDB(*cfg)
	defer func() { _ = async.Close() }()
	if _, err := async.ExecContext(t.Context(), `DELETE FROM margit_collaboration.reviewer_listings`); err == nil || !strings.Contains(err.Error(), "asynchronous commit") {
		t.Fatalf("a deletion with the role default: got %v, want an asynchronous commit", err)
	}

	doc, err := os.ReadFile("../../docs/how-to/deploy-forge.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(doc), "\n#### Remove a reviewer by hand\n")
	_, section, _ = strings.Cut(section, "<<'SQL'\n")
	block, _, ok := strings.Cut(section, "\n   SQL\n")
	if !ok {
		t.Fatal("docs/how-to/deploy-forge.md has no SQL to remove a reviewer by hand")
	}
	// The statements before the operator's answer change nothing, and the others
	// run only after a yes. The rest is for psql.
	before, after, asks := strings.Cut(block, `\prompt`)
	_, after, checks := strings.Cut(after, "\\if :confirmed\n")
	after, _, ends := strings.Cut(after, `\else`)
	before = strings.Replace(before, `\conninfo`, "", 1)
	if !asks || !checks || !ends || strings.Contains(before, "DELETE") || strings.Contains(before+after, `\`) {
		t.Fatalf("the documented removal doesn't ask before it deletes:\n%s", block)
	}
	// remove calls meanwhile between the question and the answer.
	remove := func(pullRequests string, meanwhile func()) error {
		t.Helper()
		conn, err := async.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		// psql quotes the variables like this.
		quote := strings.NewReplacer(":'repository_id'", "'"+reviewerRepo+"'", ":'account_id'", "'"+otherAccount+"'",
			":'pull_request_ids'", "'"+pullRequests+"'")
		if _, err := conn.ExecContext(t.Context(), quote.Replace(before)); err != nil {
			t.Fatal(err)
		}
		meanwhile()
		_, err = conn.ExecContext(t.Context(), quote.Replace(after))
		if err != nil {
			if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
				t.Fatal(err)
			}
		}
		return err
	}

	// Bob asks, so everything of Alice and of the other repository stays.
	all := []string{
		"repo alice", "repo bob", "other alice", "other bob",
		"first alice", "first bob", "second alice", "second bob", "third alice", "third bob", "fourth alice", "fourth bob",
	}
	for _, tc := range []struct {
		pulls string
		gone  []string
	}{
		{"none", []string{"repo bob"}},
		{first + " " + second, []string{"repo bob", "first bob", "second bob"}},
		{"all", []string{"repo bob", "first bob", "second bob", "third bob"}},
	} {
		if err := remove(tc.pulls, func() {}); err != nil {
			t.Fatalf("remove %q: %v", tc.pulls, err)
		}
		rows := queryStrings(t, db, `
SELECT repository_id || ' ' || account_id FROM margit_collaboration.reviewer_listings
UNION ALL
SELECT pull_request_id || ' ' || account_id FROM margit_collaboration.reviewer_assignments`)
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			thing, account, _ := strings.Cut(row, " ")
			got = append(got, names[thing]+" "+names[account])
		}
		want := slices.DeleteFunc(slices.Clone(all), func(s string) bool { return slices.Contains(tc.gone, s) })
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("after removing %q: got %q, want %q", tc.pulls, got, want)
		}
	}

	// Bob lists himself while the operator decides. The rows on the screen don't
	// have that consent, so it stays.
	const list = `INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
		VALUES ($1, $2, $3, now() + interval '30 days')
		ON CONFLICT (repository_id, account_id) DO UPDATE SET expires_at = excluded.expires_at`
	assign := func() {
		exec(`INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
			VALUES ($1, $2, $3, $4, $5)`, reviewerRepo, first, otherAccount, reviewerRepo, subject)
	}
	count := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM margit_collaboration.reviewer_listings WHERE repository_id = $1 AND account_id = $2)
			+ (SELECT count(*) FROM margit_collaboration.reviewer_assignments WHERE repository_id = $1 AND account_id = $2)`, reviewerRepo, otherAccount).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := remove("all", func() { exec(list, reviewerRepo, otherAccount, subject); assign() }); err != nil || count() != 2 {
		t.Errorf("a removal that showed nothing: %v, %d rows left, want the new listing and assignment", err, count())
	}
	err = remove("all", func() { exec(list, reviewerRepo, otherAccount, subject) })
	if pgErr, ok := errors.AsType[interface {
		error
		SQLState() string
	}](err); !ok || pgErr.SQLState() != "40001" || count() != 2 {
		t.Errorf("a removal of a listing renewed since: %v, %d rows left, want a serialization failure and both rows", err, count())
	}
	if err := remove("all", func() {}); err != nil || count() != 0 {
		t.Errorf("a removal of the new rows: %v, %d rows left", err, count())
	}
}
