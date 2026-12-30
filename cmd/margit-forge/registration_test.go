package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// The forge never starts without registration when it can't use the credential,
// and its message holds nothing of it.
func TestForgeCredentialFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so these errors come before discovery.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://git.example.com"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	args["reviewer-secret-file"] = writeFile(t, keyText(4))
	args["oidc-client-secret-file"] = writeFile(t, keyText(6)+"\n")
	credential := "forge:" + keyText(5)
	file := func(content string) string { return "-forge-credential-file=" + writeFile(t, content) }
	const malformed, reused = "-forge-credential-file: the file must hold", "-forge-credential-file: the secret must differ"
	for name, tt := range map[string]struct {
		flag    string
		without string // a flag of args to leave out
		usage   bool
		want    string
	}{
		"empty flag":            {"-forge-credential-file=", "", true, "-forge-credential-file must not be empty"},
		"empty without the API": {"-forge-credential-file=", "reviewer-secret-file", true, "-forge-credential-file must not be empty"},
		"without the API":       {file(credential), "reviewer-secret-file", true, "-forge-credential-file needs -reviewer-secret-file"},
		"missing file":          {"-forge-credential-file=" + filepath.Join(t.TempDir(), "missing"), "", false, "-forge-credential-file: no such file"},
		"credential as path":    {"-forge-credential-file=" + credential, "", false, "-forge-credential-file: no such file"},
		"directory":             {"-forge-credential-file=" + t.TempDir(), "", false, "-forge-credential-file: "},
		"empty file":            {file(""), "", false, malformed},
		"secret alone":          {file(keyText(5)), "", false, malformed},
		"no client ID":          {file(":" + keyText(5)), "", false, malformed},
		"client ID form":        {file("Forge:" + keyText(5)), "", false, malformed},
		"long client ID":        {file(strings.Repeat("a", 65) + ":" + keyText(5)), "", false, malformed},
		"space":                 {file("forge: " + keyText(5)), "", false, malformed},
		"short secret":          {file(credential[:len(credential)-1]), "", false, malformed},
		"padded secret":         {file(credential + "="), "", false, malformed},
		"two lines":             {file(credential + "\n" + credential + "\n"), "", false, malformed},
		"session secret":        {file("forge:" + keyText(1)), "", false, reused},
		"login key":             {file("forge:" + keyText(2)), "", false, reused},
		"CSRF key":              {file("forge:" + keyText(3)), "", false, reused},
		"reviewer secret":       {file("forge:" + keyText(4)), "", false, reused},
		"OIDC client secret":    {file("forge:" + keyText(6)), "", false, reused},
	} {
		t.Run(name, func(t *testing.T) {
			list := slices.DeleteFunc(flags(args), func(arg string) bool {
				return tt.without != "" && strings.HasPrefix(arg, "-"+tt.without+"=")
			})
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve", tt.flag}, list...), io.Discard, &out)
			if err == nil {
				t.Fatal("no error")
			}
			text := out.String() + err.Error()
			if errors.Is(err, errUsage) != tt.usage || !strings.Contains(text, tt.want) {
				t.Errorf("got %q, want usage error %v and %q", text, tt.usage, tt.want)
			}
			for n := range byte(6) {
				if strings.Contains(text, keyText(n+1)) {
					t.Errorf("a secret in %q", text)
				}
			}
		})
	}
}

func TestReadForgeCredential(t *testing.T) {
	secrets, err := config(authArgs(t, "https://127.0.0.1:1")).readSecrets()
	if err != nil {
		t.Fatal(err)
	}
	reviewer := [32]byte(bytes.Repeat([]byte{4}, 32))
	want := "forge-1:" + keyText(5)
	for _, end := range []string{"", "\n", "\r\n"} {
		if got, err := readForgeCredential(writeFile(t, want+end), reviewer, secrets, "database-password"); err != nil || got != want {
			t.Errorf("with the end %q: got %q, %v, want %q", end, got, err, want)
		}
	}
}

