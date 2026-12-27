package pulls_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// editing returns alice's request to replace the description that pr shows.
func editing(pr pulls.PullRequest, text string) pulls.EditRequest {
	return pulls.EditRequest{
		RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, Description: text, Revision: pr.DescriptionRevision,
		Editor: pulls.Actor{AccountID: alice, Subject: issuer + "alice"}, IdempotencyKey: "edit-" + fmt.Sprint(pr.DescriptionRevision),
	}
}

func mustEdit(t *testing.T, db *sql.DB, r pulls.EditRequest) pulls.PullRequest {
	t.Helper()
	pr, err := pulls.EditDescription(t.Context(), db, r)
	if err != nil {
		t.Fatalf("EditDescription: %v", err)
	}
	return pr
}

func TestEditDescription(t *testing.T) {
	db, _ := newDatabase(t)
	open := request()
	open.Description = "First"
	pr := mustOpen(t, db, open)
	if pr.Description != "First" || pr.DescriptionRevision != 1 || pr.DescriptionEditedAt.Valid {
		t.Errorf("opened with %+v", pr)
	}
	other := open
	other.Description = "Second"
	other.IdempotencyKey = "key-2"
	otherPR := mustOpen(t, db, other)
	other.IdempotencyKey = open.IdempotencyKey
	if _, err := pulls.Open(t.Context(), db, other); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("another description with the key of an open: %v, want ErrConflict", err)
	}

	// Nothing of these is stored, and the key stays free.
	const text = "\n\u202eWhy\r\n"
	r := editing(pr, text)
	for name, tt := range map[string]struct {
		change func(*pulls.EditRequest)
		want   error
	}{
		"other repository":     {func(r *pulls.EditRequest) { r.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"unknown pull request": {func(r *pulls.EditRequest) { r.PullRequestID = alice }, pulls.ErrNotFound},
		"other account":        {func(r *pulls.EditRequest) { r.Editor.AccountID = bob }, pulls.ErrNotOpener},
		"other revision":       {func(r *pulls.EditRequest) { r.Revision = 2 }, pulls.ErrDescriptionChanged},
		"key of an open":       {func(r *pulls.EditRequest) { r.IdempotencyKey = open.IdempotencyKey }, pulls.ErrConflict},
	} {
		refused := r
		tt.change(&refused)
		if got, err := pulls.EditDescription(t.Context(), db, refused); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %+v, %v, want %v", name, got, err, tt.want)
		}
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("after the refused edits: got %+v, want %+v", got, pr)
	}
	wantKeys(t, db, 2)

	edited := mustEdit(t, db, r)
	want := pr
	want.Description, want.DescriptionRevision, want.DescriptionEditedAt = text, 2, edited.DescriptionEditedAt
	if edited != want || !edited.DescriptionEditedAt.Valid {
		t.Errorf("got %+v, want %+v", edited, want)
	}
	otherText := r
	otherText.Description = "Other"
	if _, err := pulls.EditDescription(t.Context(), db, otherText); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("other text with the same key: %v, want ErrConflict", err)
	}

	// Every retry has the current description, and a retry of an edit also the
	// current state, but its first version.
	refreshed := mustRefresh(t, db, refreshing(pr))
	last := mustEdit(t, db, editing(refreshed, ""))
	if last.Description != "" || last.DescriptionRevision != 3 || last.Version != refreshed.Version {
		t.Errorf("emptied: got %+v", last)
	}
	closed := mustClose(t, db, closing(last))
	fromOtherLogin := r
	fromOtherLogin.Editor.Subject = issuer + "alice-cli"
	want = closed
	want.Version = pr.Version
	for _, retry := range []pulls.EditRequest{r, fromOtherLogin} {
		if got := mustEdit(t, db, retry); got != want {
			t.Errorf("retry of the first edit: got %+v, want %+v", got, want)
		}
	}
	for name, got := range map[string]pulls.PullRequest{
		"open": mustOpen(t, db, open), "refresh": mustRefresh(t, db, refreshing(pr)), "close": mustClose(t, db, closing(last)),
	} {
		if got.Description != "" || got.DescriptionRevision != 3 || got.DescriptionEditedAt != last.DescriptionEditedAt {
			t.Errorf("retry of %s: got %+v", name, got)
		}
	}
	afterClose := mustEdit(t, db, editing(closed, "Closed"))
	if afterClose.State != "closed" || afterClose.DescriptionRevision != 4 {
		t.Errorf("edit after the close: got %+v", afterClose)
	}
	if got := mustGet(t, db, otherPR.ID); got != otherPR {
		t.Errorf("other pull request: got %+v, want %+v", got, otherPR)
	}
}

