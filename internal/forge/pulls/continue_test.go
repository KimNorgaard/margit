package pulls_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// continuationOf is the value of ADR 0113. A link outlives a release, so the tests
// compute it themselves.
func continuationOf(key [32]byte, accountID, repositoryID, operationID string) string {
	m := hmac.New(sha512.New384, key[:])
	m.Write([]byte("margit-browser-merge-v1\x00" + accountID + "\x00" + repositoryID + "\x00" + operationID))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// tickets answers storage's route for merge tickets, each time with another ticket.
type tickets struct {
	t      *testing.T
	issued []storageapiv1.MergeTicketRequest
	answer http.HandlerFunc // replaces a ticket
}

func ticketNumber(n int) string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "sentinel ticket %d", n))
}

func (s *tickets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != mergesPath+"-tickets" ||
		r.Header.Get("Margit-Forge-Client") != forgeCredential || r.Header.Values("Authorization") != nil {
		s.t.Errorf("storage got %s %s with the headers %v", r.Method, r.URL.Path, r.Header)
	}
	var req storageapiv1.MergeTicketRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		s.t.Errorf("ticket request: %v", err)
	}
	s.issued = append(s.issued, req)
	if s.answer != nil {
		s.answer(w, r)
		return
	}
	reply(w, http.StatusOK, storageapiv1.MergeTicket{Ticket: ticketNumber(len(s.issued))})
}

// continues asks for a ticket as tok with a link that holds continuation.
func (x browserMerger) continues(s *tickets, tok string, key [32]byte, pull, continuation string) (string, error) {
	x.a.t.Helper()
	x.a.merges = s
	defer func() { x.a.merges = x.m }()
	return pulls.MergeTicket(x.a.t.Context(), x.db, x.a.client.WithToken(tok), x.a.forge, pulls.MergeContinuation{
		Org: "acme", Repo: "app", PullRequestID: pull, Continuation: continuation, CSRFKey: key,
		WriteAccess: func(context.Context) (string, error) { return repo, nil },
	})
}