// The OIDC client secret goes to the identity provider, so the forge doesn't start
// when that file holds the forge's own secret in any form.
func TestForgeCredentialInOIDCSecret(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	for name, content := range map[string]string{
		"whole credential":         "forge:" + keyText(5) + "\n",
		"credential of another ID": "old-forge:" + keyText(5),
		"encoded secret":           keyText(5) + "\n",
		"decoded secret":           strings.Repeat("\x05", 32),
		"decoded secret and line":  strings.Repeat("\x05", 32) + "\n",
		"padded secret":            keyText(5) + "=",
	} {
		t.Run(name, func(t *testing.T) {
			args := authArgs(t, p.URL)
			args["storage-url"] = "https://git.example.com"
			args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
			args["reviewer-secret-file"] = writeFile(t, keyText(4))
			args["forge-credential-file"] = writeFile(t, "forge:"+keyText(5)+"\n")
			args["oidc-client-secret-file"] = writeFile(t, content)

			// A forge that starts anyway stops at once, without an error.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := run(ctx, append([]string{"serve", "-listen=127.0.0.1:0"}, flags(args)...), io.Discard, cancelWriter(cancel))
			if err == nil || !strings.Contains(err.Error(), "-forge-credential-file: the secret must differ") {
				t.Fatalf("got %v, want a refusal", err)
			}
			if strings.Contains(err.Error(), keyText(5)) {
				t.Errorf("the secret in %q", err)
			}
		})
	}
}

// The value in use lacks the last bytes of a decoded secret that ends in
// whitespace, and the rest of the secret must not reach the identity provider either.
func TestForgeCredentialInOIDCSecretWhitespace(t *testing.T) {
	reviewer := [32]byte(bytes.Repeat([]byte{4}, 32))
	for _, tail := range []string{" ", "\t", "\r", "\n", "\r\n", " \t\r\n"} {
		secret := strings.Repeat("\x05", 32-len(tail)) + tail
		credential := writeFile(t, "forge:"+b64.EncodeToString([]byte(secret))+"\n")
		for _, end := range []string{"", "\n", "\r\n"} {
			args := authArgs(t, "https://127.0.0.1:1")
			args["oidc-client-secret-file"] = writeFile(t, secret+end)
			secrets, err := config(args).readSecrets()
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.TrimSuffix(secret, tail); secrets.client != want {
				t.Errorf("tail %q, end %q: the client secret is %q, want %q", tail, end, secrets.client, want)
			}
			if _, err := readForgeCredential(credential, reviewer, secrets, ""); err == nil || !strings.Contains(err.Error(), "the secret must differ") {
				t.Errorf("tail %q, end %q: got %v, want a refusal", tail, end, err)
			}
		}
	}
}

// The password counts as the database gets it, after percent-decoding.
func TestForgeCredentialInDatabasePassword(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer or the database, so the refusal comes before
	// the forge connects to either.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://git.example.com"
	args["reviewer-secret-file"] = writeFile(t, keyText(4))
	args["forge-credential-file"] = writeFile(t, "forge:"+keyText(5)+"\n")
	for name, password := range map[string]string{
		"encoded secret":         keyText(5),
		"percent-encoded secret": fmt.Sprintf("%%%02X", keyText(5)[0]) + keyText(5)[1:],
		"whole credential":       "forge%3A" + keyText(5),
		"padded secret":          keyText(5) + "%3D",
		"decoded secret":         strings.Repeat("%05", 32),
	} {
		t.Run(name, func(t *testing.T) {
			args := maps.Clone(args)
			args["database-dsn-file"] = writeFile(t, "postgres://forge:"+password+"@127.0.0.1:1/forge?sslmode=disable\n")
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve"}, flags(args)...), io.Discard, &out)
			if err == nil || !strings.Contains(err.Error(), "-forge-credential-file: the secret must differ") {
				t.Fatalf("got %v, want a refusal", err)
			}
			text := out.String() + err.Error()
			for _, secret := range []string{password, keyText(5), strings.Repeat("\x05", 32)} {
				if strings.Contains(text, secret) {
					t.Errorf("a secret in %q", text)
				}
			}
		})
	}
}

