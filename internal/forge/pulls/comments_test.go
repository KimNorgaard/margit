package pulls_test

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// comment returns a request to comment on the version of pr. Its key differs
// from the one of request.
func comment(pr pulls.PullRequest) pulls.CommentRequest {
	return pulls.CommentRequest{
		Version:        pulls.VersionRef{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: pr.Version.ID},
		Author:         pulls.Actor{AccountID: bob, Subject: issuer + "bob\x00\\000"},
		IdempotencyKey: "comment-1",
		Body:           "Caf\u00e9?\n\nSee `a\\b`.",
	}
}

func mustComment(t *testing.T, db *sql.DB, r pulls.CommentRequest) pulls.Comment {
	t.Helper()
	c, err := pulls.AddComment(t.Context(), db, r)
	if err != nil {
		t.Fatalf("AddComment: %v", err)
	}
	return c
}

func wantComments(t *testing.T, db *sql.DB, v pulls.VersionRef, want ...pulls.Comment) {
	t.Helper()
	got, more, err := pulls.ListComments(t.Context(), db, v, "", 100)
	if err != nil || more || !slices.Equal(got, want) {
		t.Errorf("ListComments: got %+v, %v, %v, want %+v", got, more, err, want)
	}
}

func TestCommentAndList(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	r := comment(pr)
	wantComments(t, db, r.Version)

	first := mustComment(t, db, r)
	if first.ID == "" || first.CreatedAt.IsZero() {
		t.Errorf("no ID or time in %+v", first)
	}
	if want := (pulls.Comment{ID: first.ID, Author: r.Author, Body: r.Body, CreatedAt: first.CreatedAt}); first != want {
		t.Errorf("AddComment: got %+v, want %+v", first, want)
	}

	// The same text under another key is another comment, also on a closed pull
	// request.
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	r.IdempotencyKey = "comment-2"
	all := []pulls.Comment{first, mustComment(t, db, r)}
	slices.SortFunc(all, func(a, b pulls.Comment) int { return strings.Compare(a.ID, b.ID) })
	wantComments(t, db, r.Version, all...)

	page, more, err := pulls.ListComments(t.Context(), db, r.Version, "", 1)
	if err != nil || !more || !slices.Equal(page, all[:1]) {
		t.Errorf("first page: got %+v, %v, %v, want %+v and more", page, more, err, all[:1])
	}
	page, more, err = pulls.ListComments(t.Context(), db, r.Version, all[0].ID, 1)
	if err != nil || more || !slices.Equal(page, all[1:]) {
		t.Errorf("last page: got %+v, %v, %v, want only %+v", page, more, err, all[1:])
	}
}

func TestCommentPosition(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	r := comment(pr)
	r.Position = pulls.Position{Path: strings.Repeat("\xff", 4096), Side: "old", Line: math.MaxInt32}
	first := mustComment(t, db, r)
	if first.Position != r.Position {
		t.Fatal("position changed on insert")
	}

	// A later version can have a different file on the same path.
	next := comment(mustRefresh(t, db, refreshing(pr)))
	wantComments(t, db, next.Version)
	if got := mustComment(t, db, r); got != first {
		t.Error("retry after refresh changed the comment")
	}
	for name, change := range map[string]func(*pulls.CommentRequest){
		"no position": func(q *pulls.CommentRequest) { q.Position = pulls.Position{} },
		"path":        func(q *pulls.CommentRequest) { q.Position.Path = strings.Repeat("\xfe", 4096) },
		"side":        func(q *pulls.CommentRequest) { q.Position.Side = "new" },
		"line":        func(q *pulls.CommentRequest) { q.Position.Line-- },
		"version":     func(q *pulls.CommentRequest) { q.Version = next.Version },
	} {
		reuse := r
		change(&reuse)
		if _, err := pulls.AddComment(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("changed %s: got %v, want ErrConflict", name, err)
		}
	}
	wantComments(t, db, r.Version, first)
	wantComments(t, db, next.Version)
}

