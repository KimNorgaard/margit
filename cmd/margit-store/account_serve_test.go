package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// accountServeArgs returns valid arguments of serve with accounts on, and store
// requests going to endpoint.
func accountServeArgs(t *testing.T, endpoint string) []string {
	t.Helper()
	pin := accounts.Config{
		DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 3,
		Issuer: "https://127.0.0.1:1", BrowserClientID: "web", CLIClientID: "cli", ForgeClientID: "forge",
	}

	// Without spare capacity, tests can append to the result more than once.
	return slices.Clip(append(oidcArgs(t, endpoint),
		"-oidc-forge-client-id=forge", "-session-secret-file="+writeFile(t, "secret", forgeSecret(1)),
		"-account-pin-file="+pinFile(t, formatPin(pin)), "-archive-bucket=backup", "-archive-region=eu-north-1",
		"-archive-credentials-file="+credentialsFile(t, "[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\n")))
}

func TestAccountServeFlags(t *testing.T) {
	base := accountServeArgs(t, "http://127.0.0.1:1")
	c, err := parseFlags(base, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.accounts.mode != accounts.ModeRestricted {
		t.Errorf("default mode %q, want restricted", c.accounts.mode)
	}
	for _, mode := range []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled} {
		if c, err := parseFlags(append(base, "-account-provisioning="+string(mode)), io.Discard); err != nil || c.accounts.mode != mode {
			t.Errorf("mode %s: %q, %v", mode, c.accounts.mode, err)
		}
	}

	off := oidcArgs(t, "http://127.0.0.1:1")
	noOIDC := only(set(base, "oidc-issuer", ""), "")
	noOIDC = set(set(noOIDC, "oidc-forge-client-id", ""), "session-secret-file", "")
	const needsPin = "the -account- and -archive- flags need -account-pin-file"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"empty pin":                {append(off, "-account-pin-file="), needsPin},
		"mode without pin":         {append(off, "-account-provisioning=disabled"), needsPin},
		"archive without pin":      {append(off, "-archive-bucket=backup"), needsPin},
		"no issuer":                {noOIDC, "-account-pin-file needs -oidc-issuer"},
		"unknown mode":             {append(base, "-account-provisioning=open"), "-account-provisioning"},
		"empty mode":               {append(base, "-account-provisioning="), "-account-provisioning"},
		"no archive bucket":        {set(base, "archive-bucket", ""), "-archive-bucket, "},
		"no archive region":        {set(base, "archive-region", ""), "-archive-bucket, "},
		"no archive credentials":   {set(base, "archive-credentials-file", ""), "-archive-bucket, "},
		"archive is the live one":  {set(base, "archive-bucket", "b"), "-archive-bucket must not be -bucket"},
		"archive endpoint no TLS":  {append(base, "-archive-endpoint=http://127.0.0.1:1"), "-archive-endpoint must be https"},
		"archive endpoint not set": {append(base, "-archive-endpoint="), "-archive-endpoint must be https"},
	} {
		var stderr strings.Builder
		if _, err := parseFlags(tc.args, &stderr); !errors.Is(err, errUsage) || !strings.HasPrefix(stderr.String(), tc.want) {
			first, _, _ := strings.Cut(stderr.String(), "\n")
			t.Errorf("%s: %v, %q, want errUsage and %q", name, err, first, tc.want)
		}
	}
}