// Of the edits of one revision exactly one wins, and its retries find it.
func TestConcurrentEdit(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	const edits, attempts = 4, 3
	errs := make(chan error, edits*attempts)
	start := make(chan struct{})
	for i := range edits {
		r := editing(pr, fmt.Sprint("Text ", i))
		r.IdempotencyKey = fmt.Sprint("edit-", i)
		for range attempts {
			go func() {
				<-start
				_, err := pulls.EditDescription(t.Context(), db, r)
				errs <- err
			}()
		}
	}
	close(start)
	won := 0
	for range edits * attempts {
		if err := <-errs; err == nil {
			won++
		} else if !errors.Is(err, pulls.ErrDescriptionChanged) {
			t.Errorf("got %v, want ErrDescriptionChanged", err)
		}
	}
	if got := mustGet(t, db, pr.ID); won != attempts || got.DescriptionRevision != 2 {
		t.Errorf("%d attempts succeeded at revision %d, want %d at 2", won, got.DescriptionRevision, attempts)
	}
	wantKeys(t, db, 2)
}

func TestEditLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpen(t, db, request())
	faulty, lost := losingCommits(t, cfg)
	r := editing(pr, "Why")
	if got, err := pulls.EditDescription(t.Context(), faulty, r); err == nil || !lost.Load() {
		t.Fatalf("got %+v, %v without a reply to the commit", got, err)
	}
	second := mustEdit(t, db, editing(mustGet(t, db, pr.ID), "Because"))
	if got := mustEdit(t, db, r); got != second || got.Description != "Because" {
		t.Errorf("retry: got %+v, want %+v", got, second)
	}
	wantKeys(t, db, 3)
}

// EditDescription refuses these before it uses the database.
func TestEditInvalid(t *testing.T) {
	for name, change := range map[string]func(*pulls.EditRequest){
		"NUL":            func(r *pulls.EditRequest) { r.Description = "a\x00" },
		"not UTF-8":      func(r *pulls.EditRequest) { r.Description = "\xff" },
		"no revision":    func(r *pulls.EditRequest) { r.Revision = 0 },
		"large revision": func(r *pulls.EditRequest) { r.Revision = 1 << 31 },
		"no key":         func(r *pulls.EditRequest) { r.IdempotencyKey = "" },
	} {
		r := editing(pulls.PullRequest{DescriptionRevision: 1}, "Why")
		change(&r)
		if got, err := pulls.EditDescription(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %+v, %v, want ErrInvalid", name, got, err)
		}
	}
}

func (a *api) edit(tok, key, pull, text string, revision int) *http.Request {
	a.t.Helper()
	b, err := json.Marshal(map[string]any{"description": text, "description_revision": revision})
	if err != nil {
		a.t.Fatal(err)
	}
	r := a.request(tok, pullsPath+"/"+pull+"/description", string(b))
	r.Header.Set("Idempotency-Key", key)
	return r
}