func TestCommentPositionInvalid(t *testing.T) {
	for name, change := range map[string]func(*pulls.CommentRequest){
		"reply":        func(r *pulls.CommentRequest) { r.ParentID = alice },
		"empty path":   func(r *pulls.CommentRequest) { r.Position.Path = "" },
		"long path":    func(r *pulls.CommentRequest) { r.Position.Path = strings.Repeat("a", 4097) },
		"NUL in path":  func(r *pulls.CommentRequest) { r.Position.Path = "a\x00b" },
		"empty side":   func(r *pulls.CommentRequest) { r.Position.Side = "" },
		"unknown side": func(r *pulls.CommentRequest) { r.Position.Side = "left" },
		"zero line":    func(r *pulls.CommentRequest) { r.Position.Line = 0 },
		"negative":     func(r *pulls.CommentRequest) { r.Position.Line = -1 },
		"overflow":     func(r *pulls.CommentRequest) { r.Position.Line = math.MaxInt32; r.Position.Line++ },
	} {
		r := comment(pulls.PullRequest{})
		r.Position = pulls.Position{Path: "a", Side: "new", Line: 1}
		change(&r)
		if _, err := pulls.AddComment(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestListCommentsLargestLimit(t *testing.T) {
	db, _ := newDatabase(t)
	r := comment(mustOpen(t, db, request()))
	for _, limit := range []int{math.MaxInt - 1, math.MaxInt} {
		if got, more, err := pulls.ListComments(t.Context(), db, r.Version, "", limit); err != nil || more || len(got) != 0 {
			t.Errorf("no comments, limit %d: got %+v, %v, %v, want none", limit, got, more, err)
		}
	}
	want := []pulls.Comment{mustComment(t, db, r)}
	for _, limit := range []int{math.MaxInt - 1, math.MaxInt} {
		if got, more, err := pulls.ListComments(t.Context(), db, r.Version, "", limit); err != nil || more || !slices.Equal(got, want) {
			t.Errorf("one comment, limit %d: got %+v, %v, %v, want %+v", limit, got, more, err, want)
		}
	}
}

// A version is found only under its own repository and pull request.
func TestCommentScope(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	open := request()
	open.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open)

	r := comment(pr)
	for name, change := range map[string]func(*pulls.VersionRef){
		"other repository":                func(v *pulls.VersionRef) { v.RepositoryID = otherRepo },
		"unknown pull request":            func(v *pulls.VersionRef) { v.PullRequestID = alice },
		"unknown version":                 func(v *pulls.VersionRef) { v.VersionID = alice },
		"version of another pull request": func(v *pulls.VersionRef) { v.VersionID = other.Version.ID },
	} {
		foreign := r
		change(&foreign.Version)
		if got, err := pulls.AddComment(t.Context(), db, foreign); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("%s: AddComment got %+v, %v, want ErrNotFound", name, got, err)
		}
		if got, _, err := pulls.ListComments(t.Context(), db, foreign.Version, "", 1); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("%s: ListComments got %+v, %v, want ErrNotFound", name, got, err)
		}
	}

	// The refused requests left the key free.
	got := mustComment(t, db, r)
	wantComments(t, db, r.Version, got)
	wantComments(t, db, comment(other).Version)
}

func TestCommentReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	open := request()
	open.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open)

	r := comment(pr)
	first := mustComment(t, db, r)
	otherLogin := r
	otherLogin.Author.Subject = issuer + "bob-cli"
	for name, retry := range map[string]pulls.CommentRequest{"same": r, "other login": otherLogin} {
		if got := mustComment(t, db, retry); got != first {
			t.Errorf("%s: got %+v, want %+v", name, got, first)
		}
	}

	// A used key is a conflict even if the version isn't found.
	otherBody, otherVersion, foreignVersion, unknownVersion := r, r, r, r
	otherBody.Body = "Other"
	otherVersion.Version = comment(other).Version
	foreignVersion.Version.PullRequestID = other.ID
	unknownVersion.Version.VersionID = alice
	for name, reuse := range map[string]pulls.CommentRequest{
		"other body":                      otherBody,
		"other version":                   otherVersion,
		"version of another pull request": foreignVersion,
		"unknown version":                 unknownVersion,
	} {
		if got, err := pulls.AddComment(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("%s: got %+v, %v, want ErrConflict", name, got, err)
		}
	}

	// Another account can use the same key.
	otherAuthor := r
	otherAuthor.Author = pulls.Actor{AccountID: alice, Subject: issuer + "alice"}
	if got := mustComment(t, db, otherAuthor); got.ID == first.ID || got.Author != otherAuthor.Author {
		t.Errorf("other author: got %+v, want a comment of their own", got)
	}
}