// openWith parses args and opens the accounts they name. It returns the log too.
func openWith(t *testing.T, args []string) (authSetup, string, error) {
	t.Helper()
	c, err := parseFlags(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	f, log := authSetup{oidcConfig: c.oidc}, &strings.Builder{}
	err = f.openAccounts(t.Context(), c, signer, slog.New(slog.NewTextHandler(log, nil)))
	return f, log.String(), err
}

// A wrong setting stops the pod before it contacts a bucket, and an outage of a
// bucket can't.
func TestOpenAccounts(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusInternalServerError)
	base := accountServeArgs(t, srv.URL)

	f, _, err := openWith(t, base)
	if err != nil || f.repo == nil || f.accounts == nil || f.checker == nil || f.lookup == nil || f.admin == nil {
		t.Errorf("accounts on: %+v, %v, want every account dependency", f, err)
	}

	// A nil pointer in one of these interfaces would turn its check on.
	f, _, err = openWith(t, oidcArgs(t, srv.URL))
	if err != nil || f.repo != nil || f.accounts != nil || f.checker != nil || f.lookup != nil || f.admin != nil {
		t.Errorf("accounts off: %+v, %v, want no account dependency", f, err)
	}

	// A mismatch stops people, not the pod. No repository means that nothing binds.
	for name, args := range map[string][]string{
		"other issuer":            set(base, "oidc-issuer", "https://127.0.0.1:1/"),
		"other browser client":    set(base, "oidc-client-id", "web2"),
		"other CLI client":        set(base, "oidc-cli-client-id", "cli2"),
		"other forge client":      set(base, "oidc-forge-client-id", "forge2"),
		"no forge client":         set(set(base, "oidc-forge-client-id", ""), "session-secret-file", ""),
		"other client, automatic": append(set(base, "oidc-client-id", "web2"), "-account-provisioning=automatic"),
	} {
		f, log, err := openWith(t, args)
		if err != nil || f.repo != nil || !strings.Contains(log, errPinMismatch.Error()) {
			t.Errorf("%s: %v, repository %v, log %q, want closed accounts", name, err, f.repo, log)
			continue
		}
		admit := f.accounts.Admit(t.Context(), oidc.Login{})
		confirm := f.accounts.Confirm(t.Context(), oidc.Login{}, time.Now())
		accountID, accepted, accepts := f.checker.Accepts(t.Context(), "", time.Now())
		_, active := f.checker.Active(t.Context(), nil)
		_, count := f.checker.CountApprovals(t.Context(), reviewindex.MergeReview{})
		_, lookup := f.lookup.LookupHuman(t.Context(), "")
		_, suspend := f.admin.Suspend(t.Context(), wal.Actor{}, "")
		_, reactivate := f.admin.Reactivate(t.Context(), wal.Actor{}, "", "")
		for _, err := range []error{admit, confirm, accepts, active, count, lookup, suspend, reactivate} {
			if !errors.Is(err, errPinMismatch) || errors.Is(err, oidc.ErrRefused) {
				t.Errorf("%s: %v, want no decision", name, err)
			}
		}
		if accepted || accountID != "" {
			t.Errorf("%s: accepted a credential or named an account", name)
		}
	}

	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"changed pin":         {set(base, "account-pin-file", pinFile(t, "x")), "isn't an unchanged pin"},
		"missing pin":         {set(base, "account-pin-file", missing), "-account-pin-file"},
		"missing credentials": {set(base, "archive-credentials-file", missing), "-archive-credentials-file"},
		"shared access key": {set(base, "archive-credentials-file", credentialsFile(t,
			"[default]\naws_access_key_id = margit\naws_secret_access_key = "+archiveSecret+"\n")), "credentials of its own"},
	} {
		f, _, err := openWith(t, tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), archiveSecret) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if f.repo != nil {
			t.Errorf("%s: accounts are on", name)
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d store requests, want none", n.Load())
	}
}

// A pod whose pin doesn't match gets past the unreachable issuer to the store
// probe, which fails here. TestOIDCDiscoveryFails has the other case.
func TestServePinMismatchStarts(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusInternalServerError)
	args := set(accountServeArgs(t, srv.URL), "oidc-client-id", "web2")
	var stderr bytes.Buffer
	err := run(t.Context(), append([]string{"serve", "-admin-listen=127.0.0.1:0"}, args...), io.Discard, &stderr)
	if err == nil || !strings.Contains(err.Error(), "probe") || n.Load() == 0 {
		t.Errorf("run = %v after %d store requests, want a probe error", err, n.Load())
	}
	if !strings.Contains(stderr.String(), errPinMismatch.Error()) {
		t.Errorf("log %q, want the mismatch", stderr.String())
	}
}

