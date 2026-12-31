package main

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// firstRound is longer than the random wait before a pod's first round of recovery,
// which is at most 10 seconds.
const firstRound = 12 * time.Second

func TestRecoverMergesFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so a forge that accepts the flags fails too.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://git.example.com"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	withAPI := append(flags(args), "-reviewer-secret-file="+writeFile(t, keyText(4)))
	credential := "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5))
	for name, tt := range map[string]struct {
		args  []string
		usage bool
	}{
		"without the API":        {flags(args), true},
		"without the credential": {withAPI, true},
		"with the credential":    {append(slices.Clone(withAPI), credential), false},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve", "-recover-merges"}, tt.args...), io.Discard, &out)
			if err == nil || errors.Is(err, errUsage) != tt.usage {
				t.Fatalf("got %v, want usage error %v", err, tt.usage)
			}
			if got := strings.HasPrefix(out.String(), "-recover-merges needs -forge-credential-file\n"); got != tt.usage {
				t.Errorf("got %q, want the message %v", out.String(), tt.usage)
			}
		})
	}
}

// Merging never turns recovery on by itself.
func TestAPIMergesFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// As in TestRecoverMergesFlag, a forge that accepts the flags fails too.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://git.example.com"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	registering := append(flags(args), "-reviewer-secret-file="+writeFile(t, keyText(4)),
		"-forge-credential-file="+writeFile(t, "forge:"+keyText(5)))
	for name, tt := range map[string]struct {
		args []string
		want string // of a usage error
	}{
		"alone":                                 {flags(args), "-api-merges needs -recover-merges\n"},
		"without recovery":                      {registering, "-api-merges needs -recover-merges\n"},
		"recovery off":                          {append(slices.Clone(registering), "-recover-merges=false"), "-api-merges needs -recover-merges\n"},
		"with recovery, without the credential": {append(flags(args), "-recover-merges"), "-recover-merges needs -forge-credential-file\n"},
		"with recovery":                         {append(slices.Clone(registering), "-recover-merges"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve", "-api-merges"}, tt.args...), io.Discard, &out)
			if err == nil || errors.Is(err, errUsage) != (tt.want != "") {
				t.Fatalf("got %v, want a usage error %v", err, tt.want != "")
			}
			if !strings.HasPrefix(out.String(), tt.want) {
				t.Errorf("got %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// listenDatabase passes each connection to handle, and returns a DSN file for it.
func listenDatabase(t *testing.T, handle func(net.Conn)) (file string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(conn)
		}
	}()
	return writeFile(t, "postgres://sentinel:sentinel@"+ln.Addr().String()+"/sentinel?sslmode=disable")
}

// Recovery starts only with its flag, so a forge that already registers needs no new
// grant. It doesn't outlive serve, and an outage of the database doesn't stop the
// forge or put a secret in the log.
func TestServeRecoveryLifecycle(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	start := func(dsnFile string, extra ...string) (base string, stop func() string) {
		t.Helper()
		return startForge(t, slices.Concat(flags(authArgs(t, p.URL)), []string{
			"-storage-url=https://git.example.com", "-database-dsn-file=" + dsnFile,
			"-reviewer-secret-file=" + writeFile(t, keyText(4)), "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5)),
		}, extra))
	}

	_, stopOff := start(listenDatabase(t, func(conn net.Conn) {
		_ = conn.Close()
		t.Error("a forge without the flag connected to the database")
	}))
	base, stopRefused := start(listenDatabase(t, refuseSignIn), "-recover-merges")

	// This server never answers. The copy ends when the forge closes the connection.
	connected, closed := make(chan struct{}, 1), make(chan struct{}, 1)
	_, stopHung := start(listenDatabase(t, func(conn net.Conn) {
		connected <- struct{}{}
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		closed <- struct{}{}
	}), "-recover-merges")

	begin := time.Now()
	select {
	case <-connected:
	case <-time.After(firstRound):
		t.Fatal("recovery never read the pending merges")
	}
	stopping := time.Now()
	hung := stopHung()
	if took := time.Since(stopping); took > 5*time.Second {
		t.Errorf("serve took %s to stop during a read", took)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the connection is open after serve returned")
	}

	time.Sleep(firstRound - time.Since(begin))
	if status, _ := getPage(t, base, "/-/unknown", &http.Cookie{Name: "other", Value: "x"}); status != http.StatusNotFound {
		t.Errorf("without the database: status %d, want 404", status)
	}
	refused := stopRefused()
	if !strings.Contains(refused, "list pending merges") {
		t.Errorf("the outage isn't in the log:\n%s", refused)
	}
	for _, log := range []string{hung, refused, stopOff()} {
		wantNoSecrets(t, log)
	}
}

// Only -api-merges turns the API's merge route on, and only -browser-merge those of the
// web UI. No other flag does, not even recovery with the forge credential and storage's
// public origin. The close route shows that the API is on.
func TestServeMergeRoute(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	idp := newIdP(t).URL
	for name, tt := range map[string]struct {
		extra []string

		// The statuses without a token, a session and Sec-Fetch-Site.
		api, form, link int
	}{
		"default":        {nil, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotFound},
		"off":            {[]string{"-api-merges=false", "-browser-merge=false"}, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotFound},
		"api merges":     {[]string{"-api-merges"}, http.StatusUnauthorized, http.StatusMethodNotAllowed, http.StatusNotFound},
		"browser merges": {[]string{"-browser-merge"}, http.StatusNotFound, http.StatusForbidden, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			base, _ := startForge(t, slices.Concat(flags(authArgs(t, idp)), []string{
				"-storage-url=https://git.example.com", "-storage-public-url=https://git.example.com", "-database-dsn-file=" + listenDatabase(t, refuseSignIn),
				"-reviewer-secret-file=" + writeFile(t, keyText(4)), "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5)),
				"-browser-pull-requests", "-recover-merges",
			}, tt.extra))
			api, ui := pulls.PathPrefix+"repos/acme/app/pulls/"+testAccount, openPath+"/"+testAccount
			for action, want := range map[string]int{
				"POST " + api + "/close":                          http.StatusUnauthorized,
				"POST " + api + "/merge":                          tt.api,
				"POST " + ui + "/merge":                           tt.form,
				"GET " + ui + "/merge/" + strings.Repeat("A", 64): tt.link,
			} {
				method, path, _ := strings.Cut(action, " ")
				req, err := http.NewRequestWithContext(t.Context(), method, base+path, http.NoBody)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != want {
					t.Errorf("%s: status %d, want %d", action, resp.StatusCode, want)
				}
			}
		})
	}
}

// wantNoSecrets checks a forge's log for its keys and for what wantCleanLog refuses.
func wantNoSecrets(t *testing.T, log string) {
	t.Helper()
	wantCleanLog(t, log)
	for n := range byte(5) {
		if strings.Contains(log, keyText(n+1)) {
			t.Errorf("a secret in the log:\n%s", log)
		}
	}
}

// receiptStorage has no receipt of op until it is canceled.
type receiptStorage struct {
	t  *testing.T
	op pulls.MergeOperation

	// The first cancellation is recorded, and its reply waits for release.
	canceled, release chan struct{}

	mu       sync.Mutex
	held     bool
	requests []string
}

func (s *receiptStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Values("Authorization") != nil || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
		s.t.Errorf("%s %s: wrong credentials", r.Method, r.URL.Path)
	}
	const review = "/-/api/v1/repos/acme/app/review/"
	s.mu.Lock()
	held := s.held
	switch r.Method + " " + r.URL.Path {
	case "GET " + review + "merges/" + s.op.Binding.OperationId:
		s.requests = append(s.requests, "get")
	case "POST " + review + "merge-cancellations":
		s.requests = append(s.requests, "cancel")
		s.held = true
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && !held:
		close(s.canceled)
		<-s.release
	case !held:
		w.WriteHeader(http.StatusNotFound)
		_ = json.MarshalWrite(w, map[string]string{"message": "sentinel", "request_id": otherAccount, "code": client.CodeReceiptNotFound})
	default:
		_ = json.MarshalWrite(w, map[string]any{
			"binding": s.op.Binding, "outcome": "cancelled", "seq": 7, //nolint:misspell // The receipt's spelling.
			"entry_key": "repos/" + s.op.Binding.RepositoryId + "/wal/00000000000000000007-01JW0000000000000000000001",
		})
	}
}

func (s *receiptStorage) want(name, requests string) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := strings.Join(s.requests, " "); got != requests {
		s.t.Errorf("%s: requests %q, want %q", name, got, requests)
	}
	s.requests = nil
}

