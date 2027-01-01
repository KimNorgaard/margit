package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/profiles"
	"github.com/KimNorgaard/margit/internal/transport/webui"
)

const (
	testAccount  = "01JF0000000000000000000000"
	otherAccount = "01JF0000000000000000000001"
)

func mustOpenProfiles(t *testing.T, c profileConfig) *profileStore {
	t.Helper()
	p, err := openProfiles(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.db.Close() })
	return p
}

func TestOpenProfilesOff(t *testing.T) {
	if p, err := openProfiles(profileConfig{}); p != nil || err != nil {
		t.Errorf("got %v, %v, want profiles off", p, err)
	}
}

func TestReadProfilesOpensNoHandle(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	c := profileConfig{dsnFile: writeFile(t, "postgres://forge:database-password@127.0.0.1:1/forge?sslmode=disable")}

	// The bubble fails the test if a goroutine is still blocked when it ends, as
	// that of an open handle is.
	synctest.Test(t, func(t *testing.T) {
		handles, cfg, err := readProfiles(c)
		if err != nil || handles == nil || cfg == nil || cfg.Password != "database-password" {
			t.Errorf("handles %v, config %v, err %v, want both and the password", handles != nil, cfg != nil, err)
		}
	})
}

func TestOpenProfilesRefuses(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	dsn := writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	for name, tt := range map[string]struct {
		config profileConfig
		want   string
	}{
		"claim without DSN":      {profileConfig{claim: "name"}, "need a database"},
		"format without DSN":     {profileConfig{format: profiles.Full}, "need a database"},
		"reserved without DSN":   {profileConfig{reserved: []string{"ops"}}, "need a database"},
		"assign without DSN":     {profileConfig{assign: true}, "need a database"},
		"format without claim":   {profileConfig{dsnFile: dsn, format: profiles.Full}, "need a handle claim"},
		"reserved without claim": {profileConfig{dsnFile: dsn, reserved: []string{"ops"}}, "need a handle claim"},
		"claim without format":   {profileConfig{dsnFile: dsn, claim: "name"}, "needs -profile-handle-format"},
		"bad reserved name":      {profileConfig{dsnFile: dsn, claim: "name", format: profiles.Full, reserved: []string{"--"}}, "can't be a handle"},
		"missing file":           {profileConfig{dsnFile: filepath.Join(t.TempDir(), "sentinel")}, "no such file"},
		"DSN as file":            {profileConfig{dsnFile: "postgres://sentinel:sentinel@127.0.0.1/sentinel"}, "no such file"},
		"unsafe DSN":             {profileConfig{dsnFile: writeFile(t, "postgres://sentinel:sentinel@db.example.com/sentinel")}, "sslmode=verify-full"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := openProfiles(tt.config)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "sentinel") {
				t.Errorf("got %q, want %q and no sentinel", err, tt.want)
			}
		})
	}
}

// Nothing listens on the DSN's port, so a connection attempt fails.
func TestOpenProfilesWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	c := profileConfig{dsnFile: writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")}

	off := mustOpenProfiles(t, c)
	if got, err := off.assign(t.Context(), testAccount, nil); !errors.Is(err, errAssignmentOff) {
		t.Errorf("assign while off: got %q, %v, want errAssignmentOff", got, err)
	}
	if got, err := off.lookup(t.Context(), testAccount); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("lookup: got %q, %v, want an error that doesn't name the server", got, err)
	}
	var auth webui.Auth
	off.show(&auth)
	if got, err := auth.LookupProfiles(t.Context(), []string{testAccount}); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("LookupProfiles: got %v, %v, want an error that doesn't name the server", got, err)
	}

	c.assign = true
	on := mustOpenProfiles(t, c)
	if got, err := on.assign(t.Context(), testAccount, nil); err == nil || errors.Is(err, errAssignmentOff) {
		t.Errorf("assign: got %q, %v, want a connection error", got, err)
	}
	if n := on.db.Stats().MaxOpenConnections; n != profileMaxConns {
		t.Errorf("the pool allows %d connections, want %d", n, profileMaxConns)
	}
}

