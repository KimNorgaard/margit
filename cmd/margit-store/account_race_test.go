package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// signInEverywhere signs in through the three clients at once, each on a storage
// pod of its own. Only the requests that finish the logins run at once, so the
// test's goroutine does every check. The result returns the credentials by client
// ID. It loads the account directory, which exports a missing archive record.
func signInEverywhere(t *testing.T, idp *forgeIdP, pod func() *httptest.Server) (credentials func() map[string]string) {
	t.Helper()
	cliPod, webPod, forgeStorage := pod(), pod(), pod()
	exchange, callback := cliExchangeRequest(t, cliPod, idp), storageCallbackRequest(t, webPod)
	forge := forgePod(forgeStorage, forgeAuth(t, idp), forgeSecret(1))
	target, cookies := startSignIn(t, forge)

	var (
		wg             sync.WaitGroup
		cli, web       reply
		cliErr, webErr error
		browser        *httptest.ResponseRecorder
	)
	wg.Go(func() { cli, cliErr = trySend(cliPod, exchange) })
	wg.Go(func() { web, webErr = trySend(webPod, callback) })
	wg.Go(func() { browser = browse(t, forge, target, nil, cookies...) })
	wg.Wait()
	if err := errors.Join(cliErr, webErr); err != nil {
		t.Fatal(err)
	}

	toks := map[string]string{"cli": cliToken(t, cli), "web": storageToken(t, web)}
	id, secret, _ := strings.Cut(sessionCookie(t, browser).Value, ".")
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	return func() map[string]string {
		t.Helper()
		read, err := client.NewSessions(forgeStorage.URL, forgeSecret(1), forgeStorage.Client()).Token(t.Context(), id, digestOf(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		toks["forge"] = read
		return toks
	}
}

// bindGate holds the writes of the account directory until want of them have
// arrived, so every pod proposes a binding for the same generation.
type bindGate struct {
	*fake.Store
	want    int32
	arrived atomic.Int32
	open    chan struct{}
}

func (g *bindGate) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == accounts.Key {
		if g.arrived.Add(1) == g.want {
			close(g.open)
		}
		select {
		case <-g.open:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return g.Store.Put(ctx, key, body, size, cond)
}

// A person's first sign-ins through the CLI, storage's login page and the web UI
// race on three pods. All of them succeed with the one account that won
// (docs/adr/0077-storage-accounts.md, docs/adr/0079-storage-account-directory.md).
func TestFirstSignInsRace(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, archive := newServedDirectory(t, idp)
	gated := b
	gated.live = &bindGate{Store: live, want: 3, open: make(chan struct{})}
	credentials := signInEverywhere(t, idp, func() *httptest.Server {
		return gated.accountPod(t, idp, live, accounts.ModeAutomatic, slog.New(slog.DiscardHandler))
	})

	// Loading the directory exports a missing record, so count them first.
	records := countKeys(t, archive, "")
	toks := credentials()
	d := loadPinned(t, b).Directory()
	if len(d.GetBindings()) != 1 || d.GetBindings()[0].GetSubject() != "alice" || d.GetGeneration() != 2 {
		t.Fatalf("directory %v, want one binding of alice in generation 2", d)
	}
	if records != 2 {
		t.Errorf("%d archive records, want 2", records)
	}
	id := d.GetBindings()[0].GetAccountId()

	// Each pod proposed an account of its own, so they did race.
	proposed := map[string]bool{}
	for _, e := range auditEvents(t, live) {
		if i := e.GetAccountDirectoryIntent(); i.GetMutation() == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND {
			if i.GetSubject() != "alice" || i.GetGeneration() != 2 {
				t.Errorf("intent %v, want alice in generation 2", i)
			}
			proposed[i.GetAccountId()] = true
		}
	}
	if len(proposed) != 3 || !proposed[id] {
		t.Errorf("proposed accounts %v, want three with %s", proposed, id)
	}
	if n := credentialEvents(t, live); n != 3 {
		t.Errorf("%d credentials created, want 3", n)
	}

	srv := b.accountPod(t, idp, live, accounts.ModeRestricted, slog.New(slog.DiscardHandler))
	for clientID, tok := range toks {
		got, err := caller(t, srv, tok)
		if err != nil {
			t.Errorf("%s: %v", clientID, err)
			continue
		}
		if got.Subject != authn.HumanSubject(idp.URL, "alice") || got.AccountId == nil || *got.AccountId != id {
			t.Errorf("%s: %+v, want alice with account %s", clientID, got, id)
		}
	}
}

// An issuer with pairwise subjects gives one person another sub in each client.
// Accounts don't support that, and margit can't detect it, so the operator has to
// leave them off (docs/adr/0077-storage-accounts.md).
func TestPairwiseSubjects(t *testing.T) {
	pairwise := func(clientID string) string { return "alice-" + clientID }
	newIdP := func(t *testing.T) *forgeIdP {
		t.Helper()
		idp := newForgeIdP(t)
		idp.subject = pairwise
		idp.claims = map[string]any{"email": "alice@example.com", "email_verified": true, "preferred_username": "alice"}
		return idp
	}

	// accountIDs returns the account ID, or "", of each client's credential.
	accountIDs := func(t *testing.T, idp *forgeIdP, pod func() *httptest.Server) map[string]string {
		t.Helper()
		ids := map[string]string{}
		srv := pod()
		for clientID, tok := range signInEverywhere(t, idp, pod)() {
			got, err := caller(t, srv, tok)
			if err != nil {
				t.Fatalf("%s: %v", clientID, err)
			}
			if want := authn.HumanSubject(idp.URL, pairwise(clientID)); got.Subject != want {
				t.Errorf("%s: subject %q, want %q", clientID, got.Subject, want)
			}
			ids[clientID] = ""
			if got.AccountId != nil {
				ids[clientID] = *got.AccountId
			}
		}
		return ids
	}

	t.Run("not confirmed", func(t *testing.T) {
		isolate(t)
		srv, n := countingServer(t, http.StatusInternalServerError)
		var stdout, stderr strings.Builder
		err := run(t.Context(), accountInitArgs(t, "-s3-endpoint="+srv.URL, "-confirm-common-namespace=false"), &stdout, &stderr)
		if !errors.Is(err, errUsage) || !strings.Contains(stderr.String(), "-confirm-common-namespace") {
			t.Errorf("account init = %v, %q, want a refusal that names the flag", err, stderr.String())
		}
		if stdout.String() != "" || n.Load() != 0 {
			t.Errorf("printed %q and sent %d store requests, want neither", stdout.String(), n.Load())
		}
	})

	t.Run("accounts off", func(t *testing.T) {
		idp, live := newIdP(t), newSessionStore(t)
		ids := accountIDs(t, idp, func() *httptest.Server { return storagePod(t, idp, live) })
		if want := map[string]string{"cli": "", "web": "", "forge": ""}; !maps.Equal(ids, want) {
			t.Errorf("accounts %v, want none", ids)
		}
		if n := countKeys(t, live, accounts.Key); n != 0 {
			t.Error("a sign-in created an account directory")
		}
	})

	// The operator confirmed a common namespace that doesn't exist. The shared
	// email and username must not link the subjects.
	t.Run("wrongly confirmed", func(t *testing.T) {
		idp := newIdP(t)
		b, live, _ := newServedDirectory(t, idp)
		ids := accountIDs(t, idp, func() *httptest.Server {
			return b.accountPod(t, idp, live, accounts.ModeAutomatic, slog.New(slog.DiscardHandler))
		})
		bound := map[string]string{}
		for _, a := range loadPinned(t, b).Directory().GetBindings() {
			bound[strings.TrimPrefix(a.GetSubject(), "alice-")] = a.GetAccountId()
		}
		if !maps.Equal(ids, bound) || len(bound) != 3 {
			t.Errorf("callers have accounts %v and the directory %v, want the same three", ids, bound)
		}
		if ids["cli"] == ids["web"] || ids["web"] == ids["forge"] || ids["cli"] == ids["forge"] {
			t.Errorf("accounts %v, want three different ones", ids)
		}
	})
}