// A forge stops during a cancellation, and the next one settles the merge. Both have
// only the documented grants, which don't let them reserve a merge. In between, the
// role gets the grants to merge, as on a promoted standby, and loses them again.
func TestServeRecoversMerges(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if got := queryStrings(t, db, `SELECT rolsuper::text FROM pg_roles WHERE rolname = current_user`); !slices.Equal(got, []string{"true"}) {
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
	role, password := "margit_test_"+strings.ToLower(rand.Text()), rand.Text()
	exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'")
	t.Cleanup(func() {
		for _, query := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(context.WithoutCancel(t.Context()), query); err != nil {
				t.Errorf("%s: %v", query, err)
			}
		}
	})
	documented := func(text string) string {
		t.Helper()
		return strings.ReplaceAll(documentedSQL(t, text), "forge_serve", role)
	}
	wantMissing := func(name string, want ...string) {
		t.Helper()
		query := strings.TrimSuffix(strings.TrimSpace(documented("WITH required")), ";")
		got := queryStrings(t, db, "SELECT missing || ' ' || privilege FROM ("+query+") AS c")
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: the documented query lists %q, want %q", name, got, want)
		}
	}
	wantNoExcess := func(name string) {
		t.Helper()
		const first = "('schema_migrations', 'SELECT', '{*}'::text[]),\n"
		query, merge := documented("WITH allowed"), documented("('idempotency_keys', 'SELECT', '{merge_operation_id}')")
		read, _, okRead := strings.Cut(merge, "('merge_operations', 'INSERT'")
		_, update, okUpdate := strings.Cut(merge, "('merge_operations', 'UPDATE'")
		update, _, okKey := strings.Cut(update, "('idempotency_keys'")
		if !strings.Contains(query, first) || !okRead || !okUpdate || !okKey {
			t.Fatal("the documented query or its lines for merging have changed")
		}
		query = strings.Replace(query, first, first+documented("('pull_requests', 'INSERT', '{created_at}')")+
			read+"('merge_operations', 'UPDATE'"+update, 1)
		query = strings.TrimSuffix(strings.TrimSpace(query), ";")
		if got := queryStrings(t, db, "SELECT object || ' ' || privilege FROM ("+query+") AS c"); len(got) != 0 {
			t.Errorf("%s: the documented query lists %q as excess", name, got)
		}
	}
	wantReserve := func(name, want string) {
		t.Helper()
		if got := queryStrings(t, db, `
SELECT (has_any_column_privilege($1, 'margit_collaboration.merge_operations', 'INSERT')
	OR has_column_privilege($1, 'margit_collaboration.idempotency_keys', 'merge_operation_id', 'SELECT'))::text`, role); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: a grant that only a reservation needs is %q, want %s", name, got, want)
		}
	}
	for _, block := range []string{"profiles TO forge_serve", "reviewer_listings TO forge_serve", "GRANT INSERT (created_at)"} {
		exec(documented(block))
	}
	const settle = "column merge_operations.state UPDATE"
	wantMissing("grants to register", append(queryStrings(t, db, `
SELECT 'column merge_operations.' || attname || ' SELECT' FROM pg_attribute
WHERE attrelid = 'margit_collaboration.merge_operations'::regclass AND attnum > 0 AND NOT attisdropped
	AND attname <> 'created_at'`), settle)...)
	exec(documented("GRANT UPDATE (state) ON margit_collaboration.merge_operations"))
	wantMissing("grants to recover merges")
	wantReserve("grants to recover merges", "false")

	// Each of these alone stops a settlement. The blocks that the guide names for it
	// restore the grant and give the role nothing beyond recovery.
	for missing, tt := range map[string]struct {
		revoke string
		blocks []string
	}{
		settle: {"UPDATE (state) ON margit_collaboration.merge_operations", []string{"GRANT UPDATE (state) ON margit_collaboration.merge_operations"}},
		"column pull_requests.state UPDATE": {
			"UPDATE (state) ON margit_collaboration.pull_requests",
			[]string{"reviewer_listings TO forge_serve", "GRANT INSERT (created_at)"},
		},
		"schema margit_collaboration USAGE": {"USAGE ON SCHEMA margit_collaboration", []string{"profiles TO forge_serve"}},
	} {
		exec("REVOKE " + tt.revoke + " FROM " + role)
		wantMissing("without "+missing, missing)
		for _, block := range tt.blocks {
			exec(documented(block))
		}
		wantMissing("after the blocks for " + missing)
		wantNoExcess("after the blocks for " + missing)
	}

	// The administrator reserves the merge, because the role has no grant for it.
	actor := pulls.Actor{AccountID: testAccount, Subject: "oidc-0123456789abcdef0123456789abcdef:sentinel"}
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: otherAccount, Opener: actor, IdempotencyKey: "open", Title: "Add search",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("2", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, marker, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, state)
SELECT repository_id, pull_request_id, id, $1::text, author_account_id, author_subject,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, 'published'
FROM margit_collaboration.pull_request_versions`, "initial-"+testAccount)
	op, err := pulls.ReserveMerge(t.Context(), db, pulls.MergeRequest{
		Version: pulls.VersionRef{RepositoryID: otherAccount, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Actor:   actor, IdempotencyKey: "merge", Org: "acme", Repo: "app", ForgeClientID: "forge",
	})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)
	states := func() string {
		t.Helper()
		return strings.Join(queryStrings(t, db, `
