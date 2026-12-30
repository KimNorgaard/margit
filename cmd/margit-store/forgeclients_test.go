package main

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

// clientsJSON is a client file whose one client has the secret s.
func clientsJSON(s string) string {
	return fmt.Sprintf(`{"clients": [{"id": "forge", "secret_sha384": ["%x"], "repositories": [%q]}]}`, sha512.Sum384([]byte(s)), markerRepo)
}

// withAutomatic returns the client file with list, which is JSON, as the
// automatic_versions of its one client.
func withAutomatic(file, list string) string {
	return strings.Replace(file, `"id"`, `"automatic_versions": `+list+`, "id"`, 1)
}

func TestForgeClientsFlag(t *testing.T) {
	args := oidcArgs(t, "http://127.0.0.1:1")
	c, err := parseFlags(args, io.Discard)
	if err != nil || c.forgeClients != nil {
		t.Errorf("without the flag: %v, %v, want no clients", c.forgeClients, err)
	}
	file := strings.Replace(clientsJSON(strings.Repeat("\x07", 32)), markerRepo, markerRepo+`", "`+markerRepo2, 1)
	file = withAutomatic(file, `["`+markerRepo+`"]`)
	args = append(args, "-forge-clients-file="+writeFile(t, "clients", file))
	if c, err = parseFlags(args, io.Discard); err != nil {
		t.Fatal(err)
	}
	var api storageapi.Config
	setForgeClients(&api, c.forgeClients)
	h := http.Header{}
	h.Set(forgeclient.Header, "forge:"+forgeSecret(7))
	for _, repo := range []string{markerRepo, markerRepo2} {
		id, err := api.ForgeClients.Authenticate(h, repo)
		if err != nil || id != "forge" {
			t.Fatalf("the client in the file: %q, %v", id, err)
		}
		if got, want := api.AutomaticVersions(id, repo), repo == markerRepo; got != want {
			t.Errorf("automatic versions for %s: got %t, want %t", repo, got, want)
		}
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
		"missing":                   {filepath.Join(t.TempDir(), "missing"), "read -forge-clients-file"},
		"directory":                 {t.TempDir(), "cannot read -forge-clients-file"},
		"too large":                 {writeFile(t, "clients", good+strings.Repeat(" ", maxForgeClients)), "over 1048576 bytes"},
		"malformed":                 {writeFile(t, "clients", `{"`+secret+`": "`+secret+`"}`), forgeclient.ErrConfig.Error()},
		"null automatic versions":   {writeFile(t, "clients", withAutomatic(good, "null")), forgeclient.ErrConfig.Error()},
		"unknown automatic version": {writeFile(t, "clients", withAutomatic(good, `["`+secret+`"]`)), "client 1 has an automatic version grant 1 that isn't one of its repositories"},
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

// boundAccount is the account of everyone.
type boundAccount string

func (b boundAccount) Accepts(context.Context, string, time.Time) (string, bool, error) {
	return string(b), true, nil
}

// The routes for registrations take real access tokens and the clients of a parsed
// file, and need both. Those that register also need Write and the account that
// authentication found.
func TestForgeClientRegistration(t *testing.T) {
	const (
		marker      = "initial-" + markerULID
		pullRequest = "01ARYZ6S41TSV4RRFFQ69G5FA1"
		version     = "01ARYZ6S41TSV4RRFFQ69G5FA2"
		account     = "01ARYZ6S41TSV4RRFFQ69G5FA0"
	)
	idp := newForgeIdP(t)
	st := newSessionStore(t)
	repo := createApp(t, st)
	snap := waltest.EnableReview(t, st, signingtest.Signer(), repo, marker)
	alice := authn.HumanSubject(idp.URL, "alice")
	guard := wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil)))
	w := wal.NewWriter(st, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: marker})
	oid := strings.Repeat("a", 40)
	if _, err := w.RegisterPullRequest(t.Context(), wal.Actor{Subject: alice, AccountID: account}, repo, snap, &margitv1.RegisterPullRequest{
		PullRequestId: pullRequest,
		PullRequest:   &margitv1.ReviewPullRequest{OpenerAccountId: account, OpenerSubject: alice, SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), FirstVersionId: version},
		FirstVersion:  &margitv1.ReviewVersion{AuthorAccountId: account, AuthorSubject: alice, SourceOid: oid, TargetOid: oid, MergeBase: oid},
	}, nil); err != nil {
		t.Fatal(err)
	}

	file := strings.Replace(clientsJSON(strings.Repeat("\x07", 32)), markerRepo, repo, 1)
	clients, err := loadForgeClients(writeFile(t, "clients", file))
	if err != nil {
		t.Fatal(err)
	}
	srv := storagePod(t, idp, st, func(c *storageapi.Config) { c.WAL, c.ForgeClients = w, clients })
	bound := storagePod(t, idp, st, func(c *storageapi.Config) {
		a, ok := c.Authn.(*token.Authenticator)
		if !ok {
			t.Fatalf("Authn is a %T", c.Authn)
		}
		withAccounts := *a
		withAccounts.Accounts = boundAccount(account)
		c.WAL, c.ForgeClients, c.Authn = w, clients, &withAccounts
		c.Admit, c.Refs, c.AccountStates = policy.New(c.Authz), policy.RefChecker{}, activeAccounts{}
	})

	reader, _ := accountToken(t, alice, time.Now(), "acme/app:read")
	other, _ := accountToken(t, alice, time.Now(), "acme/other:admin")
	expired, _ := accountToken(t, alice, time.Now().Add(-time.Hour), "acme/app:read")
	revoked, revokedID := accountToken(t, alice, time.Now(), "acme/app:read")
	if err := token.RevokeID(t.Context(), st, revokedID, time.Now()); err != nil {
		t.Fatal(err)
	}
	forge := "forge:" + forgeSecret(7)
	for name, tc := range map[string]struct {
		token, forge string
		want         int
		body         string
	}{
		"both credentials":       {reader, forge, http.StatusOK, `"version_id":"` + version + `"`},
		"no forge credential":    {reader, "", http.StatusForbidden, "invalid_forge_client"},
		"session secret":         {reader, "forge:" + forgeSecret(1), http.StatusForbidden, "invalid_forge_client"},
		"no token":               {"", forge, http.StatusUnauthorized, "unauthorized"},
		"token without access":   {other, forge, http.StatusForbidden, "forbidden"},
		"expired token":          {expired, forge, http.StatusUnauthorized, "unauthorized"},
		"revoked token":          {revoked, forge, http.StatusUnauthorized, "unauthorized"},
		"forge secret as bearer": {forgeSecret(7), forge, http.StatusUnauthorized, "unauthorized"},
	} {
		req := newRequest(t, http.MethodGet, srv.URL+"/-/api/v1/repos/acme/app/review/pull-requests/"+pullRequest+"/versions/"+version+"?repository_id="+repo+"&marker="+marker, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.forge != "" {
			req.Header.Set(forgeclient.Header, tc.forge)
		}
		if r := send(t, srv, req); r.status != tc.want || !strings.Contains(r.body, tc.body) {
			t.Errorf("%s: %d %s, want %d with %q", name, r.status, r.body, tc.want, tc.body)
		}
	}

	// The registration exists, so the same request by the same person returns it.
	writer, _ := accountToken(t, alice, time.Now(), "acme/app:write")
	body := fmt.Sprintf(`{"repository_id":%q,"marker":%q,"pull_request_id":%q,"version_id":%q,"source_ref_raw":%q,"target_ref_raw":%q,"source_oid":%q,"target_oid":%q,"merge_base":%q}`,
		repo, marker, pullRequest, version, base64.StdEncoding.EncodeToString([]byte("refs/heads/dev")), base64.StdEncoding.EncodeToString([]byte("refs/heads/main")), oid, oid, oid)
	for name, tc := range map[string]struct {
		srv          *httptest.Server
		token, forge string
		want         int
		body         string
	}{
		"register":                     {bound, writer, forge, http.StatusOK, `"opener_account_id":"` + account + `"`},
		"register without accounts":    {srv, writer, forge, http.StatusForbidden, "forbidden"},
		"register as reader":           {bound, reader, forge, http.StatusForbidden, "forbidden"},
		"register without forge":       {bound, writer, "", http.StatusForbidden, "invalid_forge_client"},
		"register with session secret": {bound, writer, "forge:" + forgeSecret(1), http.StatusForbidden, "invalid_forge_client"},
		"register without token":       {bound, "", forge, http.StatusUnauthorized, "unauthorized"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.srv.URL+"/-/api/v1/repos/acme/app/review/pull-requests", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.forge != "" {
			req.Header.Set(forgeclient.Header, tc.forge)
		}
		if r := send(t, tc.srv, req); r.status != tc.want || !strings.Contains(r.body, tc.body) {
			t.Errorf("%s: %d %s, want %d with %q", name, r.status, r.body, tc.want, tc.body)
		}
	}

	// A merge needs both credentials, and its cancellation refuses a valid token.
	binding := &margitv1.MergeBinding{
		OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA5", Marker: marker, ForgeClientId: "forge", RepoId: repo, PullRequestId: pullRequest, VersionId: version,
		SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), SourceOid: oid, TargetOid: oid, MergeBase: oid,
		ActorAccountId: account, ActorSubject: alice,
	}
	body = fmt.Sprintf(`{"operation_id":%q,"request_digest":"%x","marker":%q,"forge_client_id":"forge","repository_id":%q,"pull_request_id":%q,"version_id":%q,"source_ref_raw":%q,"target_ref_raw":%q,"source_oid":%q,"target_oid":%q,"merge_base":%q,"actor_account_id":%q,"actor_subject":%q}`,
		binding.GetOperationId(), reviewdigest.Merge(binding), marker, repo, pullRequest, version, base64.StdEncoding.EncodeToString(binding.GetSourceRef()), base64.StdEncoding.EncodeToString(binding.GetTargetRef()), oid, oid, oid, account, alice)
	for _, tc := range []struct {
		name, route, token, forge string
		want                      int
		body                      string
	}{
		{"merge without forge", "merges", writer, "", http.StatusForbidden, "invalid_forge_client"},
		{"merge without token", "merges", "", forge, http.StatusUnauthorized, "unauthorized"},
		{"merge as reader", "merges", reader, forge, http.StatusForbidden, "forbidden"},
		{"merge", "merges", writer, forge, http.StatusConflict, "merge_refused"},
		{"cancel with both", "merge-cancellations", writer, forge, http.StatusUnauthorized, "unauthorized"},
		{"cancel with a token", "merge-cancellations", writer, "", http.StatusUnauthorized, "unauthorized"},
		{"cancel with session secret", "merge-cancellations", "", "forge:" + forgeSecret(1), http.StatusUnauthorized, "unauthorized"},
		{"cancel", "merge-cancellations", "", forge, http.StatusOK, `"outcome":"cancelled"`}, //nolint:misspell // The API's spelling.
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, bound.URL+"/-/api/v1/repos/acme/app/review/"+tc.route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.forge != "" {
			req.Header.Set(forgeclient.Header, tc.forge)
		}
		if r := send(t, bound, req); r.status != tc.want || !strings.Contains(r.body, tc.body) {
			t.Errorf("%s: %d %s, want %d with %q", tc.name, r.status, r.body, tc.want, tc.body)
		}
	}

	// The receipt of that cancellation needs the forge credential alone too.
	for _, tc := range []struct {
		name, id, token, forge string
		want                   int
		body                   string
	}{
		{"get", "/" + binding.GetOperationId(), "", forge, http.StatusOK, `"outcome":"cancelled"`}, //nolint:misspell // The API's spelling.
		{"list", "", "", forge, http.StatusOK, `"operation_id":"` + binding.GetOperationId() + `"`},
		{"get with both", "/" + binding.GetOperationId(), writer, forge, http.StatusUnauthorized, "unauthorized"},
		{"get with both, expired", "/" + binding.GetOperationId(), expired, forge, http.StatusUnauthorized, "unauthorized"},
		{"get with both, revoked", "/" + binding.GetOperationId(), revoked, forge, http.StatusUnauthorized, "unauthorized"},
		{"list with both, revoked", "", revoked, forge, http.StatusUnauthorized, "unauthorized"},
		{"list with a token", "", writer, "", http.StatusUnauthorized, "unauthorized"},
		{"list with session secret", "", "", "forge:" + forgeSecret(1), http.StatusUnauthorized, "unauthorized"},
	} {
		req := newRequest(t, http.MethodGet, bound.URL+"/-/api/v1/repos/acme/app/review/merges"+tc.id+"?repository_id="+repo, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.forge != "" {
			req.Header.Set(forgeclient.Header, tc.forge)
		}
		if r := send(t, bound, req); r.status != tc.want || !strings.Contains(r.body, tc.body) {
			t.Errorf("%s: %d %s, want %d with %q", tc.name, r.status, r.body, tc.want, tc.body)
		}
	}

	// Neither decision needs the forge. The ID of a real token holds the issue time that
	// an approval records, so the approval gets as far as the rules. The cases run in any
	// order, so each has its own operation ID.
	versionPath := "/-/api/v1/repos/acme/app/review/pull-requests/" + pullRequest + "/versions/" + version
	target := fmt.Sprintf(`{"repository_id":%q,"marker":%q,`, repo, marker)
	for name, tc := range map[string]struct {
		path, body string
		want       int
		answer     string
	}{
		"approve": {
			versionPath + "/approvals", target + fmt.Sprintf(`"operation_id":"01ARYZ6S41TSV4RRFFQ69G5FA3","source_ref_raw":"cmVmcy9oZWFkcy9kZXY=","target_ref_raw":"cmVmcy9oZWFkcy9tYWlu","source_oid":%q,"target_oid":%q,"merge_base":%q,"latest_withdrawal_seq":0}`, oid, oid, oid),
			http.StatusConflict, "decision_refused",
		},
		"withdraw": {versionPath + "/withdrawals", target + fmt.Sprintf(`"operation_id":"01ARYZ6S41TSV4RRFFQ69G5FA4","reviewer_account_id":%q}`, account), http.StatusOK, `"reviewer_account_id":"` + account + `"`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, bound.URL+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+writer)
		if r := send(t, bound, req); r.status != tc.want || !strings.Contains(r.body, tc.answer) {
			t.Errorf("%s: %d %s, want %d with %q", name, r.status, r.body, tc.want, tc.answer)
		}
	}
}