// The CLI asks for the device flow before it has a credential. Even a client
// mismatch closes this route, and the issuer flag can contain a secret.
func TestServePinMismatchConfig(t *testing.T) {
	isolate(t)
	base := accountServeArgs(t, "http://127.0.0.1:1")
	for name, args := range map[string][]string{
		"issuer": set(base, "oidc-issuer", "https://user:secret@127.0.0.1:1/other"),
		"client": set(base, "oidc-cli-client-id", "other"),
	} {
		f, log, err := openWith(t, args)
		if err != nil || strings.Contains(log, "secret") {
			t.Fatalf("%s: open accounts: %v, log %q", name, err, log)
		}
		auth, _, err := f.handlers(t.Context(), nil, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		auth.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/config", nil))
		if w.Code != http.StatusInternalServerError || w.Header().Get("Location") != "" || strings.TrimSpace(w.Body.String()) != `{"error":"server_error"}` {
			t.Errorf("%s: config: %d %v %s", name, w.Code, w.Header(), w.Body)
		}
	}
}

// The live credentials of a pod expire while it runs, unlike those of a command.
// A renewed one must still not be the archive's.
func TestServingStoreRenewsCredentials(t *testing.T) {
	isolate(t)
	idFile := filepath.Join(t.TempDir(), "id")
	rotate := func(id string) {
		if err := os.WriteFile(idFile, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rotate("LIVE1")
	credentialProcess(t, `id=$(cat '`+idFile+`')
echo '{"Version":1,"AccessKeyId":"'$id'","SecretAccessKey":"s","Expiration":"2000-01-01T00:00:00Z"}'
`)
	signed := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signed <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
	}))
	defer srv.Close()

	st, err := newServingStore(t.Context(), storeConfig{store: storeS3, bucket: "live", s3Endpoint: srv.URL, s3PathStyle: true}, "ARCHIVE")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"LIVE1", "LIVE2"} {
		rotate(id)
		if err := checkMissing(t.Context(), st, "k"); err != nil {
			t.Fatal(err)
		}
		if got := <-signed; !strings.Contains(got, "Credential="+id+"/") {
			t.Errorf("the request isn't signed with %s", id)
		}
	}
	rotate("ARCHIVE")
	if err := checkMissing(t.Context(), st, "k"); err == nil {
		t.Error("the store used the access key of the archive")
	}
	if len(signed) != 0 {
		t.Error("a request was signed with the access key of the archive")
	}
}

// newServedDirectory returns the buckets and the pin of an empty version 2
// directory for idp and the clients of policyPod.
func newServedDirectory(t *testing.T, idp *forgeIdP) (b accountBootstrap, live, archive *fake.Store) {
	t.Helper()
	live = newSessionStore(t)
	b, archive = newBootstrap(t, live)
	b.signer, b.verifier = signingtest.Signer(), signingtest.Verifier(t, fake.New(nil))
	b.config.Issuer, b.config.BrowserClientID = idp.URL, "web"
	if _, err := served(t, b).Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
		t.Fatal(err)
	}
	return b, live, archive
}

// served returns the repository of a new pod over the buckets of b.
func served(t *testing.T, b accountBootstrap) *accounts.Repository {
	t.Helper()
	var f authSetup
	if err := f.useAccounts(t.Context(), b, accounts.DefaultMode); err != nil {
		t.Fatal(err)
	}
	return f.repo
}

