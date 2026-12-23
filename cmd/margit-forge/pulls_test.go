package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReviewerSecretFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so these errors come before discovery.
	signIn := flags(authArgs(t, "https://127.0.0.1:1"))
	dsn := "-database-dsn-file=" + writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	secret := func(content string) string { return "-reviewer-secret-file=" + writeFile(t, content) }
	for name, tt := range map[string]struct {
		args  []string
		usage bool
		want  string
	}{
		"without database": {[]string{secret(keyText(4))}, true, "-reviewer-secret-file needs -database-dsn-file"},
		"missing file":     {[]string{dsn, "-reviewer-secret-file=" + filepath.Join(t.TempDir(), "missing")}, false, "reviewer secret: "},
		"malformed":        {[]string{dsn, secret("x")}, false, "reviewer secret: "},
		"session secret":   {[]string{dsn, secret(keyText(1))}, false, "must differ"},
		"login key":        {[]string{dsn, secret(keyText(2))}, false, "must differ"},
		"CSRF key":         {[]string{dsn, secret(keyText(3))}, false, "must differ"},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			args := append([]string{"serve", "-storage-url=https://git.example.com"}, signIn...)
			err := run(t.Context(), append(args, tt.args...), io.Discard, &out)
			if err == nil {
				t.Fatal("no error")
			}
			if text := out.String() + err.Error(); errors.Is(err, errUsage) != tt.usage || !strings.Contains(text, tt.want) {
				t.Errorf("got %q, want usage error %v and %q", text, tt.usage, tt.want)
			}
		})
	}
}

// Nothing listens on the DSN's port. The forge starts, the API answers 503 and
// the browser keeps working.
func TestServePullsWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") + " " + r.URL.Path {
		case "Bearer mgt_x /-/api/v1/caller":
			writeJSON(w, map[string]any{"kind": "human", "subject": "sentinel", "account_id": testAccount})
		case "Bearer mgt_x /-/api/v1/repos/acme/app":
			writeJSON(w, map[string]string{"id": otherAccount, "org": "acme", "name": "app", "visibility": "public", "default_branch": "refs/heads/main"})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer storage.Close()
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL,
		"-database-dsn-file="+writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable"))

	send := func(method, base, path, tok string) (status int, contentType string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		hc := &http.Client{Timeout: 10 * time.Second}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Content-Type")
	}
	get := func(base, path, tok string) (status int, contentType string) {
		t.Helper()
		return send(http.MethodGet, base, path, tok)
	}
	const (
		pulls = "/-/forge/v1/repos/acme/app/pulls"
		pull  = pulls + "/01JP0000000000000000000000"
	)

	base, stop := startForge(t, args)
	if status, _ := get(base, pull, "mgt_x"); status != http.StatusNotFound {
		t.Errorf("GET without the reviewer secret: status %d, want 404", status)
	}
	if status, _ := send(http.MethodPost, base, pulls, "mgt_x"); status != http.StatusMethodNotAllowed {
		t.Errorf("POST without the reviewer secret: status %d, want 405", status)
	}
	stop()

	base, stop = startForge(t, append(args, "-reviewer-secret-file="+writeFile(t, keyText(4))))
	if status, ct := get(base, pull, ""); status != http.StatusUnauthorized || ct != "application/json" {
		t.Errorf("without a token: status %d, %s, want 401 and JSON", status, ct)
	}
	if status, ct := get(base, pull, "mgt_x"); status != http.StatusServiceUnavailable || ct != "application/json" {
		t.Errorf("without the database: status %d, %s, want 503 and JSON", status, ct)
	}
	if status, ct := get(base, "/", ""); status != http.StatusOK || !strings.HasPrefix(ct, "text/html") {
		t.Errorf("home page: status %d, %s", status, ct)
	}
	wantCleanLog(t, stop())
}