// noTicket checks that the request is a 404, asks storage for no ticket and changes no
// row.
func (x browserMerger) noTicket(name, tok string, key [32]byte, pull, continuation string) {
	x.a.t.Helper()
	s := &tickets{t: x.a.t}
	before := mergeRows(x.a.t, x.db)
	got, err := x.continues(s, tok, key, pull, continuation)
	wantNothingShown(x.a.t, got != "", err, http.StatusNotFound)
	if len(s.issued) != 0 {
		x.a.t.Errorf("%s: asked for %d tickets, want none", name, len(s.issued))
	}
	if after := mergeRows(x.a.t, x.db); after != before {
		x.a.t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// Every use of the link gets a ticket of its own for the recorded operation and
// deadline, and changes nothing.
func TestMergeTicket(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	op := mustPendingOnly(t, db)
	before := mergeRows(t, db)
	s := &tickets{t: t}
	for i, key := range [][32]byte{csrfKey, csrfKey, newKey} {
		got, err := x.continues(s, aliceToken, key, x.id, continuationOf(key, alice, repo, op.Binding.OperationId))
		if err != nil || got != ticketNumber(i+1) {
			t.Fatalf("got %q, %v, want ticket %d", got, err, i+1)
		}
		if req := s.issued[i]; !reflect.DeepEqual(req.Binding, op.Binding) || !req.Deadline.Equal(op.Deadline) {
			t.Errorf("asked for %+v, want %+v", req, op)
		}
	}
	if after := mergeRows(t, db); after != before || strings.Contains(after, ticketNumber(1)) {
		t.Errorf("the rows changed from %s to %s", before, after)
	}
}

func TestMergeTicketOtherLink(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.noTicket("no merge", aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, repo))
	x.mustPost(aliceToken, "form-1", 1)
	op := mustPendingOnly(t, db).Binding.OperationId
	valid := continuationOf(csrfKey, alice, repo, op)

	other := request()
	other.IdempotencyKey = "other"
	otherPull := mustOpen(t, db, other).ID

	// Bob may write too, so only the operation keeps him out.
	for name, tt := range map[string]struct {
		tok, pull, continuation string
		key                     [32]byte
	}{
		"operation ID":               {aliceToken, x.id, op, csrfKey},
		"empty":                      {aliceToken, x.id, "", csrfKey},
		"prefix":                     {aliceToken, x.id, valid[:63], csrfKey},
		"line break":                 {aliceToken, x.id, valid + "\n", csrfKey},
		"write intent":               {aliceToken, x.id, pulls.WriteIntent(csrfKey, alice, repo), csrfKey},
		"value of another account":   {aliceToken, x.id, continuationOf(csrfKey, bob, repo, op), csrfKey},
		"value for other repository": {aliceToken, x.id, continuationOf(csrfKey, alice, otherRepo, op), csrfKey},
		"value of another operation": {aliceToken, x.id, continuationOf(csrfKey, alice, repo, repo), csrfKey},
		"value from the old key":     {aliceToken, x.id, valid, newKey},
		"another account":            {"mgt_bob", x.id, valid, csrfKey},
		"another account's own":      {"mgt_bob", x.id, continuationOf(csrfKey, bob, repo, op), csrfKey},
		"another login":              {secondLogin, x.id, valid, csrfKey},
		"another pull request":       {aliceToken, otherPull, valid, csrfKey},
		"unknown pull request":       {aliceToken, repo, valid, csrfKey},
		"malformed pull request":     {aliceToken, "x", valid, csrfKey},
	} {
		x.noTicket(name, tt.tok, tt.key, tt.pull, tt.continuation)
	}
}

// A link gets a ticket only for the operation that it was made for, and only while that
// is pending and before its deadline.
func TestMergeTicketEnded(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	first := continuationOf(csrfKey, alice, repo, mustPendingOnly(t, db).Binding.OperationId)
	x.expire()
	x.noTicket("after the deadline", aliceToken, csrfKey, x.id, first)
	x.recover()
	x.noTicket("canceled", aliceToken, csrfKey, x.id, first)

	x.mustPost(aliceToken, "form-2", 1)
	op := mustPendingOnly(t, db)
	second := continuationOf(csrfKey, alice, repo, op.Binding.OperationId)
	x.noTicket("link of the canceled merge", aliceToken, csrfKey, x.id, first)
	s := &tickets{t: t}
	if got, err := x.continues(s, aliceToken, csrfKey, x.id, second); err != nil || got == "" || s.issued[0].Binding.OperationId != op.Binding.OperationId {
		t.Errorf("new link: got %q, %v and the requests %+v", got, err, s.issued)
	}
	mustSettle(t, db, receipt(op, storageapiv1.Committed))
	x.noTicket("committed", aliceToken, csrfKey, x.id, second)
}

// Storage refused a merge of the API for a reason that is gone by now, so sending it
// again would commit it.
func TestMergeTicketAPIMerge(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
	x.answers("API", x.request("key-1"), http.StatusServiceUnavailable, mergePending)
	x.m.send = nil
	op := mustPendingOnly(t, db).Binding.OperationId
	x.noTicket("reserved by the API", aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, op))
	x.answers("API retry", x.request("key-1"), http.StatusServiceUnavailable, mergePending)
	x.sends("both API requests", 1)
}