func TestProfileFlags(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so an error about a profile flag also shows
	// that the flags are checked before discovery.
	signIn := flags(authArgs(t, "https://127.0.0.1:1"))
	dsn := "-database-dsn-file=" + writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	for name, tt := range map[string]struct {
		args  []string
		usage bool
		want  string
	}{
		"without sign-in":      {[]string{dsn}, true, "-database-dsn-file needs sign-in"},
		"unknown format":       {append(slices.Clone(signIn), dsn, "-profile-handle-claim=email", "-profile-handle-format=Full"), true, "value for -profile-handle-format\n"},
		"empty format":         {append(slices.Clone(signIn), dsn, "-profile-handle-claim=email", "-profile-handle-format="), true, "value for -profile-handle-format\n"},
		"empty claim":          {append(slices.Clone(signIn), dsn, "-profile-handle-claim="), true, "value for -profile-handle-claim\n"},
		"claim with space":     {append(slices.Clone(signIn), dsn, "-profile-handle-claim=email ", "-profile-handle-format=full"), true, "value for -profile-handle-claim\n"},
		"bad switch":           {append(slices.Clone(signIn), dsn, "-profile-assign-handles=maybe"), true, "value for -profile-assign-handles\n"},
		"assign without DSN":   {append(slices.Clone(signIn), "-profile-assign-handles"), false, "need a database DSN file"},
		"claim without format": {append(slices.Clone(signIn), dsn, "-profile-handle-claim=email"), false, "needs -profile-handle-format"},
		"format without claim": {append(slices.Clone(signIn), dsn, "-profile-handle-format=full"), false, "need a handle claim"},
		"empty reserved name":  {append(slices.Clone(signIn), dsn, "-profile-handle-claim=email", "-profile-handle-format=full", "-profile-reserved-handles=ops,"), false, "can't be a handle"},
		"missing DSN file":     {append(slices.Clone(signIn), "-database-dsn-file="+filepath.Join(t.TempDir(), "missing")), false, "no such file"},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve", "-storage-url=https://git.example.com"}, tt.args...), io.Discard, &out)
			if err == nil {
				t.Fatal("no error")
			}
			text := out.String() + err.Error()
			if errors.Is(err, errUsage) != tt.usage || !strings.Contains(text, tt.want) || strings.Contains(text, "sentinel") {
				t.Errorf("got %q, want usage error %v, %q and no sentinel", text, tt.usage, tt.want)
			}
		})
	}
}

// profileStorage is a storage server that accepts every session, and binds the
// subjects of p to accounts.
func profileStorage(t *testing.T, p *fakeIdP, accounts map[string]string) *httptest.Server {
	t.Helper()
	issuer := sha256.Sum256([]byte(p.URL))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") + " " + r.URL.Path {
		case "Bearer " + keyText(1) + " /-/sessions":
			writeJSON(w, map[string]any{"id": "01J00000000000000000000000", "expires_at": time.Now().Add(8 * time.Hour)})
		case "Bearer " + keyText(1) + " /-/sessions/token":
			writeJSON(w, map[string]string{"token": registerToken})
		case "Bearer " + registerToken + " /-/api/v1/caller":
			p.mu.Lock()
			sub := fmt.Sprint(p.claims["sub"])
			p.mu.Unlock()
			writeJSON(w, map[string]any{"kind": "human", "subject": fmt.Sprintf("oidc-%x:%s", issuer[:16], sub), "account_id": accounts[sub]})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// wantSignIn signs in at base as sub and returns the session cookie.
func wantSignIn(t *testing.T, p *fakeIdP, base, sub, email string) *http.Cookie {
	t.Helper()
	p.mu.Lock()
	p.claims = map[string]any{"sub": sub, "email": email, "email_verified": true}
	p.mu.Unlock()

	hc := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var cookies []*http.Cookie
	get := func(target string) (status int, location string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+target, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cookies {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		cookies = resp.Cookies()
		return resp.StatusCode, resp.Header.Get("Location")
	}

	_, authURL := get("/-/login")
	code, q := p.approve(t, authURL)
	status, _ := get("/-/callback?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode())
	i := slices.IndexFunc(cookies, func(c *http.Cookie) bool {
		return c.Name == "__Host-margit-forge-session" && c.MaxAge > 0
	})
	if status != http.StatusSeeOther || i < 0 {
		t.Fatalf("sign-in of %s: status %d, session cookie %v", sub, status, i >= 0)
	}
	return cookies[i]
}

// wantProfile opens the profile page at base with a session and checks its
// status and that it contains want.
func wantProfile(t *testing.T, base string, session *http.Cookie, status int, want string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/-/profile", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status || !strings.Contains(string(body), want) || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("profile page: status %d, headers %v, want %d, no-store and %q in:\n%s", resp.StatusCode, resp.Header, status, want, body)
	}
}

// wantCleanLog checks that a forge's log names nobody and shows no DSN.
func wantCleanLog(t *testing.T, log string) {
	t.Helper()
	for _, s := range []string{"login-", "netic", "example.com", testAccount, otherAccount, "user-", "sentinel", "mgt_"} {
		if strings.Contains(log, s) {
			t.Errorf("%q in the log:\n%s", s, log)
		}
	}
}

// Nothing listens on the DSN's port, so the forge starts and signs people in
// without its database.
func TestServeProfilesWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	storage := profileStorage(t, p, map[string]string{"login-1": testAccount})
	dsn := writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	base, stop := startForge(t, append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL,
		"-database-dsn-file="+dsn, "-profile-assign-handles"))

	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	wantProfile(t, base, session, http.StatusServiceUnavailable, "Profile unavailable")
	log := stop()
	if !strings.Contains(log, "signed in without a profile") {
		t.Errorf("the outage isn't in the log:\n%s", log)
	}
	wantCleanLog(t, log)
}

