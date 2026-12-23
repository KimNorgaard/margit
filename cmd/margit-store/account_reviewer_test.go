package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestReviewerSecretFlags(t *testing.T) {
	off := oidcArgs(t, "http://127.0.0.1:1")
	base := accountServeArgs(t, "http://127.0.0.1:1")
	both := slices.Clip(append(base, "-reviewer-secret-file=current", "-previous-reviewer-secret-file=previous"))
	for name, args := range map[string][]string{
		"accounts off":       off,
		"no secret":          base,
		"both":               both,
		"no previous secret": set(both, "previous-reviewer-secret-file", ""),
		"no browser sessions": set(set(both, "oidc-forge-client-id", ""),
			"session-secret-file", ""),
	} {
		if _, err := parseFlags(args, io.Discard); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	const needsPin = "the -reviewer-secret-file flags need -account-pin-file"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"secret without pin":          {slices.Concat(off, []string{"-reviewer-secret-file=current"}), needsPin},
		"empty secret without pin":    {slices.Concat(off, []string{"-reviewer-secret-file="}), needsPin},
		"previous secret without pin": {slices.Concat(off, []string{"-previous-reviewer-secret-file=previous"}), needsPin},
		"previous secret alone":       {set(both, "reviewer-secret-file", ""), "-previous-reviewer-secret-file needs -reviewer-secret-file"},
	} {
		var stderr strings.Builder
		if _, err := parseFlags(tc.args, &stderr); !errors.Is(err, errUsage) || !strings.HasPrefix(stderr.String(), tc.want) {
			first, _, _ := strings.Cut(stderr.String(), "\n")
			t.Errorf("%s: %v, %q, want errUsage and %q", name, err, first, tc.want)
		}
	}
}

// A bad or reused secret stops the pod before it uses the network.
func TestReviewerSecretFiles(t *testing.T) {
	base := slices.Clip(append(accountServeArgs(t, "http://127.0.0.1:1"), "-previous-session-secret-file="+writeFile(t, "secret", forgeSecret(2))))
	load := func(args ...string) ([][]byte, error) {
		t.Helper()
		c, err := parseFlags(append(base, args...), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		_, _, setup, _, err := loadLocal(c)
		return setup.reviewerSecrets, err
	}
	file := func(s string) string { return writeFile(t, "reviewer", s) }
	current, previous := file(forgeSecret(3)+"\n"), file(forgeSecret(4))

	for name, tc := range map[string]struct {
		args []string
		want []byte
	}{
		"none": {},
		"one":  {[]string{"-reviewer-secret-file=" + current}, []byte{3}},
		"two":  {[]string{"-reviewer-secret-file=" + current, "-previous-reviewer-secret-file=" + previous}, []byte{3, 4}},
	} {
		got, err := load(tc.args...)
		if err != nil || len(got) != len(tc.want) {
			t.Errorf("%s: %d secrets, %v, want %d", name, len(got), err, len(tc.want))
			continue
		}
		for i, c := range tc.want {
			if !bytes.Equal(got[i], bytes.Repeat([]byte{c}, 32)) {
				t.Errorf("%s: secret %d isn't the one in its file", name, i)
			}
		}
	}

	const weak = "hunter2-hunter2"
	encoded := "-oidc-client-secret-file=" + file(forgeSecret(5)+"\n")
	raw := "-oidc-client-secret-file=" + file(strings.Repeat("r", 32)+"\n")
	for name, tc := range map[string]struct {
		file         string
		clientSecret string
		want         string
	}{
		"missing":                    {filepath.Join(t.TempDir(), "missing"), encoded, "reviewer secret"},
		"empty":                      {file("\n"), encoded, "reviewer secret"},
		"weak":                       {file(weak), encoded, "reviewer secret"},
		"session secret":             {file(forgeSecret(1) + "\n"), encoded, errReviewerSecretReused.Error()},
		"previous session secret":    {file(forgeSecret(2)), encoded, errReviewerSecretReused.Error()},
		"OIDC client secret":         {file(forgeSecret(5)), encoded, errReviewerSecretReused.Error()},
		"OIDC client secret's bytes": {file(forgeSecret('r')), raw, errReviewerSecretReused.Error()},
	} {
		for position, args := range map[string][]string{
			"current":  {"-reviewer-secret-file=" + tc.file},
			"previous": {"-reviewer-secret-file=" + current, "-previous-reviewer-secret-file=" + tc.file},
		} {
			got, err := load(append(args, tc.clientSecret)...)
			if err == nil || got != nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), weak) {
				t.Errorf("%s, %s: %d secrets, %v, want %q without the secret", name, position, len(got), err, tc.want)
			}
		}
	}
}

// The active accounts route answers from the pod's real directory, and only for
// the reviewer secrets.
func TestServeActiveAccounts(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	repo := createApp(t, live)
	alice := bindAlice(t, b)
	r, err := accounts.NewResolver(served(t, b), accounts.ModeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := r.Preprovision(t.Context(), b.config.Issuer, "bob")
	if err != nil {
		t.Fatal(err)
	}
	suspendAccount(t, b, live, bob)
	ids := []string{bob, alice, ulid.New(time.Now())}
	tok, _ := accountToken(t, authn.HumanSubject(idp.URL, "alice"), time.Now(), "acme/app:write")

	on := func(f *authSetup) {
		if err := f.useAccounts(t.Context(), b, accounts.ModeRestricted); err != nil {
			t.Fatal(err)
		}
	}
	pod := func(setup func(*authSetup), secrets ...byte) *client.Client {
		srv := policyPod(t, idp, live, podOptions{log: slog.New(slog.DiscardHandler), setup: func(f *authSetup) {
			setup(f)
			for _, c := range secrets {
				f.reviewerSecrets = append(f.reviewerSecrets, bytes.Repeat([]byte{c}, 32))
			}
		}})
		return client.New(srv.URL, nil, srv.Client()).WithToken(tok)
	}

	rotating := pod(on, 3, 4)
	for _, c := range []byte{3, 4} {
		got, err := rotating.ActiveAccounts(t.Context(), "acme", "app", forgeSecret(c), ids)
		if err != nil {
			t.Errorf("secret %d: %v", c, err)
			continue
		}
		if got.RepositoryId != repo || !slices.Equal(got.AccountIds, []string{alice}) {
			t.Errorf("secret %d: %+v, want repository %s and account %s", c, got, repo, alice)
		}
	}

	refused := func(name string, c *client.Client, secret byte) {
		t.Helper()
		got, err := c.ActiveAccounts(t.Context(), "acme", "app", forgeSecret(secret), ids)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != http.StatusForbidden || e.Code != client.CodeInvalidReviewerClient {
			t.Errorf("%s: %+v, %v, want 403 with %s", name, got, err, client.CodeInvalidReviewerClient)
		}
	}
	refused("session secret", rotating, 1)
	refused("replaced secret", pod(on, 4), 3)
	refused("no secret configured", pod(on), 3)

	// Without a decision from the directory there is no list, not even an empty one.
	undecided := func(name string, c *client.Client) {
		t.Helper()
		if got, err := c.ActiveAccounts(t.Context(), "acme", "app", forgeSecret(3), ids); status(err) != http.StatusInternalServerError {
			t.Errorf("%s: %+v, %v, want 500", name, got, err)
		}
	}
	undecided("pin mismatch", pod((*authSetup).closeAccounts, 3))
	cold := pod(on, 3)
	live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(errors.New("store down"))})
	undecided("directory down", cold)
}