func TestHandlerEdit(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, _ := a.open(pullsPath, "open-1")
	a.writers["mgt_bob"] = true

	for want, r := range map[string]*http.Request{
		"only the person who opened the pull request can edit its description": a.edit("mgt_bob", "key-1", id, "Why", 1),
		"the description has changed":                                          a.edit("mgt_alice", "key-1", id, "Why", 2),
		"the Idempotency-Key was used for another request":                     a.edit("mgt_alice", "open-1", id, "Why", 1),
		"pull request or version not found":                                    a.edit("mgt_alice", "key-1", "not-a-ulid", "Why", 1),
	} {
		status := http.StatusConflict
		if strings.HasPrefix(want, "only") {
			status = http.StatusForbidden
		} else if strings.HasPrefix(want, "pull") {
			status = http.StatusNotFound
		}
		if got := a.want(r, status)["message"]; got != want {
			t.Errorf("message %q, want %q", got, want)
		}
	}

	const text = "<b>Why</b>\r\n\u202e"
	for _, tok := range []string{"mgt_alice", "mgt_alice-cli"} {
		got := a.want(a.edit(tok, "key-1", id, text, 1), http.StatusOK)
		if got["description"] != text || got["description_revision"] != 2.0 || got["description_edited_at"] == nil {
			t.Errorf("%s: got %v", tok, got)
		}
	}
	if got := a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), http.StatusOK); got["description"] != text {
		t.Errorf("GET: got %v", got)
	}

	a.writers["mgt_alice"] = false
	a.want(a.edit("mgt_alice", "key-1", id, text, 1), http.StatusForbidden)
}

func TestHandlerRefusesEdit(t *testing.T) {
	a := newAPI(t, nil)
	for name, tt := range map[string]struct {
		body   string
		status int
	}{
		"empty object":    {`{}`, 422},
		"no text":         {`{"description_revision":1}`, 422},
		"null text":       {`{"description":null,"description_revision":1}`, 422},
		"no revision":     {`{"description":""}`, 422},
		"null revision":   {`{"description":"","description_revision":null}`, 400},
		"zero":            {`{"description":"","description_revision":0}`, 422},
		"fraction":        {`{"description":"","description_revision":1.5}`, 422},
		"string revision": {`{"description":"","description_revision":"1"}`, 400},
		"other field":     {`{"description":"","description_revision":1,"title":"x"}`, 400},
		"large body":      {`{"description":"` + strings.Repeat("a", 16<<10) + `","description_revision":1}`, 413},
	} {
		r := a.request("mgt_alice", pullsPath+"/"+repo+"/description", tt.body)
		r.Header.Set("Idempotency-Key", "key-1")
		t.Run(name, func(*testing.T) { a.want(r, tt.status) })
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}

// Exactly 16 KiB is allowed.
func TestHandlerEditLongest(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, _ := a.open(pullsPath, "open-1")
	const empty = `{"description":"","description_revision":1}`
	text := strings.Repeat("a", 16<<10-len(empty))
	r := a.request("mgt_alice", pullsPath+"/"+id+"/description", strings.Replace(empty, `""`, `"`+text+`"`, 1))
	if got := a.want(r, http.StatusOK); got["description"] != text {
		t.Error("the longest description isn't stored whole")
	}
}

// descriptionPost is an edit of revision 1 with a session that can write to
// acme/app.
func descriptionPost(pull, text string) pulls.DescriptionPost {
	p := commentPost(pull, "", "edit-1", "")
	return pulls.DescriptionPost{
		Org: p.Org, Repo: p.Repo, PullRequestID: pull, Revision: "1", IdempotencyKey: "edit-1", Description: text,
		Confirm: p.Confirm, WriteAccess: p.WriteAccess,
	}
}

func TestPostDescription(t *testing.T) {
	db, cfg := newDatabase(t)
	f, c := newStorage(t)
	c = c.WithToken("mgt_alice")
	pr := mustOpen(t, db, request())
	p := descriptionPost(pr.ID, "Why")

	// wantRefused checks the status and whether the text may be stored.
	wantRefused := func(db *sql.DB, c *client.Client, p pulls.DescriptionPost, status int, want bool) {
		t.Helper()
		maybeStored, err := pulls.PostDescription(t.Context(), db, c, p)
		wantNothingShown(t, false, err, status)
		if maybeStored != want {
			t.Errorf("%v: maybe stored %v, want %v", err, maybeStored, want)
		}
	}
	// repoGone lets storage lose the repository right after the write check.
	repoGone := func(p pulls.DescriptionPost) pulls.DescriptionPost {
		p.WriteAccess = func(context.Context) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.answers["repo"] = refuse(http.StatusNotFound, "")
			return repo, nil
		}
		return p
	}

	refused := p
	refused.Revision = "2"
	wantRefused(db, c, refused, http.StatusConflict, false)
	wantRefused(db, c.WithToken("mgt_bob"), p, http.StatusForbidden, false)
	wantRefused(db, c, repoGone(refused), http.StatusNotFound, false)
	delete(f.answers, "repo")
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("after the refused posts: %+v", got)
	}

	// Both of these come after the commit.
	wantRefused(db, c, repoGone(p), http.StatusNotFound, true)
	delete(f.answers, "repo")
	if got := mustGet(t, db, pr.ID); got.Description != "Why" || got.DescriptionRevision != 2 {
		t.Errorf("after the lost answer: %+v", got)
	}
	if maybeStored, err := pulls.PostDescription(t.Context(), db, c, p); err != nil || !maybeStored {
		t.Errorf("retry: %v, %v", maybeStored, err)
	}
	faulty, lost := losingCommits(t, cfg)
	next := p
	next.Revision, next.IdempotencyKey, next.Description = "2", "edit-2", "Because"
	wantRefused(faulty, c, next, http.StatusServiceUnavailable, true)
	if got := mustGet(t, db, pr.ID); !lost.Load() || got.Description != "Because" || got.DescriptionRevision != 3 {
		t.Errorf("after the lost commit reply: %+v", got)
	}
}