// A key belongs to one request, whichever operation that was.
func TestKeySharedByOperations(t *testing.T) {
	db, _ := newDatabase(t)
	open := request()
	pr := mustOpen(t, db, open)

	r := comment(pr)
	r.Author, r.IdempotencyKey = open.Opener, open.IdempotencyKey
	if got, err := pulls.AddComment(t.Context(), db, r); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("comment with the key of a pull request: got %+v, %v, want ErrConflict", got, err)
	}
	wantComments(t, db, r.Version)

	r.IdempotencyKey = "comment-1"
	first := mustComment(t, db, r)
	reuse := open
	reuse.IdempotencyKey = r.IdempotencyKey
	if got, err := pulls.Open(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Open with the key of a comment: got %+v, %v, want ErrConflict", got, err)
	}
	if got, err := pulls.Replay(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("Replay with the key of a comment: got %+v, %v, want ErrConflict", got, err)
	}
	wantRows(t, db, 1)

	// Both requests can still be retried.
	if got := mustOpen(t, db, open); got != pr {
		t.Errorf("Open: got %+v, want %+v", got, pr)
	}
	if got := mustComment(t, db, r); got != first {
		t.Errorf("AddComment: got %+v, want %+v", got, first)
	}
}

// Retries of one Open race with retries of one AddComment under the same key.
// One operation wins, and its retries all get the same result.
func TestConcurrentKeyUse(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	open := request()
	open.IdempotencyKey = "shared"
	r := comment(pr)
	r.Author, r.IdempotencyKey = open.Opener, open.IdempotencyKey

	type result struct {
		op, id string
		err    error
	}
	const n = 8
	start, results := make(chan struct{}), make(chan result, n)
	for i := range n {
		go func() {
			<-start
			if i%2 == 0 {
				got, err := pulls.Open(t.Context(), db, open)
				results <- result{"open", got.ID, err}
				return
			}
			got, err := pulls.AddComment(t.Context(), db, r)
			results <- result{"comment", got.ID, err}
		}()
	}
	close(start)

	won := map[result]int{}
	for range n {
		res := <-results
		switch {
		case res.err == nil:
			won[res]++
		case !errors.Is(res.err, pulls.ErrConflict):
			t.Errorf("%s: got %v, want success or ErrConflict", res.op, res.err)
		}
	}
	if len(won) != 1 {
		t.Fatalf("got the results %v, want one", won)
	}
	for res, count := range won {
		if count != n/2 {
			t.Errorf("%d attempts at %s succeeded, want %d", count, res.op, n/2)
		}
	}

	var requests, comments int
	if err := db.QueryRowContext(t.Context(), `
SELECT (SELECT count(*) FROM margit_collaboration.pull_requests),
	(SELECT count(*) FROM margit_collaboration.pull_request_comments)`).Scan(&requests, &comments); err != nil {
		t.Fatal(err)
	}
	if requests+comments != 2 {
		t.Errorf("%d pull requests and %d comments, want the first pull request and one winner", requests, comments)
	}
}

func TestCommentLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	r := comment(mustOpen(t, db, request()))
	faulty, lost := losingCommits(t, cfg)

	if got, err := pulls.AddComment(t.Context(), faulty, r); err == nil {
		t.Errorf("got %+v without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	stored, _, err := pulls.ListComments(t.Context(), db, r.Version, "", 100)
	if err != nil || len(stored) != 1 {
		t.Fatalf("after the lost reply: got %+v, %v, want one comment", stored, err)
	}
	if got := mustComment(t, db, r); got != stored[0] {
		t.Errorf("retry: got %+v, want %+v", got, stored[0])
	}
	wantComments(t, db, r.Version, stored...)
}

// replyTo returns a request to reply to c on the version of r.
func replyTo(r pulls.CommentRequest, c pulls.Comment, key string) pulls.CommentRequest {
	r.ParentID, r.IdempotencyKey, r.Body = c.ID, key, "Because."
	return r
}

func TestReply(t *testing.T) {
	db, _ := newDatabase(t)
	r := comment(mustOpen(t, db, request()))
	first := mustComment(t, db, r)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)

	req := replyTo(r, first, "reply-1")
	reply := mustComment(t, db, req)
	if want := (pulls.Comment{ID: reply.ID, ParentID: first.ID, Author: req.Author, Body: req.Body, CreatedAt: reply.CreatedAt}); reply != want {
		t.Errorf("reply: got %+v, want %+v", reply, want)
	}
	nested := mustComment(t, db, replyTo(r, reply, "reply-2"))
	if nested.ParentID != reply.ID {
		t.Errorf("reply to a reply: got parent %q, want %q", nested.ParentID, reply.ID)
	}

	all := []pulls.Comment{first, reply, nested}
	slices.SortFunc(all, func(a, b pulls.Comment) int { return strings.Compare(a.ID, b.ID) })
	wantComments(t, db, r.Version, all...)
}