// cancelWriter cancels a context at the first write, which is serve's log line
// that it listens.
type cancelWriter context.CancelFunc

func (c cancelWriter) Write(b []byte) (int, error) {
	c()
	return len(b), nil
}

// A mounted Secret can change between two reads, and the second value would escape
// the comparison with the other secrets.
func TestServeReadsSecretsOnce(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	args := authArgs(t, newIdP(t).URL)
	args["storage-url"] = "https://git.example.com"
	for name, content := range map[string]string{
		"database-dsn-file":       "postgres://forge:database-password@127.0.0.1:1/forge?sslmode=disable",
		"oidc-client-secret-file": "idp-client-secret",
		"session-secret-file":     keyText(1),
		"login-key-file":          keyText(2),
		"csrf-key-file":           keyText(3),
		"reviewer-secret-file":    keyText(4),
		"forge-credential-file":   "forge:" + keyText(5),
	} {
		args[name] = fileReadOnce(t, name, content)
	}
	_, stop := startForge(t, flags(args))
	stop()
}

// fileReadOnce returns a FIFO that gives content to its first reader. Later ones
// get nothing and fail the test.
func fileReadOnce(t *testing.T, name, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		written, closed := false, false
		for ; ctx.Err() == nil; time.Sleep(time.Millisecond) {
			// Without a reader, a nonblocking open for writing fails with ENXIO.
			f, err := os.OpenFile(file, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			switch {
			case errors.Is(err, syscall.ENXIO):
				closed = written
				continue
			case err != nil:
				t.Error(err)
				return
			case closed:
				t.Errorf("-%s is read again", name)
			case !written:
				if _, err := f.WriteString(content); err != nil {
					t.Error(err)
				}
				written = true
			}
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		}
		if !written {
			t.Errorf("-%s is never read", name)
		}
	}()
	return file
}

// registerToken is one that the client sends with a registration.
const registerToken = "mgt_xQ"

// registerStorage has the repository acme/app with review enabled, where the
// caller with registerToken can write.
type registerStorage struct {
	t *testing.T

	mu         sync.Mutex
	refuse     bool // the forge's credential
	sends      int
	registered map[any]map[string]any // by version ID
}

