package main

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
)

// clientsJSON is a client file whose one client has the secret s.
func clientsJSON(s string) string {
	return fmt.Sprintf(`{"clients": [{"id": "forge", "secret_sha384": ["%x"], "repositories": [%q]}]}`, sha512.Sum384([]byte(s)), markerRepo)
}

func TestForgeClientsFlag(t *testing.T) {
	args := oidcArgs(t, "http://127.0.0.1:1")
	c, err := parseFlags(args, io.Discard)
	if err != nil || c.forgeClients != nil {
		t.Errorf("without the flag: %v, %v, want no clients", c.forgeClients, err)
	}
	args = append(args, "-forge-clients-file="+writeFile(t, "clients", clientsJSON(strings.Repeat("\x07", 32))))
	if c, err = parseFlags(args, io.Discard); err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	h.Set(forgeclient.Header, "forge:"+forgeSecret(7))
	if id, err := c.forgeClients.Authenticate(h, markerRepo); err != nil || id != "forge" {
		t.Errorf("the client in the file: %q, %v", id, err)
	}
}

// A bad client file fails before the store sees a request, and the error quotes
// nothing from it.
func TestServeBadForgeClients(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	const secret = "synthetic-secret-value"
	good := clientsJSON("x")
	for name, tc := range map[string]struct{ path, want string }{
		"missing":   {filepath.Join(t.TempDir(), "missing"), "read -forge-clients-file"},
		"directory": {t.TempDir(), "cannot read -forge-clients-file"},
		"too large": {writeFile(t, "clients", good+strings.Repeat(" ", maxForgeClients)), "over 1048576 bytes"},
		"malformed": {writeFile(t, "clients", `{"`+secret+`": "`+secret+`"}`), forgeclient.ErrConfig.Error()},
	} {
		err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0", "-forge-clients-file=" + tc.path}, oidcArgs(t, srv.URL)...), io.Discard, io.Discard)
		if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v, want an error with %q and without the content", name, err, tc.want)
		}
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the client file check failed", n.Load())
	}
}

// No other secret of the pod may be that of a forge client.
func TestForgeClientSecretReused(t *testing.T) {
	raw := func(c byte) string { return strings.Repeat(string(rune(c)), 32) }
	base := append(accountServeArgs(t, "http://127.0.0.1:1"),
		"-previous-session-secret-file="+writeFile(t, "secret", forgeSecret(2)),
		"-reviewer-secret-file="+writeFile(t, "secret", forgeSecret(3)),
		"-previous-reviewer-secret-file="+writeFile(t, "secret", forgeSecret(4)))
	for name, tc := range map[string]struct {
		client string
		oidc   string
		want   error
	}{
		"own secret":                 {raw(6), forgeSecret(5), nil},
		"session secret":             {raw(1), forgeSecret(5), errForgeClientSecretReused},
		"previous session secret":    {raw(2), forgeSecret(5), errForgeClientSecretReused},
		"reviewer secret":            {raw(3), forgeSecret(5), errForgeClientSecretReused},
		"previous reviewer secret":   {raw(4), forgeSecret(5), errForgeClientSecretReused},
		"OIDC client secret":         {raw(5), forgeSecret(5), errForgeClientSecretReused},
		"OIDC client secret's bytes": {raw('r'), raw('r'), errForgeClientSecretReused},
	} {
		c, err := parseFlags(append(set(base, "oidc-client-secret-file", writeFile(t, "secret", tc.oidc+"\n")),
			"-forge-clients-file="+writeFile(t, "clients", clientsJSON(tc.client))), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, err = loadLocal(c); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