// A parent is found only under the version that the reply names.
func TestReplyScope(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	open := request()
	open.IdempotencyKey = "key-2"
	other := mustOpen(t, db, open)
	open.RepositoryID = otherRepo
	foreign := mustOpen(t, db, open)

	r := comment(pr)
	first := mustComment(t, db, r)
	next := r
	next.Version.VersionID = mustRefresh(t, db, refreshing(pr)).Version.ID
	for name, version := range map[string]pulls.VersionRef{
		"later version":      next.Version,
		"other pull request": comment(other).Version,
		"other repository":   comment(foreign).Version,
	} {
		req := replyTo(r, first, "reply-1")
		req.Version = version
		if got, err := pulls.AddComment(t.Context(), db, req); !errors.Is(err, pulls.ErrNotFound) {
			t.Errorf("%s: got %+v, %v, want ErrNotFound", name, got, err)
		}
		wantComments(t, db, version)
	}
	unknown := replyTo(r, first, "reply-1")
	unknown.ParentID = alice
	if got, err := pulls.AddComment(t.Context(), db, unknown); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("unknown parent: got %+v, %v, want ErrNotFound", got, err)
	}

	// The refused requests left the key free.
	mustComment(t, db, replyTo(r, first, "reply-1"))
}

func TestReplyReplay(t *testing.T) {
	db, _ := newDatabase(t)
	r := comment(mustOpen(t, db, request()))
	first := mustComment(t, db, r)
	r.IdempotencyKey = "comment-2"
	second := mustComment(t, db, r)

	req := replyTo(r, first, "reply-1")
	reply := mustComment(t, db, req)
	if got := mustComment(t, db, req); got != reply {
		t.Errorf("retry: got %+v, want %+v", got, reply)
	}

	// The parent is part of the request, and a used key is a conflict even if the
	// parent isn't found.
	otherParent, noParent, unknownParent, newParent := req, req, req, r
	otherParent.ParentID = second.ID
	noParent.ParentID = ""
	unknownParent.ParentID = alice
	newParent.ParentID = first.ID
	for name, reuse := range map[string]pulls.CommentRequest{
		"other parent":                 otherParent,
		"no parent":                    noParent,
		"unknown parent":               unknownParent,
		"parent under a comment's key": newParent,
	} {
		if got, err := pulls.AddComment(t.Context(), db, reuse); !errors.Is(err, pulls.ErrConflict) {
			t.Errorf("%s: got %+v, %v, want ErrConflict", name, got, err)
		}
	}
}

// AddComment refuses these before it uses the database.
func TestCommentInvalid(t *testing.T) {
	for name, change := range map[string]func(*pulls.CommentRequest){
		"empty body":     func(r *pulls.CommentRequest) { r.Body = "" },
		"NUL in body":    func(r *pulls.CommentRequest) { r.Body = "a\x00b" },
		"body not UTF-8": func(r *pulls.CommentRequest) { r.Body = "caf\xe9" },
		"empty key":      func(r *pulls.CommentRequest) { r.IdempotencyKey = "" },
		"long key":       func(r *pulls.CommentRequest) { r.IdempotencyKey = strings.Repeat("k", 256) },
		"key with space": func(r *pulls.CommentRequest) { r.IdempotencyKey = "a b" },
	} {
		r := comment(pulls.PullRequest{})
		change(&r)
		if got, err := pulls.AddComment(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %+v, %v, want ErrInvalid", name, got, err)
		}
	}
}

func TestCommentRefusesBadStorageValues(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	for name, author := range map[string]pulls.Actor{
		"no account": {AccountID: "", Subject: issuer + "bob"},
		"service":    {AccountID: bob, Subject: "serviceaccount:ci"},
	} {
		r := comment(pr)
		r.Author = author
		if got, err := pulls.AddComment(t.Context(), db, r); err == nil || errors.Is(err, pulls.ErrInvalid) {
			t.Errorf("%s: got %+v, %v, want an error other than ErrInvalid", name, got, err)
		}
	}
	wantComments(t, db, comment(pr).Version)
}
