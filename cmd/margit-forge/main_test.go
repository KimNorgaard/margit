package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestUsage(t *testing.T) {
	const url = "-storage-url=https://git.example.com"
	tests := []struct {
		args []string
		want string
	}{
		{nil, "usage: margit-forge serve"},
		{[]string{"nope"}, "usage: margit-forge serve"},
		{[]string{"serve"}, "-storage-url is required"},
		{[]string{"serve", url, "extra"}, "unexpected argument\n"},
		{[]string{"serve", url, "-nope"}, "unknown flag"},
		{[]string{"serve", "--help"}, "  -storage-url URL"},
		{[]string{"serve", url, "-clone-url=http://git.example.com"}, "-clone-url must be https://"},
	}
	for _, tt := range tests {
		var out strings.Builder
		if err := run(t.Context(), tt.args, io.Discard, &out); !errors.Is(err, errUsage) {
			t.Errorf("%v: err %v, want errUsage", tt.args, err)
		}
		if !strings.Contains(out.String(), tt.want) {
			t.Errorf("%v: no %q in %q", tt.args, tt.want, out.String())
		}
	}
}

func TestVersion(t *testing.T) {
	var out strings.Builder
	if err := run(t.Context(), []string{"version"}, &out, io.Discard); err != nil || !strings.HasPrefix(out.String(), "margit-forge ") {
		t.Errorf("err %v, output %q", err, out.String())
	}
}

func TestCheckURL(t *testing.T) {
	for _, v := range []string{
		"https://git.example.com", "https://git.example.com:8443/", "https://[::1]:8080",
	} {
		if msg := checkURL("storage-url", v); msg != "" {
			t.Errorf("%s: %s", v, msg)
		}
	}
	for _, v := range []string{
		"", "git.example.com", "https://", "http://127.0.0.1:8080", "http://localhost:8080", "http://git.example.com", "http://localhost.example.com", "ftp://localhost",
		"https://user:pw@git.example.com", "https://git.example.com/sub", "https://git.example.com?", "https://git.example.com?a=b",
		"https://git.example.com#", "://",
	} {
		if checkURL("storage-url", v) == "" {
			t.Errorf("%q is accepted", v)
		}
	}
}

func TestCloneOrigin(t *testing.T) {
	const public = "https://git.example.com"
	for flag, want := range map[string]string{"": public, "https://Clone.example.com:443/": "https://clone.example.com", "https://[::1]:8443": "https://[::1]:8443"} {
		if got, err := cloneOrigin(flag, public); err != nil || got != want {
			t.Errorf("%q: %q, %v, want %q", flag, got, err, want)
		}
	}
	if got, err := cloneOrigin("https://git.example.com/sub", public); err == nil {
		t.Errorf("a path is accepted as %q", got)
	}
}

// orgStorage returns the URL of a storage server whose only repository is org/app, and
// makes run trust it.
func orgStorage(t *testing.T, org string) string {
	t.Helper()
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/-/api/v1/orgs/"+org+"/repos" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"repositories":[{"id":"01J","org":"`+org+`","name":"app","visibility":"public","default_branch":"refs/heads/main"}]}`)
	}))
	t.Cleanup(storage.Close)
	// Trust only the test store certificate in the default client used by run.
	old := http.DefaultTransport
	http.DefaultTransport = storage.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	return storage.URL
}

func TestServe(t *testing.T) {
	storageURL := orgStorage(t, "acme")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs, stderr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"serve", "-listen=127.0.0.1:0", "-storage-url=" + storageURL}, io.Discard, stderr)
		_ = stderr.CloseWithError(err)
		done <- err
	}()

	sc := bufio.NewScanner(logs)
	if !sc.Scan() {
		t.Fatalf("no log line: %v", sc.Err())
	}
	go func() { _, _ = io.Copy(io.Discard, logs) }()
	var line struct {
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+line.Addr+"/acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `href="/acme/app"`) {
		t.Errorf("status %d, err %v:\n%s", resp.StatusCode, err, body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve didn't stop")
	}
}
