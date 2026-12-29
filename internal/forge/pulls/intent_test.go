package pulls_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

const staleIntent = "intent value is stale"

// requests makes one request of mgt_alice for each route that writes. Each
// has a key of its own and a pull request of its own to change.
type requests map[string]func(a *api, intent string) *http.Request

// newWrites opens the pull requests that the requests change.
func newWrites(a *api) requests {
	a.t.Helper()
	writes := requests{"open": func(a *api, intent string) *http.Request {
		r := a.request("mgt_alice", pullsPath, openBody)
		r.Header.Set("Idempotency-Key", "open")
		r.Header.Set("Margit-Write-Intent", intent)
		return r
	}}
	for name, build := range map[string]func(a *api, key, pull, version string) *http.Request{
		"comment": func(a *api, key, pull, version string) *http.Request {
			return a.comment("mgt_alice", key, pull, version, "Why?")
		},
		"close": func(a *api, key, pull, version string) *http.Request {
			return a.close("mgt_alice", key, pull, version)
		},
		"refresh": func(a *api, key, pull, version string) *http.Request {
			return a.refresh("mgt_alice", key, pull, version)
		},
		"description": func(a *api, key, pull, _ string) *http.Request {
			return a.edit("mgt_alice", key, pull, "Why", 1)
		},
	} {
		_, id, diff := a.open(pullsPath, name+"/setup")
		_, version := commentsOf(diff)
		writes[name] = func(a *api, intent string) *http.Request {
			r := build(a, name, id, version)
			r.Header.Set("Margit-Write-Intent", intent)
			return r
		}
	}
	return writes
}

// success is the status of the first and of every later answer to a request.
func success(name string) int {
	if name == "close" || name == "description" {
		return http.StatusOK
	}
	return http.StatusCreated
}

// getIntent asks for the value of mgt_alice.
func (a *api) getIntent() string {
	a.t.Helper()
	got := a.want(a.request("mgt_alice", intentPath, ""), http.StatusOK)
	value, ok := got["intent"].(string)
	if !ok || len(got) != 1 {
		a.t.Fatalf("got %v, want only a string intent", got)
	}
	return value
}

// wantStale checks the text that tells one 409 from another.
func (a *api) wantStale(r *http.Request) {
	a.t.Helper()
	if got := a.want(r, http.StatusConflict)["message"]; got != staleIntent {
		a.t.Errorf("%s: message %q, want %q", r.URL.Path, got, staleIntent)
	}
}

// records counts what the routes can change.
type records struct{ pulls, versions, comments, keys, closed, edited int }

func countRecords(t *testing.T, db *sql.DB) (n records) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), `
SELECT (SELECT count(*) FROM margit_collaboration.pull_requests),
	(SELECT count(*) FROM margit_collaboration.pull_request_versions),
	(SELECT count(*) FROM margit_collaboration.pull_request_comments),
	(SELECT count(*) FROM margit_collaboration.idempotency_keys),
	(SELECT count(*) FROM margit_collaboration.pull_requests WHERE state = 'closed'),
	(SELECT count(*) FROM margit_collaboration.pull_requests WHERE description_revision > 1)`).
		Scan(&n.pulls, &n.versions, &n.comments, &n.keys, &n.closed, &n.edited); err != nil {
		t.Fatal(err)
	}
	return n
}

// plusWrites returns n after each of the requests took effect once.
func (n records) plusWrites() records {
	return records{n.pulls + 1, n.versions + 2, n.comments + 1, n.keys + 5, n.closed + 1, n.edited + 1}
}

// backUp copies the database of cfg, which nothing may have open, and returns
// the configuration of the copy.
func backUp(t *testing.T, cfg *pgx.ConnConfig) *pgx.ConnConfig {
	t.Helper()
	server, err := pgx.ParseConfig(os.Getenv("MARGIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := connect(t, server)
	backup := cfg.Copy()
	backup.Database = "margit_test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+backup.Database+" TEMPLATE "+cfg.Database)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+backup.Database+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", backup.Database, err)
		}
	})
	return backup
}

