package main

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestMain lets the test binary act as docker-credential-test.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "docker-credential-test" {
		os.Exit(fakeHelper(os.Stdin, os.Stdout, os.Args[1:])) //nolint:forbidigo // the test binary is the helper process here
	}
	m.Run()
}

// fakeHelper is a Docker credential helper that keeps its secrets in
// $FAKE_HELPER_DIR/secrets.json and fails the operation in $FAKE_HELPER_FAIL.
func fakeHelper(stdin io.Reader, stdout io.Writer, args []string) int {
	if len(args) != 1 {
		return 2
	}
	op := args[0]
	if os.Getenv("FAKE_HELPER_FAIL") == op {
		_, _ = fmt.Fprintln(stdout, "boom")
		return 1
	}
	path := filepath.Join(os.Getenv("FAKE_HELPER_DIR"), "secrets.json")
	secrets := map[string]map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(b, &secrets) != nil {
			return 3
		}
	}
	in, err := io.ReadAll(stdin)
	if err != nil {
		return 3
	}
	switch op {
	case "store":
		var c map[string]string
		if json.Unmarshal(in, &c) != nil {
			return 3
		}
		secrets[c["ServerURL"]] = c
	case "get", "erase":
		c, ok := secrets[string(in)]
		if !ok {
			_, _ = fmt.Fprintln(stdout, "credentials not found in native keychain")
			return 1
		}
		if op == "get" {
			b, _ := json.Marshal(c)
			_, _ = fmt.Fprintln(stdout, string(b))
			if os.Getenv("FAKE_HELPER_FAIL_AFTER") == "get" {
				return 1
			}
			return 0
		}
		delete(secrets, string(in))
	default:
		return 2
	}
	b, _ := json.Marshal(secrets)
	if os.WriteFile(path, b, 0o600) != nil {
		return 3
	}
	return 0
}