func TestServeProfiles(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	p := newIdP(t)
	storage := profileStorage(t, p, map[string]string{"login-1": testAccount, "login-2": testAccount, "login-3": otherAccount})
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+storage.URL, "-oidc-scopes=openid,email",
		"-database-dsn-file="+file, "-profile-handle-claim=email", "-profile-handle-format=full")
	wantHandle := func(account, want string) {
		t.Helper()
		if got, err := profiles.Lookup(t.Context(), db, account); err != nil || got != want {
			t.Errorf("handle %q, %v, want %q", got, err, want)
		}
	}

	// Assignment is off by default, which is the mode for a restored database.
	base, stop := startForge(t, args)
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	wantProfile(t, base, session, http.StatusNotFound, "You have no profile.")
	if got, err := profiles.Lookup(t.Context(), db, testAccount); !errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("assignment off: got %q, %v, want ErrNotFound", got, err)
	}
	wantCleanLog(t, stop())

	base, stop = startForge(t, append(slices.Clone(args), "-profile-assign-handles"))
	wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	wantHandle(testAccount, "kn_netic_dk")
	wantSignIn(t, p, base, "login-1", "new@example.com")
	wantHandle(testAccount, "kn_netic_dk")
	session = wantSignIn(t, p, base, "login-2", "other@example.com")
	wantHandle(testAccount, "kn_netic_dk")
	wantProfile(t, base, session, http.StatusOK, "<dd>kn_netic_dk</dd>")

	// A stalled database delays the sign-in and the profile page by at most the
	// profile step's limit.
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), `LOCK TABLE margit_collaboration.profiles IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	wantProfile(t, base, session, http.StatusServiceUnavailable, "Profile unavailable")
	wantSignIn(t, p, base, "login-3", "kn@netic.dk")
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// The next sign-in tries again. The handle of its claim is taken.
	wantSignIn(t, p, base, "login-3", "kn@netic.dk")
	wantHandle(otherAccount, profiles.DefaultHandle(otherAccount))

	log := stop()
	if !strings.Contains(log, "timed out") {
		t.Errorf("the stalled database isn't in the log:\n%s", log)
	}
	wantCleanLog(t, log)

	// Existing handles stay readable when assignment is off again.
	base, stop = startForge(t, args)
	session = wantSignIn(t, p, base, "login-1", "new@example.com")
	wantProfile(t, base, session, http.StatusOK, "<dd>kn_netic_dk</dd>")
	wantCleanLog(t, stop())
}

func TestProfileSettings(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	_, file := newTestDatabase(t)
	claims := map[string]any{"email": "kn@netic.dk", "email_verified": true}
	c := profileConfig{dsnFile: file, claim: "email", format: profiles.Full, assign: true}

	// Neither opening the store nor using it creates the schema.
	on := mustOpenProfiles(t, c)
	if got, err := on.assign(t.Context(), testAccount, claims); !errors.Is(err, collabdb.ErrMissing) {
		t.Fatalf("before bootstrap: got %q, %v, want ErrMissing", got, err)
	}
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}

	c.reserved = []string{"KN"}
	c.format = profiles.LocalPart
	reserved := mustOpenProfiles(t, c)
	if got, err := reserved.assign(t.Context(), otherAccount, claims); err != nil || got != profiles.DefaultHandle(otherAccount) {
		t.Errorf("reserved handle: got %q, %v, want the default handle", got, err)
	}
	if got, err := on.assign(t.Context(), testAccount, claims); err != nil || got != "kn_netic_dk" {
		t.Errorf("assign: got %q, %v, want kn_netic_dk", got, err)
	}

	// With assignment off, existing profiles can be read and none is added.
	c.assign = false
	off := mustOpenProfiles(t, c)
	if got, err := profiles.Lookup(t.Context(), off.db, testAccount); err != nil || got != "kn_netic_dk" {
		t.Errorf("lookup while off: got %q, %v, want kn_netic_dk", got, err)
	}
	if got, err := off.lookupAll(t.Context(), []string{testAccount}); err != nil || got[testAccount] != "kn_netic_dk" {
		t.Errorf("lookupAll while off: got %v, %v, want kn_netic_dk", got, err)
	}
	const newAccount = "01JF0000000000000000000002"
	if got, err := off.assign(t.Context(), newAccount, claims); !errors.Is(err, errAssignmentOff) {
		t.Errorf("assign while off: got %q, %v, want errAssignmentOff", got, err)
	}
	if got, err := profiles.Lookup(t.Context(), off.db, newAccount); !errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("new account after assign while off: got %q, %v, want ErrNotFound", got, err)
	}
}