// The value is compared with those of other pods and releases, so its encoding
// must not change. The wanted one was made with Python's hmac module.
func TestWriteIntent(t *testing.T) {
	const want = "eBlpnTYEAJXuMPTeJ-W1XpVA_0g9jHFmda09eVTH0hS2x7IYpTC2jRqAXV9bUD4r"
	if got := pulls.WriteIntent(csrfKey, alice, repo); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// Without a database, a request that got past the check would panic. The value
// is the same for every login of the account.
func TestHandlerIntent(t *testing.T) {
	a := newAPI(t, nil)
	if got, want := a.getIntent(), pulls.WriteIntent(csrfKey, alice, repo); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if want := map[string]int{"caller": 1, "repo": 1, "active": 1}; !maps.Equal(a.calls, want) {
		t.Errorf("storage calls %v, want %v", a.calls, want)
	}
	if got := a.want(a.request("mgt_alice-cli", intentPath, ""), http.StatusOK)["intent"]; got != a.getIntent() {
		t.Errorf("another login got %v", got)
	}
	a.want(a.request("mgt_alice", strings.Replace(intentPath, "/app/", "/missing/", 1), ""), http.StatusNotFound)

	valid := pulls.WriteIntent(csrfKey, alice, repo)
	for path, body := range map[string]string{
		pullsPath: openBody, commentPath: commentJSON, closePath: closeJSON, refreshPath: closeJSON,
	} {
		send := func(tok string, values ...string) *http.Request {
			r := a.request(tok, path, body)
			r.Header["Margit-Write-Intent"] = values
			return r
		}
		for _, values := range [][]string{
			nil,
			{""},
			{valid, valid},
			{valid, ""},
			{valid[1:]},
			{valid + "A"},
			{valid[:62] + "=="},
			{valid[:63] + "+"},
			{valid[:60] + "\r\n\r\n"},
			{valid + ", " + valid},
		} {
			a.want(send("mgt_alice", values...), http.StatusBadRequest)
		}
		for _, value := range []string{
			pulls.WriteIntent(newKey, alice, repo),
			pulls.WriteIntent(csrfKey, bob, repo),
			pulls.WriteIntent(csrfKey, alice, otherRepo),
			pulls.WriteIntent(csrfKey, repo, alice),
			reviewers.ConsentValue(csrfKey, alice, repo),
		} {
			a.wantStale(send("mgt_alice", value))
		}

		// Someone without write access doesn't learn whether a value is stale.
		a.want(send("mgt_bob", "x"), http.StatusForbidden)
	}
	if a.calls["compare"] != 0 {
		t.Errorf("%d comparisons, want none", a.calls["compare"])
	}
}

func TestHandlerCheckedIntent(t *testing.T) {
	const (
		accountHeader = "Margit-Expected-Account-ID"
		repoHeader    = "Margit-Expected-Repository-ID"
	)
	a := newAPI(t, nil)
	request := func(token, accountID, repositoryID string) *http.Request {
		r := a.request(token, checkedIntentPath, "")
		r.Header.Set(accountHeader, accountID)
		r.Header.Set(repoHeader, repositoryID)
		return r
	}

	got := a.want(request("mgt_alice", alice, repo), http.StatusOK)
	if len(got) != 1 || got["checked_intent"] != a.getIntent() {
		t.Errorf("checked GET returned %v, want only the original intent as checked_intent", got)
	}
	for header, id := range map[string]string{accountHeader: alice, repoHeader: repo} {
		for _, values := range [][]string{nil, {""}, {id, id}, {id + ", " + id}, {strings.ToLower(id)}, {"8" + id[1:]}} {
			r := request("mgt_alice", alice, repo)
			r.Header[http.CanonicalHeaderKey(header)] = values
			if got := a.want(r, http.StatusBadRequest)["message"]; got != "expected one account ID and one repository ID as ULIDs" {
				t.Errorf("%s %q: unexpected error %q", header, values, got)
			}
		}
	}
	// Both headers must be valid before either can signal a mismatch.
	a.want(request("mgt_alice", bob, ""), http.StatusBadRequest)
	for _, r := range []*http.Request{
		request("mgt_alice", bob, repo),
		request("mgt_alice", alice, otherRepo),
	} {
		if got := a.want(r, http.StatusConflict)["message"]; got != "write identity mismatch" {
			t.Errorf("unexpected mismatch message %q", got)
		}
	}

	// A caller without write access learns nothing about a mismatch.
	a.want(request("mgt_bob", alice, repo), http.StatusForbidden)
}

func TestCheckedIntentClient(t *testing.T) {
	a := newAPI(t, nil)
	srv := httptest.NewTLSServer(a.handler)
	t.Cleanup(srv.Close)
	forge, err := client.NewForge(srv.URL, "mgt_alice-cli", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := forge.CheckedWriteIntent(t.Context(), "acme", "app", alice, repo)
	if err != nil || got != pulls.WriteIntent(csrfKey, alice, repo) {
		t.Fatalf("checked intent %q, %v", got, err)
	}
	for _, ids := range []struct{ account, repository string }{{bob, repo}, {alice, otherRepo}} {
		got, err := forge.CheckedWriteIntent(t.Context(), "acme", "app", ids.account, ids.repository)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != http.StatusConflict || got != "" {
			t.Errorf("mismatch %+v: got %q, %v, want no intent and 409", ids, got, err)
		}
	}
}

// A request from before a restore arrives after it.
func TestIntentAfterRestore(t *testing.T) {
	for name, restoresDatabase := range map[string]bool{
		"database": true,

		// The forge can't tell these two apart, because its database stays.
		"bucket or manifest": false,
	} {
		t.Run(name, func(t *testing.T) {
			db, cfg := newDatabase(t)
			before := newAPI(t, db)
			writes := newWrites(before)
			intent := before.getIntent()
			_ = db.Close()

			live, restored := connect(t, cfg), cfg
			if restoresDatabase {
				// The requests take effect after the backup, so it lacks their keys.
				_ = live.Close()
				restored = backUp(t, cfg)
				live = connect(t, cfg)
				before.useKey(live, csrfKey)
				for name, request := range writes {
					before.want(request(before, intent), success(name))
				}
			}
			_ = live.Close()

			db = connect(t, restored)
			old := countRecords(t, db)
			after := newAPI(t, db)
			after.useKey(db, newKey)
			for _, request := range writes {
				after.wantStale(request(after, intent))
			}
			if got := countRecords(t, db); got != old {
				t.Errorf("new CSRF key: got %+v, want %+v", got, old)
			}
			if after.calls["compare"] != 0 {
				t.Errorf("%d comparisons for stale requests", after.calls["compare"])
			}

			// The old CSRF key lets them through, so the restore needs a new one.
			after.useKey(db, csrfKey)
			for name, request := range writes {
				after.want(request(after, intent), success(name))
			}
			if got, want := countRecords(t, db), old.plusWrites(); got != want {
				t.Errorf("old CSRF key: got %+v, want %+v", got, want)
			}
		})
	}
}

// The value isn't part of the request digest, so a request whose reply was lost
// can finish with a new value and the same key.
func TestIntentLostReply(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	writes := newWrites(a)
	intent := a.getIntent()
	want := countRecords(t, db).plusWrites()

	// The client never sees these replies.
	first := map[string]map[string]any{}
	for name, request := range writes {
		first[name] = a.want(request(a, intent), success(name))
	}

	// Another pod with the same CSRF key returns the first result.
	a.useKey(db, csrfKey)
	for name, request := range writes {
		if got := a.want(request(a, intent), success(name)); !reflect.DeepEqual(got, first[name]) {
			t.Errorf("%s on another pod: got %v, want %v", name, got, first[name])
		}
	}

	a.useKey(db, newKey)
	for _, request := range writes {
		a.wantStale(request(a, intent))
	}
	fresh := a.getIntent()
	for name, request := range writes {
		if got := a.want(request(a, fresh), success(name)); !reflect.DeepEqual(got, first[name]) {
			t.Errorf("%s with a new value: got %v, want %v", name, got, first[name])
		}
	}
	if got := countRecords(t, db); got != want {
		t.Errorf("after the retries: got %+v, want %+v", got, want)
	}

	// The account is part of the key, so the forge takes the same request from
	// another one for a new request. A client must not retry then.
	a.writers["mgt_bob"] = true
	other := writes["comment"](a, "")
	other.Header.Set("Authorization", "Bearer mgt_bob")
	a.setIntent(other, "mgt_bob")
	a.want(other, http.StatusCreated)
	if got := countRecords(t, db); got.comments != want.comments+1 {
		t.Errorf("another account: %d comments, want %d", got.comments, want.comments+1)
	}
}

// Builds before the intent value stored the same digest.
func TestIntentCommentFromOlderBuild(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open")
	_, version := commentsOf(diff)
	stored, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version},
		Author:  pulls.Actor{AccountID: alice, Subject: issuer + "alice"}, IdempotencyKey: "comment", Body: "Why?",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := countRecords(t, db)

	r := a.comment("mgt_alice", "comment", id, version, "Why?")
	r.Header.Del("Margit-Write-Intent")
	a.want(r, http.StatusBadRequest)
	if got := a.want(a.comment("mgt_alice", "comment", id, version, "Why?"), http.StatusCreated); got["id"] != stored.ID {
		t.Errorf("got comment %v, want %s", got["id"], stored.ID)
	}
	if got := countRecords(t, db); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