// bindAlice gives alice an account and returns its ID.
func bindAlice(t *testing.T, b accountBootstrap) string {
	t.Helper()
	id, err := preprovision(t, served(t, b), b)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func preprovision(t *testing.T, repo *accounts.Repository, b accountBootstrap) (string, error) {
	t.Helper()
	r, err := accounts.NewResolver(repo, accounts.ModeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	return r.Preprovision(t.Context(), b.config.Issuer, "alice")
}

// suspendAccount publishes a suspension of account id without its archive record,
// as a pod leaves it that stops right after the live write.
func suspendAccount(t *testing.T, b accountBootstrap, live *fake.Store, id string) {
	t.Helper()
	cur, err := served(t, b).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	o, err := live.Get(t.Context(), accounts.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	sum := sha512.Sum384(stored(t, live, accounts.Key))

	d := proto.CloneOf(cur.Directory())
	d.WriterToken = bytes.Repeat([]byte{9}, 16)
	d.Generation++
	d.Mutation = margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND
	d.PreviousSha384 = sum[:]
	d.EventId, err = accounts.WriteIntent(t.Context(), audit.NewWriter(live, b.signer, time.Now),
		wal.Actor{Subject: "serviceaccount:admin", TokenID: ulid.New(time.Now())},
		&margitv1.AccountDirectoryIntent{
			DirectoryId: d.GetDirectoryId(), Epoch: d.GetEpoch(), Generation: d.GetGeneration(),
			WriterToken: d.GetWriterToken(), Mutation: d.GetMutation(), AccountId: id,
		})
	if err != nil {
		t.Fatal(err)
	}
	d.States = []*margitv1.AccountState{{AccountId: id, Suspended: true, EventId: d.GetEventId()}}
	env, err := accounts.EncodeV2(b.signer, b.config, d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := live.Put(t.Context(), accounts.Key, bytes.NewReader(env), int64(len(env)), objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
}

// accountPod serves a new pod with accounts over the buckets of b.
func (b accountBootstrap) accountPod(t *testing.T, idp *forgeIdP, live *fake.Store, mode accounts.Mode, log *slog.Logger) *httptest.Server {
	t.Helper()
	return policyPod(t, idp, live, podOptions{log: log, setup: func(f *authSetup) {
		if err := f.useAccounts(t.Context(), b, mode); err != nil {
			t.Fatal(err)
		}
	}})
}

// Every sign-in route follows the mode and the real directory.
func TestServeAccountsSignIn(t *testing.T) {
	idp := newForgeIdP(t)
	for name, tc := range map[string]struct {
		mode             accounts.Mode
		bound, suspended bool
		// unprotected takes the default retention from the archive.
		unprotected bool

		// want is the status, or 0 if there is no decision.
		want     int
		bindings int
	}{
		"restricted, bound":     {mode: accounts.ModeRestricted, bound: true, want: http.StatusOK, bindings: 1},
		"restricted, unbound":   {mode: accounts.ModeRestricted, want: http.StatusForbidden},
		"automatic, unbound":    {mode: accounts.ModeAutomatic, want: http.StatusOK, bindings: 1},
		"disabled, bound":       {mode: accounts.ModeDisabled, bound: true, want: http.StatusOK, bindings: 1},
		"disabled, unbound":     {mode: accounts.ModeDisabled, want: http.StatusForbidden},
		"suspended":             {mode: accounts.ModeAutomatic, bound: true, suspended: true, want: http.StatusForbidden, bindings: 1},
		"no retention, unbound": {mode: accounts.ModeAutomatic, unprotected: true},
		"no retention, bound":   {mode: accounts.ModeAutomatic, bound: true, unprotected: true, want: http.StatusOK, bindings: 1},
	} {
		for routeName, route := range signInRoutes {
			t.Run(name+"/"+routeName, func(t *testing.T) {
				b, live, archive := newServedDirectory(t, idp)
				if tc.bound {
					id := bindAlice(t, b)
					if tc.suspended {
						suspendAccount(t, b, live, id)

						// Another pod has already archived the suspension.
						if _, err := served(t, b).Load(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
				}
				pod := b
				if tc.unprotected {
					pod.archive = fakeArchive{Store: archive, unprotected: errors.New("no default retention")}
				}

				var log bytes.Buffer
				srv := pod.accountPod(t, idp, live, tc.mode, slog.New(slog.NewTextHandler(&log, nil)))
				got := route.run(t, srv, idp)

				// Close waits for the handler, which writes the log.
				srv.Close()
				want := tc.want
				if want == 0 {
					want = route.unavailable
				}
				if got.status != want || returnsCredential(t, live, got) != (want == http.StatusOK) {
					t.Errorf("status %d, want %d\n%s", got.status, want, got.body)
				}
				if want != http.StatusOK && strings.Contains(log.String(), "alice") {
					t.Errorf("the log names the subject: %s", log.String())
				}

				// Load exports a missing record, so count them first.
				records := countKeys(t, archive, "")
				cur, err := served(t, b).Load(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if n := len(cur.Directory().GetBindings()); n != tc.bindings {
					t.Errorf("%d bindings, want %d", n, tc.bindings)
				}
				if uint64(records) != cur.Directory().GetGeneration() {
					t.Errorf("%d archive records of %d generations", records, cur.Directory().GetGeneration())
				}
			})
		}
	}
}

// The checks after the sign-in use the same directory. Its outage stops people
// and leaves service accounts and logout alone.
func TestServeAccountsCredentials(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	id, alice := bindAlice(t, b), authn.HumanSubject(idp.URL, "alice")
	quiet := slog.New(slog.DiscardHandler)
	pod := func() (*httptest.Server, *client.Sessions) {
		srv := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
		return srv, client.NewSessions(srv.URL, forgeSecret(1), srv.Client())
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(subject string) string {
		tok, _, err := token.Issue(keys[tokenKeyID(t)], token.Claims{Subject: subject}, time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	srv, sessions := pod()
	digest := digestOf("browser secret")
	session, _, err := sessions.Create(t.Context(), idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}
	read, err := sessions.Token(t.Context(), session, digest)
	if err != nil {
		t.Fatal(err)
	}
	humans := map[string]string{"storage login": storageLogin(t, srv), "CLI": cliLogin(t, srv, idp), "forge session": read}
	for name, tok := range humans {
		got, err := caller(t, srv, tok)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.Subject != alice || got.AccountId == nil || *got.AccountId != id {
			t.Errorf("%s: %+v, want %s with account %s", name, got, alice, id)
		}
	}
	if got, err := caller(t, srv, issue(authn.HumanSubject("https://other.example.com", "alice"))); status(err) != http.StatusUnauthorized {
		t.Errorf("human of another issuer: %+v, %v, want 401", got, err)
	}

	// check asks a new pod, which has no copy of the directory.
	service := issue("serviceaccount:ci")
	check := func(state string, human, exchange int) {
		t.Helper()
		srv, sessions := pod()
		for name, tok := range humans {
			if got, err := caller(t, srv, tok); status(err) != human {
				t.Errorf("%s, %s: %+v, %v, want %d", state, name, got, err, human)
			}
		}
		if _, err := sessions.Token(t.Context(), session, digest); status(err) != exchange {
			t.Errorf("%s: exchange: %v, want %d", state, err, exchange)
		}
		if got, err := caller(t, srv, service); err != nil || got.Kind != "service" || got.AccountId != nil {
			t.Errorf("%s: service account: %+v, %v", state, got, err)
		}
	}
	suspendAccount(t, b, live, id)
	check("suspended", http.StatusUnauthorized, http.StatusUnauthorized)
	live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(errors.New("store down"))})
	check("directory down", http.StatusInternalServerError, http.StatusServiceUnavailable)

	// A pod without account checks can enforce only the revocations carried
	// forward before a downgrade. They must cover the session itself too.
	now := time.Now()
	if err := token.RevokeSubject(t.Context(), live, alice, now.Add(token.MaxSkew), now); err != nil {
		t.Fatal(err)
	}
	old := storagePod(t, idp, live)
	for name, tok := range humans {
		if _, err := caller(t, old, tok); status(err) != http.StatusUnauthorized {
			t.Errorf("%s after downgrade: %v, want 401", name, err)
		}
	}
	legacy := client.NewSessions(old.URL, forgeSecret(1), old.Client())
	if _, err := legacy.Token(t.Context(), session, digest); status(err) != http.StatusUnauthorized {
		t.Errorf("session exchange after downgrade: %v, want 401", err)
	}

	_, sessions = pod()
	if err := sessions.End(t.Context(), session, digest); err != nil {
		t.Errorf("logout with the directory down: %v", err)
	}
}

// A pod whose pin doesn't match lets nobody in, not even with a credential that a
// matching pod issued. It writes no account data and keeps serving service
// accounts and logout.
func TestServeAccountsClosed(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, archive := newServedDirectory(t, idp)
	bindAlice(t, b)
	quiet := slog.New(slog.DiscardHandler)
	open := b.accountPod(t, idp, live, accounts.ModeRestricted, quiet)
	digest := digestOf("browser secret")
	session, _, err := client.NewSessions(open.URL, forgeSecret(1), open.Client()).Create(t.Context(), idp.idToken(t, "forge", "n1"), "n1", digest)
	if err != nil {
		t.Fatal(err)
	}
	human := cliLogin(t, open, idp)
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		t.Fatal(err)
	}
	service, _, err := token.Issue(keys[tokenKeyID(t)], token.Claims{Subject: "serviceaccount:ci"}, time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	before, events, records := stored(t, live, accounts.Key), countKeys(t, live, audit.Prefix), countKeys(t, archive, "")
	srv := policyPod(t, idp, live, podOptions{log: quiet, setup: (*authSetup).closeAccounts})
	if got := send(t, srv, newRequest(t, http.MethodGet, srv.URL+"/-/auth/login", nil)); got.status != http.StatusInternalServerError || got.location != "" {
		t.Errorf("storage login: status %d to %q, want 500", got.status, got.location)
	}
	for _, name := range []string{"CLI exchange", "forge session"} {
		route := signInRoutes[name]
		if got := route.run(t, srv, idp); got.status != route.unavailable || returnsCredential(t, live, got) {
			t.Errorf("%s: status %d, want %d\n%s", name, got.status, route.unavailable, got.body)
		}
	}
	if got, err := caller(t, srv, human); status(err) != http.StatusInternalServerError {
		t.Errorf("human token: %+v, %v, want 500", got, err)
	}
	sessions := client.NewSessions(srv.URL, forgeSecret(1), srv.Client())
	if _, err := sessions.Token(t.Context(), session, digest); status(err) != http.StatusServiceUnavailable {
		t.Errorf("session exchange: %v, want 503", err)
	}
	if got, err := caller(t, srv, service); err != nil || got.Kind != "service" {
		t.Errorf("service account: %+v, %v", got, err)
	}
	if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, audit.Prefix) != events || countKeys(t, archive, "") != records {
		t.Error("the closed pod wrote account data or an audit event")
	}
	if err := sessions.End(t.Context(), session, digest); err != nil {
		t.Errorf("logout: %v", err)
	}
}

// A bucket that can't take a record stops the write before anything is written,
// and the same pod recovers once the bucket is repaired.
func TestRetainingArchive(t *testing.T) {
	idp := newForgeIdP(t)
	broken := fake.Rule{Op: fake.OpGet, Key: signing.KeySetKey, Times: 1, Fault: fake.Fail(errors.New("denied"))}

	t.Run("bind", func(t *testing.T) {
		b, live, archive := newServedDirectory(t, idp)
		before, events := stored(t, live, accounts.Key), countKeys(t, live, audit.Prefix)
		archive.Add(broken)
		repo := served(t, b)
		if _, err := preprovision(t, repo, b); !errors.Is(err, accounts.ErrArchiveUnavailable) {
			t.Errorf("bind = %v, want ErrArchiveUnavailable", err)
		}
		if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, audit.Prefix) != events || countKeys(t, archive, "") != 1 {
			t.Error("the refused bind wrote something")
		}
		if _, err := preprovision(t, repo, b); err != nil {
			t.Errorf("bind after the repair: %v", err)
		}
	})
	t.Run("export", func(t *testing.T) {
		live := newSessionStore(t)
		b, archive := newBootstrap(t, live)
		archive.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(errors.New("store down"))})
		if _, err := served(t, b).Initialize(t.Context(), wal.Actor{Subject: operator}); !errors.Is(err, accounts.ErrArchive) {
			t.Fatalf("initialize = %v, want ErrArchive", err)
		}
		archive.Add(broken)
		repo := served(t, b)
		if _, err := repo.Load(t.Context()); !errors.Is(err, accounts.ErrArchiveUnavailable) || countKeys(t, archive, "") != 0 {
			t.Errorf("load = %v, want ErrArchiveUnavailable and no record", err)
		}
		if _, err := repo.Load(t.Context()); err != nil || countKeys(t, archive, "") != 1 {
			t.Errorf("load after the repair: %v, want one record", err)
		}
	})
	t.Run("existing record", func(t *testing.T) {
		b, _, archive := newServedDirectory(t, idp)
		archive.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(errors.New("unexpected write"))})
		b.archive = fakeArchive{Store: archive, unprotected: errors.New("no default retention")}
		if _, err := served(t, b).Load(t.Context()); err != nil {
			t.Errorf("load = %v, want the existing record to be enough", err)
		}
	})
	for name, want := range map[string]error{
		"record lost after the read": accounts.ErrRecordLost,
		"record retention expired":   accounts.ErrRetention,
	} {
		t.Run(name, func(t *testing.T) {
			b, live, archive := newServedDirectory(t, idp)
			repo := served(t, b)
			if _, err := repo.Load(t.Context()); err != nil {
				t.Fatal(err)
			}
			key := recordKey(b.config)
			if errors.Is(want, accounts.ErrRecordLost) {
				if err := archive.Delete(t.Context(), key); err != nil {
					t.Fatal(err)
				}
			} else {
				archive.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errObjectRetention)})
			}

			// A matching read can reuse the confirmation. A bind must read the
			// record again, even while the bucket's default retention is valid.
			before, events, records := stored(t, live, accounts.Key), countKeys(t, live, audit.Prefix), countKeys(t, archive, "")
			if _, err := repo.Load(t.Context()); err != nil {
				t.Fatalf("cached load: %v", err)
			}
			if _, err := preprovision(t, repo, b); !errors.Is(err, accounts.ErrArchive) || !errors.Is(err, want) || errors.Is(err, accounts.ErrArchiveUnavailable) {
				t.Errorf("bind = %v, want permanent refusal for %v", err, want)
			}
			if _, err := repo.Load(t.Context()); !errors.Is(err, want) {
				t.Errorf("load after refused bind = %v, want %v", err, want)
			}
			if !bytes.Equal(stored(t, live, accounts.Key), before) || countKeys(t, live, audit.Prefix) != events || countKeys(t, archive, "") != records {
				t.Error("the pod changed the directory, audit log or archive")
			}
		})
	}
}

// logLines sends each log line to a channel.
type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

func TestStartWarmUp(t *testing.T) {
	startWarmUp(t.Context(), nil, nil)()

	b, live, _ := newServedDirectory(t, newForgeIdP(t))
	start := func(ctx context.Context) (line string, stop func()) {
		lines := make(logLines, 16)
		stop = startWarmUp(ctx, served(t, b), slog.New(slog.NewTextHandler(lines, nil)))
		return <-lines, stop
	}
	line, stop := start(t.Context())
	stop()
	if !strings.Contains(line, "account directory confirmed") {
		t.Errorf("log %q, want the confirmation", line)
	}

	// stop ends a warm-up that can't succeed. The test hangs if it doesn't.
	live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(errors.New("secret reply"))})
	line, stop = start(t.Context())
	stop()
	if !strings.Contains(line, "trying again") || strings.Contains(line, "secret reply") {
		t.Errorf("log %q, want a retry without the store's text", line)
	}
}