// The page gets a link exactly for the merge that the visitor can confirm, and asking for
// one changes nothing.
func TestMergeLink(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	s := &tickets{t: t}
	version := x.version // of the page
	link := func(tok string, key [32]byte, pull string) (string, error) {
		x.a.merges = s
		defer func() { x.a.merges = x.m }()
		return pulls.MergeLink(t.Context(), db, x.a.client.WithToken(tok), pulls.MergeContinuation{
			Org: "acme", Repo: "app", PullRequestID: pull, VersionID: version, CSRFKey: key,
			WriteAccess: func(context.Context) (string, error) { return repo, nil },
		})
	}
	none := func(name, tok, pull string) {
		t.Helper()
		got, err := link(tok, csrfKey, pull)
		if got != "" {
			t.Errorf("%s: got a link", name)
		}
		wantNothingShown(t, false, err, http.StatusNotFound)
	}
	mustLink := func(op pulls.MergeOperation) {
		t.Helper()
		before := mergeRows(t, db)
		for _, key := range [][32]byte{csrfKey, newKey} {
			got, err := link(aliceToken, key, x.id)
			if want := continuationOf(key, alice, repo, op.Binding.OperationId); err != nil || got != want {
				t.Fatalf("got %q, %v, want %q", got, err, want)
			}
			if ticket, err := x.continues(&tickets{t: t}, aliceToken, key, x.id, got); err != nil || ticket == "" {
				t.Errorf("the link gets no ticket: %v", err)
			}
		}
		if after := mergeRows(t, db); after != before {
			t.Errorf("the rows changed from %s to %s", before, after)
		}
	}

	none("no merge", aliceToken, x.id)
	x.mustPost(aliceToken, "form-1", 1)
	mustLink(mustPendingOnly(t, db))

	other := request()
	other.IdempotencyKey = "other"
	none("another account", "mgt_bob", x.id)
	none("another login", secondLogin, x.id)
	none("another pull request", aliceToken, mustOpen(t, db, other).ID)
	none("malformed pull request", aliceToken, "x")

	x.expire()
	none("after the deadline", aliceToken, x.id)
	x.recover()
	none("canceled", aliceToken, x.id)

	// The page still shows the version of the canceled merge while the same login
	// reserves one of a new version.
	x.a.move()
	x.a.branches[main] = strings.Repeat("3", 40)
	x.a.want(x.a.refresh(aliceToken, "refresh", x.id, x.version), http.StatusCreated)
	x.version = mustGet(t, db, x.id).Version.ID
	if err := x.post(aliceToken, mergePost(x.id, x.version, "form-2")); err != nil {
		t.Fatal(err)
	}
	op := mustPendingOnly(t, db)
	none("page of the earlier version", aliceToken, x.id)
	version = ""
	none("no version", aliceToken, x.id)
	version = x.version
	mustLink(op)
	mustSettle(t, db, receipt(op, storageapiv1.Committed))
	none("committed", aliceToken, x.id)
	if len(s.issued) != 0 {
		t.Errorf("asked for %d tickets, want none", len(s.issued))
	}

	_ = db.Close()
	got, err := link(aliceToken, csrfKey, x.id)
	wantNothingShown(t, got != "", err, http.StatusServiceUnavailable)
}

func TestMergeLinkAPIMerge(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.m.send = refuse(http.StatusConflict, client.CodeMergeRefused)
	x.answers("API", x.request("key-1"), http.StatusServiceUnavailable, mergePending)
	mustPendingOnly(t, db)
	got, err := pulls.MergeLink(t.Context(), db, x.a.client.WithToken(aliceToken), pulls.MergeContinuation{
		Org: "acme", Repo: "app", PullRequestID: x.id, VersionID: x.version, CSRFKey: csrfKey,
		WriteAccess: func(context.Context) (string, error) { return repo, nil },
	})
	wantNothingShown(t, got != "", err, http.StatusNotFound)
}

// Nothing here reaches the database, which is nil.
func TestMergeTicketAccess(t *testing.T) {
	storageError := func(status int) error { return &client.Error{StatusCode: status, Message: "sentinel"} }
	for name, tt := range map[string]struct {
		tok, id string
		write   error
		status  int
	}{
		"token refused":      {"mgt_unknown", repo, nil, 401},
		"service account":    {"mgt_ci", repo, nil, 403},
		"write denied":       {"mgt_alice", "", fmt.Errorf("%w: %w", client.ErrWriteDenied, storageError(403)), 403},
		"session ended":      {"mgt_alice", "", storageError(401), 401},
		"wrong forge secret": {"mgt_alice", "", storageError(403), 503},
		"another repository": {"mgt_alice", otherRepo, nil, 503},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newStorage(t)
			s := &tickets{t: t}
			f.merges = s
			p := pulls.MergeContinuation{
				Org: "acme", Repo: "app", PullRequestID: repo, Continuation: continuationOf(csrfKey, alice, repo, repo), CSRFKey: csrfKey,
				WriteAccess: func(context.Context) (string, error) { return tt.id, tt.write },
			}
			got, err := pulls.MergeTicket(t.Context(), nil, c.WithToken(tt.tok), forgeCredential, p)
			wantNothingShown(t, got != "", err, tt.status)
			got, err = pulls.MergeLink(t.Context(), nil, c.WithToken(tt.tok), p)
			wantNothingShown(t, got != "", err, tt.status)
			if len(s.issued) != 0 {
				t.Error("asked for a ticket")
			}
		})
	}
}