SELECT m.state || ' ' || p.state FROM margit_collaboration.merge_operations m
JOIN margit_collaboration.pull_requests p ON p.repository_id = m.repository_id AND p.id = m.pull_request_id`), ", ")
	}

	dsn, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	storage := &receiptStorage{t: t, op: op, canceled: make(chan struct{}), release: make(chan struct{})}
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()
	defer close(storage.release)
	args := append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+srv.URL, "-database-dsn-file="+writeFile(t, u.String()),
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)), "-recover-merges")

	_, stop := startForge(t, args)
	select {
	case <-storage.canceled:
	case <-time.After(30 * time.Second):
		t.Fatal("no cancellation")
	}
	stopping := time.Now()
	first := stop()
	if took := time.Since(stopping); took > 5*time.Second {
		t.Errorf("serve took %s to stop during a cancellation", took)
	}
	storage.want("first forge", "get cancel")
	if got := states(); got != "pending merging" {
		t.Errorf("after the first forge: %q, want the merge pending", got)
	}

	exec(documented("GRANT SELECT (merge_operation_id)"))
	wantReserve("grants to merge", "true")
	for _, block := range []string{
		"reviewer_listings TO forge_serve", "GRANT INSERT (created_at)",
		"GRANT UPDATE (state) ON margit_collaboration.merge_operations",
		"BEGIN;\nREVOKE INSERT ON margit_collaboration.merge_operations",
	} {
		exec(documented(block))
	}
	wantReserve("only the grants to recover merges kept", "false")
	wantMissing("only the grants to recover merges kept")
	wantNoExcess("only the grants to recover merges kept")

	_, stop = startForge(t, args)
	const settled = "cancelled open" //nolint:misspell // The receipt's spelling.
	for deadline := time.Now().Add(30 * time.Second); states() != settled; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the rows are %q, want %q", states(), settled)
		}
	}
	second := stop()
	storage.want("second forge", "get")

	for _, log := range []string{first, second} {
		wantNoSecrets(t, log)
		for _, s := range []string{password, op.Binding.OperationId, op.Binding.PullRequestId, op.Binding.RequestDigest, op.Binding.Marker, op.Binding.SourceOid, "refs/heads"} {
			if strings.Contains(log, s) {
				t.Errorf("%q in the log:\n%s", s, log)
			}
		}
	}
}

// lostMergeStorage commits the first merge and loses its reply. Everything else but the
// receipt of that merge goes to rest.
type lostMergeStorage struct {
	t    *testing.T
	rest http.Handler

	mu    sync.Mutex
	sends []map[string]any // the bindings
}

func (s *lostMergeStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const merges = "/-/api/v1/repos/acme/app/review/merges"
	if r.URL.Path != merges && !strings.HasPrefix(r.URL.Path, merges+"/") {
		s.rest.ServeHTTP(w, r)
		return
	}

	// Only the send is the person's. Recovery has no token.
	token := ""
	if r.Method == http.MethodPost {
		token = "Bearer " + registerToken
	}
	if r.Header.Get("Authorization") != token || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
		s.t.Errorf("%s %s: wrong credentials", r.Method, r.URL.Path)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPost {
		var binding map[string]any
		if err := json.UnmarshalRead(r.Body, &binding); err != nil {
			s.t.Error(err)
		}
		s.sends = append(s.sends, binding)
		panic(http.ErrAbortHandler)
	}
	if len(s.sends) == 0 {
		// Recovery can find the reservation before the merge is here.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.MarshalWrite(w, map[string]string{"message": "sentinel", "request_id": otherAccount, "code": client.CodeReceiptNotFound})
		return
	}
	writeJSON(w, map[string]any{
		"binding": s.sends[0], "outcome": "committed", "seq": 7,
		"entry_key": "repos/" + reviewerRepo + "/wal/00000000000000000007-01JW0000000000000000000001",
	})
}

// With both flags on, serve settles a merge by itself after storage committed it and the
// reply was lost. Nothing in the test calls recovery or repeats the request before that.
func TestServeAPIMergeLostReply(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	storage := &lostMergeStorage{t: t, rest: &registerStorage{t: t, registered: map[any]map[string]any{}}}
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()
	base, stop := startForge(t, append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+srv.URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)),
		"-recover-merges", "-api-merges"))

	post := func(path, key, body string, want int) (got struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Version struct {
			ID string `json:"id"`
		} `json:"version"`
	},
	) {
		t.Helper()
		status, text := sendAPI(t, base, apiRequest{
			method: http.MethodPost, path: path, tok: registerToken, body: body,
			header: map[string]string{"Idempotency-Key": key, "Margit-Write-Intent": pulls.WriteIntent(csrfKey, testAccount, reviewerRepo)},
		})
		if status != want {
			t.Fatalf("%s: status %d, want %d: %s", path, status, want, text)
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	pr := post("/pulls", "open", `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`, http.StatusCreated)
	path, body := "/pulls/"+pr.ID+"/merge", `{"version_id":"`+pr.Version.ID+`"}`
	post(path, "merge", body, http.StatusServiceUnavailable)

	const settled = "committed merged"
	states := func() string {
		return strings.Join(queryStrings(t, db, `
SELECT m.state || ' ' || p.state FROM margit_collaboration.merge_operations m
JOIN margit_collaboration.pull_requests p ON p.repository_id = m.repository_id AND p.id = m.pull_request_id`), ", ")
	}
	for deadline := time.Now().Add(30 * time.Second); states() != settled; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the rows are %q, want %q", states(), settled)
		}
	}

	if got := post(path, "merge", body, http.StatusOK); got.ID != pr.ID || got.State != "merged" {
		t.Errorf("retry: got %+v, want %s merged", got, pr.ID)
	}
	wantNoSecrets(t, stop())
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if len(storage.sends) != 1 {
		t.Errorf("%d merges sent, want 1", len(storage.sends))
	}
}
