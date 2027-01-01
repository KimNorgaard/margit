package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/projector"
)

func TestProjectInput(t *testing.T) {
	for _, args := range [][]string{{"project"}, {"project", "-secret=sentinel"}, {"project", "-storage-url=http://example.org", "-token-file=sentinel", "-database-dsn-file=x", "-repository-id=" + testAccount, "acme/app"}} {
		var out strings.Builder
		if err := run(t.Context(), args, &out, &out); !errors.Is(err, errUsage) || strings.Contains(out.String(), "sentinel") {
			t.Fatalf("usage: %v %q", err, out.String())
		}
	}
	for _, bad := range []string{"", "mgt_", "mgt_!", "mgt_YQ\nYQ", "mgt_" + strings.Repeat("x", 4096)} {
		if _, err := projectToken(writeFile(t, bad)); err == nil {
			t.Error("accepted invalid token")
		}
	}
}

func TestProject(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	for _, cmd := range []string{"bootstrap", "bootstrap-projection"} {
		if out, err := runDatabase(t, cmd, "-database-dsn-file="+file); err != nil {
			t.Fatal(out)
		}
	}
	if _, err := db.ExecContext(t.Context(), `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, testAccount); err != nil {
		t.Fatal(err)
	}
	const token = "mgt_YWJj"
	var mode atomic.Int32
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("unexpected request")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m := mode.Load()
		if m == 0 {
			http.Error(w, "sentinel", http.StatusServiceUnavailable)
			return
		}
		entry := fmt.Sprintf(`{"repository_id":%q,"seq":1,"entry_id":%q,"push":{"updates":[{"ref_raw":"cmVmcy94","old_oid":"","new_oid":"%040x"}]}}`, testAccount, "v1:"+strings.Repeat(fmt.Sprint(m), 96), 1)
		switch r.URL.RequestURI() {
		case "/-/api/v1/repos/acme/app/wal?limit=1":
			entry = `{"entries":[` + entry + `]}`
		case "/-/api/v1/repos/acme/app/wal/1":
		default:
			t.Errorf("unexpected path %s", r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, entry)
	}))
	defer storage.Close()
	old := http.DefaultTransport
	http.DefaultTransport = storage.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	args := []string{"project", "-database-dsn-file=" + file, "-storage-url=" + storage.URL, "-repository-id=" + testAccount, "-token-file=" + writeFile(t, token+"\n"), "acme/app"}
	replay := func() error {
		t.Helper()
		var output strings.Builder
		err := run(t.Context(), args, &output, &output)
		text := output.String() + fmt.Sprint(err)
		if strings.Contains(text, "sentinel") || strings.Contains(text, token) {
			t.Fatal("command echoed sensitive content")
		}
		return err
	}
	if err := replay(); err == nil {
		t.Fatal("accepted unavailable storage")
	}
	mode.Store(1)
	for range 2 {
		if err := replay(); err != nil {
			t.Fatal(err)
		}
	}
	mode.Store(2)
	if err := replay(); !errors.Is(err, projector.ErrBlocked) {
		t.Fatalf("changed history: %v", err)
	}
	var state string
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT state,(SELECT count(*) FROM margit_projection.ref_updates) FROM margit_projection.control`).Scan(&state, &count); err != nil || state != "blocked" || count != 1 {
		t.Fatalf("state=%s updates=%d err=%v", state, count, err)
	}
}