// No answer of storage changes the merge or reaches the error. A refusal of the forge's
// own credential isn't one of the visitor.
func TestMergeTicketNotIssued(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	op := mustPendingOnly(t, db)
	before := mergeRows(t, db)
	for name, tt := range map[string]struct {
		answer http.HandlerFunc
		status int
	}{
		"wrong credential":    {refuse(401, ""), 503},
		"repository not ours": {refuse(403, ""), 503},
		"older storage pod":   {refuse(404, ""), 503},
		"merge refused":       {refuse(409, client.CodeMergeRefused), 409},
		"other conflict":      {refuse(409, ""), 503},
		"deadline passed":     {refuse(422, ""), 409},
		"busy":                {refuse(429, ""), 429},
		"browser merges off":  {refuse(501, ""), 503},
		"outage":              {refuse(502, ""), 503},
		"redirect":            {http.RedirectHandler("https://evil.example.com/", http.StatusSeeOther).ServeHTTP, 503},
		"lost reply":          {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 503},
		"malformed ticket": {func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, storageapiv1.MergeTicket{Ticket: "sentinel&x=1"})
		}, 503},
	} {
		s := &tickets{t: t, answer: tt.answer}
		got, err := x.continues(s, aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, op.Binding.OperationId))
		wantNothingShown(t, got != "", err, tt.status)
		if strings.Contains(err.Error(), op.Binding.OperationId) || len(s.issued) != 1 {
			t.Errorf("%s: %d requests and the error %v", name, len(s.issued), err)
		}
	}

	s := &tickets{t: t}
	x.a.forge = ""
	got, err := x.continues(s, aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, op.Binding.OperationId))
	wantNothingShown(t, got != "", err, http.StatusServiceUnavailable)
	if after := mergeRows(t, db); after != before || len(s.issued) != 0 {
		t.Errorf("%d requests without a credential, and the rows changed from %s to %s", len(s.issued), before, after)
	}

	_ = db.Close()
	got, err = x.continues(s, aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, op.Binding.OperationId))
	wantNothingShown(t, got != "", err, http.StatusServiceUnavailable)
}

// The deadline passes while the lookup waits for a migrator.
func TestMergeTicketWaitsPastDeadline(t *testing.T) {
	db, _ := newDatabase(t)
	x := newBrowserMerger(t, db)
	x.mustPost(aliceToken, "form-1", 1)
	op := mustPendingOnly(t, db)
	release := holding(t, db, `SELECT pg_advisory_xact_lock(x'6d61726769740001'::bigint)`) // collabdb's lockKey
	s := &tickets{t: t}
	done := make(chan error, 1)
	go func() {
		_, err := x.continues(s, aliceToken, csrfKey, x.id, continuationOf(csrfKey, alice, repo, op.Binding.OperationId))
		done <- err
	}()
	waitForLocks(t, db, 1)
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = clock_timestamp()`)
	release()
	select {
	case err := <-done:
		if e, ok := errors.AsType[interface {
			error
			HTTPStatus() int
		}](err); !ok || e.HTTPStatus() != http.StatusNotFound || len(s.issued) != 0 {
			t.Errorf("got %v and %d ticket requests, want 404 and none", err, len(s.issued))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no answer")
	}
}