func (s *registerStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const (
		root    = "/-/api/v1/repos/acme/app"
		review  = root + "/review/pull-requests"
		subject = "oidc-0123456789abcdef0123456789abcdef:sentinel"
	)
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.MarshalWrite(w, map[string]string{"message": "sentinel", "request_id": reviewerRepo, "code": code}); err != nil {
			s.t.Error(err)
		}
	}
	registers := strings.HasPrefix(r.URL.Path, review)
	want := ""
	if registers {
		want = "forge:" + keyText(5)
	}
	if got := r.Header.Get("Margit-Forge-Client"); got != want {
		s.t.Errorf("%s got the forge credential %q, want %q", r.URL.Path, got, want)
	}
	if r.Header.Get("Authorization") != "Bearer "+registerToken {
		s.t.Errorf("%s got another token", r.URL.Path)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	oid := func(digit string) string { return strings.Repeat(digit, 40) }
	switch {
	case registers && s.refuse:
		s.sends++
		fail(http.StatusForbidden, client.CodeInvalidForgeClient)
	case registers && r.Method == http.MethodGet:
		reg, ok := s.registered[path.Base(r.URL.Path)]
		if !ok {
			fail(http.StatusNotFound, client.CodeNotRegistered)
			return
		}
		writeJSON(w, reg)
	case r.URL.Path == review:
		// A registration repeats every value of the request.
		var reg map[string]any
		if err := json.UnmarshalRead(r.Body, &reg); err != nil {
			s.t.Error(err)
		}
		maps.Copy(reg, map[string]any{
			"opener_account_id": testAccount, "opener_subject": subject, "first_version_id": reg["version_id"],
			"author_account_id": testAccount, "author_subject": subject,
			"source_ref": "refs/heads/topic", "target_ref": "refs/heads/main",
		})
		s.sends++
		s.registered[reg["version_id"]] = reg
		writeJSON(w, reg)
	case r.URL.Path == "/-/api/v1/caller":
		writeJSON(w, map[string]any{"kind": "human", "subject": subject, "account_id": testAccount})
	case r.URL.Path == root:
		writeJSON(w, map[string]string{"id": reviewerRepo, "org": "acme", "name": "app", "visibility": "public", "default_branch": "refs/heads/main"})
	case r.URL.Path == root+"/active-accounts":
		writeJSON(w, map[string]any{"repository_id": reviewerRepo, "account_ids": []string{}})
	case r.URL.Path == root+"/refs":
		writeJSON(w, map[string]any{"refs": []any{
			map[string]any{"name": "refs/heads/main", "name_raw": []byte("refs/heads/main"), "oid": oid("2")},
			map[string]any{"name": "refs/heads/topic", "name_raw": []byte("refs/heads/topic"), "oid": oid("1")},
		}})
	case r.URL.Path == root+"/compare":
		cmp := map[string]any{
			"base_oid": oid("2"), "head_oid": oid("1"), "merge_base": oid("2"), "ahead_by": 1, "behind_by": 0,
			"commits": []any{map[string]any{"oid": oid("1")}}, "files": []any{}, "truncated": false,
		}
		if r.URL.Query().Has("review") {
			cmp["review"] = map[string]string{"marker": "initial-" + testAccount}
		}
		writeJSON(w, cmp)
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// wantSends checks the requests to register since the last call, and sets whether
// storage refuses the forge from now on.
func (s *registerStorage) wantSends(name string, want int, refuse bool) {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sends != want {
		s.t.Errorf("%s: %d requests to register, want %d", name, s.sends, want)
	}
	s.sends, s.refuse = 0, refuse
}

// The forge registers only with the flag, and with only the documented grants.
func TestServeRegisters(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if got := queryStrings(t, db, `SELECT rolsuper::text FROM pg_roles WHERE rolname = current_user`); !slices.Equal(got, []string{"true"}) {
		t.Skip("creating a role needs a superuser")
	}
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query); err != nil {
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
	documented := func(text string) string { return strings.ReplaceAll(documentedSQL(t, text), "forge_serve", role) }
	grants, register := documented("reviewer_listings TO forge_serve"), documented("GRANT INSERT (created_at)")
	exec(documented("profiles TO forge_serve"))
	exec(grants)

	// excess runs the documented query with the given lines added.
	registerLines := documented("('pull_requests', 'INSERT', '{created_at}')")
	excess := func(lines string) []string {
		t.Helper()
		query := documented("has_column_privilege('forge_serve'")
		const first = "('schema_migrations', 'SELECT', '{*}'::text[]),\n"
		if !strings.Contains(query, first) {
			t.Fatalf("the documented query lacks %s", first)
		}
		query = strings.Replace(query, first, first+lines, 1)
		query = "SELECT object || ' ' || privilege FROM (" + strings.TrimSuffix(strings.TrimSpace(query), ";") + ") AS c"
		return queryStrings(t, db, query)
	}
	check := func(name, lines string, want ...string) {
		t.Helper()
		if got := excess(lines); !slices.Equal(got, want) {
			t.Errorf("%s: the documented query lists %q, want %q", name, got, want)
		}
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
	storage := &registerStorage{t: t, registered: map[any]map[string]any{}}
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()
	without := append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+srv.URL,
		"-database-dsn-file="+writeFile(t, u.String()), "-reviewer-secret-file="+writeFile(t, keyText(4)))
	with := append(slices.Clone(without), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)+"\n"))

	var base string
	send := func(r apiRequest, status int) (id string, eligible bool) {
		t.Helper()
		r.tok = registerToken
		got, body := sendAPI(t, base, r)
		if got != status {
			t.Fatalf("%s %s: status %d, want %d: %s", r.method, r.path, got, status, body)
		}
		var pr struct {
			ID       string `json:"id"`
			Eligible bool   `json:"independent_review_eligible"`
		}
		if err := json.Unmarshal([]byte(body), &pr); err != nil {
			t.Fatal(err)
		}
		return pr.ID, pr.Eligible
	}
	open := func(key string, status int) (id string, eligible bool) {
		t.Helper()
		return send(apiRequest{
			method: http.MethodPost, path: "/pulls",
			body: `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`,
			header: map[string]string{
				"Idempotency-Key": key, "Margit-Write-Intent": pulls.WriteIntent(csrfKey, testAccount, reviewerRepo),
			},
		}, status)
	}
	count := func(name, want string) {
		t.Helper()
		if got := queryStrings(t, db, `SELECT count(*)::text FROM margit_collaboration.pull_requests`); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: %s pull requests, want %s", name, got, want)
		}
	}
	stopClean := func(stop func() string) string {
		t.Helper()
		log := stop()
		wantCleanLog(t, log)
		if strings.Contains(log, keyText(4)) || strings.Contains(log, keyText(5)) {
			t.Errorf("a secret in the log:\n%s", log)
		}
		return log
	}

	base, stop := startForge(t, without)
	if _, eligible := open("without", http.StatusCreated); eligible {
		t.Error("eligible without the flag")
	}
	storage.wantSends("without the flag", 0, true)
	stopClean(stop)

	exec(register)
	check("grants to register", registerLines)

	// A forge that polls can read four merge columns without having the grants to merge.
	poll := documented("GRANT INSERT (automatic_source_seq)")
	unpoll := documented("REVOKE INSERT (automatic_source_seq)")
	pollLines := documented("('automatic_version_requests', 'SELECT'")
	exec(poll)
	check("automatic versions", registerLines+pollLines)
	exec(unpoll)
	check("automatic versions off", registerLines)
	exec("GRANT UPDATE (expected_version_id) ON margit_collaboration.pull_request_registrations TO " + role)
	check("another grant", registerLines, "column pull_request_registrations.expected_version_id UPDATE")
	exec("REVOKE UPDATE (expected_version_id) ON margit_collaboration.pull_request_registrations FROM " + role)

	// While storage refuses the forge, nothing is opened, not even unregistered.
	base, stop = startForge(t, with)
	open("refused", http.StatusServiceUnavailable)
	storage.wantSends("refused", 1, false)
	count("refused", "1")
	registered, eligible := open("refused", http.StatusCreated)
	if !eligible {
		t.Error("not eligible after the registration")
	}
	storage.wantSends("retry", 1, false)

	// The first block takes back a grant of the second one, so storage registers
	// the pull request and the forge can't publish it yet.
	exec(grants)
	open("block", http.StatusServiceUnavailable)
	storage.wantSends("without INSERT on created_at", 1, false)
	count("without INSERT on created_at", "2")
	exec(register)
	if _, eligible := open("block", http.StatusCreated); !eligible {
		t.Error("not eligible after both blocks")
	}
	storage.wantSends("both blocks", 0, false)
	if log := stopClean(stop); !strings.Contains(log, "status 403") || !strings.Contains(log, client.CodeInvalidForgeClient) {
		t.Errorf("no cause of the refusal in the log:\n%s", log)
	}

	base, stop = startForge(t, without)
	exec(documented("REVOKE INSERT (created_at)"))
	check("grants taken back", "")
	if _, eligible := send(apiRequest{method: http.MethodGet, path: "/pulls/" + registered}, http.StatusOK); !eligible {
		t.Error("a registered version isn't eligible after the flag is gone")
	}
	if _, eligible := open("off", http.StatusCreated); eligible {
		t.Error("eligible after the flag is gone")
	}
	storage.wantSends("flag gone", 0, false)
	stopClean(stop)

	// The block to merge adds only what its lines allow, and running the first block
	// again takes one of its grants back.
	merge := documented("GRANT SELECT (merge_operation_id)")
	mergeLines := registerLines + documented("('merge_operations', 'UPDATE', '{state}')")
	readsKey := func(name, want string) {
		t.Helper()
		if got := queryStrings(t, db, `
SELECT has_column_privilege($1, 'margit_collaboration.idempotency_keys', 'merge_operation_id', 'SELECT')::text`, role); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: SELECT on merge_operation_id is %q, want %s", name, got, want)
		}
	}
	exec(register)
	readsKey("grants to register", "false")
	exec(merge)
	check("grants to merge", mergeLines)
	readsKey("grants to merge", "true")
	exec("GRANT UPDATE (deadline) ON margit_collaboration.merge_operations TO " + role)
	check("another grant to merge", mergeLines, "column merge_operations.deadline UPDATE")
	exec("REVOKE UPDATE (deadline) ON margit_collaboration.merge_operations FROM " + role)
	exec(grants)
	readsKey("first block again", "false")
	exec(register)
	exec(merge)
	check("all blocks again", mergeLines)
	readsKey("all blocks again", "true")

	// Taking back only the grants to register leaves those to merge, which the query
	// without added lines shows.
	unregister := documented("REVOKE INSERT (created_at)")
	exec(unregister)
	left := excess("")
	for _, want := range []string{
		"column idempotency_keys.merge_operation_id SELECT", "column merge_operations.marker INSERT",
		"column merge_operations.marker SELECT", "column merge_operations.state UPDATE",
	} {
		if !slices.Contains(left, want) {
			t.Errorf("only the grants to register taken back: the documented query lists %q, want also %q", left, want)
		}
	}

	exec(register)
	exec(documented("REVOKE INSERT ON margit_collaboration.merge_operations"))
	if left := excess(registerLines); slices.ContainsFunc(left, func(s string) bool { return strings.HasSuffix(s, " INSERT") }) ||
		!slices.Contains(left, "column merge_operations.state UPDATE") {
		t.Errorf("new merges stopped: the documented query lists %q, want no INSERT but UPDATE of the state", left)
	}
	exec(documented("LOCK TABLE margit_collaboration.merge_operations"))
	check("grants to merge taken back", registerLines)

	// Either feature can stop while the other still needs the shared merge columns.
	exec(merge)
	exec(poll)
	check("poll and merge", mergeLines+pollLines)
	withoutShared, _, ok := strings.Cut(unpoll, "REVOKE SELECT (repository_id, pull_request_id, version_id, state)")
	if !ok {
		t.Fatal("no separate revoke of the shared columns")
	}
	exec(withoutShared + "COMMIT;")
	check("poll off, merge on", mergeLines)
	readsKey("poll off, merge on", "true")
	exec(poll)
	stopMerge := documented("LOCK TABLE margit_collaboration.merge_operations")
	stopMerge = strings.Replace(stopMerge, "-- GRANT SELECT", "GRANT SELECT", 1)
	exec(strings.Replace(stopMerge, "--   ON margit_collaboration.merge_operations", "  ON margit_collaboration.merge_operations", 1))
	check("merge off, poll on", registerLines+pollLines)
	if got := queryStrings(t, db, `SELECT has_column_privilege($1, 'margit_collaboration.merge_operations', 'state', 'SELECT')::text`, role); !slices.Equal(got, []string{"true"}) {
		t.Errorf("poll lost access to merge state: %q", got)
	}
	exec(unpoll)
	exec(unregister)
	check("all grants taken back", "")

	// A restore of a forge that neither registers nor merges runs only the first block.
	exec(grants)
	check("first block after all grants were taken back", "")
}