// Every refusal here comes before the commit, so the text can't be stored. The
// database is nil or closed.
func TestPostDescriptionRefused(t *testing.T) {
	storageError := func(status int) error { return &client.Error{StatusCode: status, Message: "sentinel"} }
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	closed := connect(t, cfg)
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	confirm := errors.New("not this form")
	for name, tt := range map[string]struct {
		tok    string
		db     *sql.DB
		change func(*pulls.DescriptionPost)
		write  error
		status int
	}{
		"token refused":      {tok: "mgt_unknown", status: 401},
		"service account":    {tok: "mgt_ci", status: 403},
		"other form":         {change: func(p *pulls.DescriptionPost) { p.Confirm = func(string, string) error { return confirm } }, status: 503},
		"session ended":      {write: storageError(401), status: 401},
		"write denied":       {write: fmt.Errorf("%w: %w", client.ErrWriteDenied, storageError(403)), status: 403},
		"repository gone":    {write: storageError(404), status: 404},
		"write check busy":   {write: storageError(429), status: 429},
		"write check outage": {write: storageError(503), status: 503},
		"bad revision":       {change: func(p *pulls.DescriptionPost) { p.Revision = "x" }, status: 422},
		"malformed pull":     {change: func(p *pulls.DescriptionPost) { p.PullRequestID = "x" }, status: 404},
		"no database":        {db: closed, status: 503},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := newStorage(t)
			if tt.tok == "" {
				tt.tok = "mgt_alice"
			}
			p := descriptionPost(repo, "Why")
			p.WriteAccess = func(context.Context) (string, error) { return repo, tt.write }
			if tt.change != nil {
				tt.change(&p)
			}
			maybeStored, err := pulls.PostDescription(t.Context(), tt.db, c.WithToken(tt.tok), p)
			wantNothingShown(t, false, err, tt.status)
			if maybeStored {
				t.Errorf("%v: the text may be stored", err)
			}
			if name == "other form" && !errors.Is(err, confirm) {
				t.Errorf("got %v, want the error of Confirm", err)
			}
		})
	}
}