// useFakeHelper puts docker-credential-test on PATH and returns its secrets
// file.
func useFakeHelper(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, data := t.TempDir(), t.TempDir()
	if err := os.Symlink(exe, filepath.Join(bin, "docker-credential-test")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_HELPER_DIR", data)
	return filepath.Join(data, "secrets.json")
}

// seedHelper puts a secret for host in the fake helper's file.
func seedHelper(t *testing.T, secrets, host string, sec secret) {
	t.Helper()
	sb, err := json.Marshal(sec)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]map[string]string{serverURL(host): {"ServerURL": serverURL(host), "Username": "margit", "Secret": string(sb)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secrets, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// testToken returns an unsigned margit token with the given claims.
func testToken(t *testing.T, subject string, expires time.Time, scopes ...string) string {
	t.Helper()
	return encodeToken(t, &margitv1.AccessToken{
		SchemaVersion: 1, Id: "01JF0000000000000000000000", Subject: subject, Scopes: scopes,
		ExpiresAt: timestamppb.New(expires),
	})
}

func encodeToken(t *testing.T, claims *margitv1.AccessToken) string {
	t.Helper()
	inner, err := proto.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := proto.Marshal(&margitv1.SignedToken{Token: inner, Mac: &margitv1.Signature{Algorithm: "hmac-sha384", KeyId: "k", Value: []byte("mac")}})
	if err != nil {
		t.Fatal(err)
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// writeHosts writes hosts.json under dir with mode 0600.
func writeHosts(t *testing.T, dir string, hosts map[string]*entry) {
	t.Helper()
	s := &store{dir: filepath.Join(dir, "margit")}
	if err := s.update(context.Background(), func(h *hostsFile) error { h.Hosts = hosts; return nil }); err != nil {
		t.Fatal(err)
	}
}

func readHosts(t *testing.T, dir string) map[string]*entry {
	t.Helper()
	h, err := (&store{dir: filepath.Join(dir, "margit")}).load()
	if err != nil {
		t.Fatal(err)
	}
	return h.Hosts
}

func TestStoreModes(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://a.example": {Token: "t"}})
	for path, want := range map[string]os.FileMode{
		filepath.Join(dir, "margit"):                    0o700 | os.ModeDir,
		filepath.Join(dir, "margit", "hosts.json"):      0o600,
		filepath.Join(dir, "margit", "hosts.json.lock"): 0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s: mode %v, want %v", path, fi.Mode(), want)
		}
	}
	if got := readHosts(t, dir)["https://a.example"]; got == nil || got.Token != "t" {
		t.Errorf("read back %+v", got)
	}
}

// TestStoreRefuses checks that a file the CLI can't trust fails every
// command and stays as it was.
func TestStoreRefuses(t *testing.T) {
	good := `{"hosts":{"https://a.example":{"credential_store":"","issuer":"","client_id":"","token_endpoint":"","token":"mgt_a","refresh_token":""}}}`
	for name, tt := range map[string]struct {
		mode    os.FileMode
		content string
	}{
		"group readable":  {0o640, good},
		"world readable":  {0o644, good},
		"group writable":  {0o620, good},
		"unknown field":   {0o600, strings.Replace(good, `"token":`, `"token2":"x","token":`, 1)},
		"truncated":       {0o600, good[:40]},
		"duplicate field": {0o600, strings.Replace(good, `"token":`, `"token":"x","token":`, 1)},
		"not JSON":        {0o600, "hosts"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "margit", "hosts.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tt.mode); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"auth", "status", "--host", "a.example"},
				{"auth", "logout", "--host", "a.example"},
				{"repo", "list", "acme", "--host", "a.example"},
			} {
				if code, _, errs := runIn(t, dir, nil, args...); code != 1 || !strings.Contains(errs, "hosts.json") {
					t.Errorf("%v: exit %d, stderr %q", args, code, errs)
				}
			}
			b, err := os.ReadFile(path)
			if err != nil || string(b) != tt.content {
				t.Errorf("file changed to %q, %v", b, err)
			}
		})
	}
}

// TestStoreLock checks that concurrent updates don't lose each other's
// changes.
func TestStoreLock(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := s.update(context.Background(), func(h *hostsFile) error {
				h.Hosts[fmt.Sprintf("https://h%d.example", i)] = &entry{}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	h, err := s.load()
	if err != nil || len(h.Hosts) != 20 {
		t.Errorf("%d hosts, %v", len(h.Hosts), err)
	}
}

func TestStatus(t *testing.T) {
	dir := t.TempDir()
	tok := testToken(t, "user:\x1b[2Jalice", time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), "acme/*:read", "acme/app:write")
	writeHosts(t, dir, map[string]*entry{"https://a.example": {Token: tok}})
	code, out, errs := runIn(t, dir, nil, "auth", "status")
	want := "host:     https://a.example\nsource:   " + filepath.Join(dir, "margit", "hosts.json") +
		"\nsubject:  user:[2Jalice\nscopes:   acme/*:read acme/app:write\nexpires:  2030-01-02T03:04:05Z\n"
	if code != 0 || out != want || errs != "" {
		t.Errorf("exit %d\nstdout %q\nwant   %q\nstderr %q", code, out, want, errs)
	}
	var s status
	code, out, _ = runIn(t, dir, nil, "auth", "status", "--json")
	if err := json.Unmarshal([]byte(out), &s); code != 0 || err != nil || s.Subject != "user:\x1b[2Jalice" || len(s.Scopes) != 2 {
		t.Errorf("--json: exit %d, %v, %q", code, err, out)
	}
}

func TestStatusFails(t *testing.T) {
	expired := testToken(t, "user:alice", time.Now().Add(-time.Minute))
	for name, e := range map[string]*entry{
		"expired":     {Token: expired},
		"no token":    {RefreshToken: "r"},
		"not a token": {Token: "mgt_!!"},
		"other kind":  {Token: "ghp_x"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeHosts(t, dir, map[string]*entry{"https://a.example": e})
			if code, _, errs := runIn(t, dir, nil, "auth", "status"); code != 1 || errs == "" {
				t.Errorf("exit %d, stderr %q", code, errs)
			}
		})
	}
	far := encodeToken(t, &margitv1.AccessToken{Subject: "user:a", ExpiresAt: &timestamppb.Timestamp{Seconds: 253402300800}})
	if _, err := decodeToken(far); err == nil {
		t.Error("an expiry after year 9999 decoded")
	}
	if code, _, errs := runIn(t, t.TempDir(), nil, "auth", "status", "--host", "a.example"); code != 1 || errs != "margit: not logged in to https://a.example: run margit auth login\n" {
		t.Errorf("no entry: exit %d, %q", code, errs)
	}
}

func TestEnvTokenIsNeverStored(t *testing.T) {
	dir := t.TempDir()
	tok := testToken(t, "serviceaccount:ci", time.Now().Add(time.Hour))
	code, out, _ := runIn(t, dir, map[string]string{"MARGIT_HOST": "a.example", "MARGIT_TOKEN": tok}, "auth", "status")
	if code != 0 || !strings.Contains(out, "source:   MARGIT_TOKEN") {
		t.Errorf("exit %d, %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "margit")); !os.IsNotExist(err) {
		t.Errorf("the config directory exists: %v", err)
	}
	// MARGIT_TOKEN is read without the store, so a damaged one doesn't matter.
	if err := os.MkdirAll(filepath.Join(dir, "margit"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "margit", "hosts.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runIn(t, dir, map[string]string{"MARGIT_HOST": "a.example", "MARGIT_TOKEN": tok}, "auth", "status"); code != 0 {
		t.Errorf("damaged store: exit %d, %q", code, errs)
	}
}

func TestHostChoice(t *testing.T) {
	tok := testToken(t, "user:alice", time.Now().Add(time.Hour))
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://a.example": {Token: tok}})
	if code, out, _ := runIn(t, dir, nil, "auth", "status"); code != 0 || !strings.Contains(out, "https://a.example") {
		t.Errorf("only host: exit %d, %q", code, out)
	}
	writeHosts(t, dir, map[string]*entry{"https://a.example": {Token: tok}, "https://b.example": {Token: tok}})
	if code, _, errs := runIn(t, dir, nil, "auth", "status"); code != 2 || !strings.Contains(errs, "several hosts") {
		t.Errorf("several hosts: exit %d, %q", code, errs)
	}
	if code, out, _ := runIn(t, dir, map[string]string{"MARGIT_HOST": "B.example:443"}, "auth", "status"); code != 0 || !strings.Contains(out, "https://b.example") {
		t.Errorf("MARGIT_HOST: exit %d, %q", code, out)
	}
	if code, _, _ := runIn(t, t.TempDir(), nil, "auth", "status"); code != 2 {
		t.Errorf("no hosts: exit %d", code)
	}
}

func TestLogout(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://a.example": {Token: "a"}, "https://b.example": {Token: "b"}})
	if code, _, errs := runIn(t, dir, nil, "auth", "logout", "--host", "a.example"); code != 0 || errs != "logged out of https://a.example\n" {
		t.Errorf("exit %d, %q", code, errs)
	}
	if h := readHosts(t, dir); len(h) != 1 || h["https://b.example"] == nil {
		t.Errorf("hosts %v", h)
	}
	if code, _, _ := runIn(t, dir, nil, "auth", "logout", "--host", "a.example"); code != 1 {
		t.Errorf("second logout: exit %d", code)
	}
}

func TestDockerHelper(t *testing.T) {
	secrets := useFakeHelper(t)
	ctx, d := context.Background(), dockerHelper("test")
	tok := testToken(t, "user:alice", time.Now().Add(time.Hour))
	seedHelper(t, secrets, "https://a.example", secret{tok, "r1"})
	if s, err := d.get(ctx, "https://a.example"); err != nil || s != (secret{tok, "r1"}) {
		t.Errorf("get: %+v, %v", s, err)
	}

	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://a.example": {CredentialStore: "test", Issuer: "https://idp.example"}})
	code, out, errs := runIn(t, dir, nil, "auth", "status")
	if code != 0 || !strings.Contains(out, "source:   docker-credential-test\n") {
		t.Errorf("status: exit %d, %q, %q", code, out, errs)
	}

	// A failed erase keeps the entry for another logout.
	t.Setenv("FAKE_HELPER_FAIL", "erase")
	if code, _, errs := runIn(t, dir, nil, "auth", "logout"); code != 1 || !strings.Contains(errs, "boom") {
		t.Errorf("failed logout: exit %d, %q", code, errs)
	}
	if readHosts(t, dir)["https://a.example"] == nil {
		t.Error("a failed erase removed the entry")
	}
	t.Setenv("FAKE_HELPER_FAIL", "")
	if code, _, errs := runIn(t, dir, nil, "auth", "logout"); code != 0 {
		t.Errorf("logout: exit %d, %q", code, errs)
	}
	if b, _ := os.ReadFile(secrets); strings.Contains(string(b), "a.example") {
		t.Errorf("logout left the secret: %s", b)
	}
	if len(readHosts(t, dir)) != 0 {
		t.Error("logout left the entry")
	}
	// An erase of a secret the helper doesn't hold succeeds.
	if err := d.erase(ctx, "https://a.example"); err != nil {
		t.Error(err)
	}
	if s, err := d.get(ctx, "https://a.example"); err != nil || s != (secret{}) {
		t.Errorf("get after erase: %+v, %v", s, err)
	}
}

func TestHelperName(t *testing.T) {
	for _, name := range []string{"../evil", "a/b", "", "-x", "Osx"} {
		if _, err := dockerHelper(name).get(context.Background(), "https://a.example"); err == nil || !strings.Contains(err.Error(), "not a helper name") {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestStoreLockCanceled(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.update(context.Background(), func(*hostsFile) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	// The holder writes hosts.json after its release, which must finish
	// before TempDir's cleanup.
	defer func() { close(release); <-done }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := s.update(ctx, func(*hostsFile) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("update while locked: %v", err)
	}
}

func TestStoredHostKey(t *testing.T) {
	for _, key := range []string{"http://git.example.com", "https://GIT.example.com", "https://a.example/\x1b[2J"} {
		dir := t.TempDir()
		writeHosts(t, dir, map[string]*entry{key: {Token: testToken(t, "user:a", time.Now().Add(time.Hour))}})
		if code, _, errs := runIn(t, dir, nil, "auth", "status"); code != 1 || !strings.Contains(errs, "not a host key") {
			t.Errorf("%q: exit %d, %q", key, code, errs)
		}
	}
}

func TestHelperErrorHidesSecret(t *testing.T) {
	seedHelper(t, useFakeHelper(t), "https://a.example", secret{"mgt_secret", "refresh_secret"})
	t.Setenv("FAKE_HELPER_FAIL_AFTER", "get")
	_, err := dockerHelper("test").get(context.Background(), "https://a.example")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("get: %v", err)
	}
}

func TestHelperSecretUnknownField(t *testing.T) {
	secrets := useFakeHelper(t)
	b, _ := json.Marshal(map[string]map[string]string{"https://a.example/-/margit-cli": {"Secret": `{"token":"t","refresh_token":"r","new":"x"}`}})
	if err := os.WriteFile(secrets, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dockerHelper("test").get(context.Background(), "https://a.example"); err == nil {
		t.Error("a secret with an unknown field was read")
	}
}
