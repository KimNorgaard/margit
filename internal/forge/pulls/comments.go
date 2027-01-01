package pulls

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// VersionRef names one version of a pull request.
type VersionRef struct {
	RepositoryID, PullRequestID, VersionID string
}

// Position names a line in the diff of one version. The zero value means
// the comment has no position of its own.
type Position struct {
	Path string // raw bytes of the path on this side
	Side string // "old" (merge base) or "new" (source)
	Line int    // one-based
}

// Comment is a published comment on a version or a line in it, or a reply.
type Comment struct {
	ID        string
	ParentID  string // "" unless it is a reply
	Position  Position
	Author    Actor
	Body      string
	CreatedAt time.Time
}

// CommentRequest is the input of AddComment. The pull request, the version, the
// parent or position, the key and the body come from the caller's request, and the
// repository ID and the author from storage's answers.
type CommentRequest struct {
	Version        VersionRef
	ParentID       string // the comment to reply to, or ""
	Position       Position
	Author         Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters
	Body           string
}

// AddComment records a comment on a version, which need not be the current one,
// and returns it. It returns ErrNotFound if the pull request or version isn't in
// the repository, or if the parent isn't a comment on that version. The parent
// can be a reply. The pull request can be closed. The caller checks that a
// position names a line in the diff before recording a new comment.
//
// On every request, retries included, the caller authenticates the author and
// checks write access. The idempotency key belongs to the author's account and
// the repository, and Open, Close and Refresh use the same keys. A retry for the
// same version, parent, position and body returns the comment as first recorded,
// even if the login differs now. Any other use of the key returns ErrConflict,
// also if the version or the parent isn't found.
//
// After any other error the comment may exist, because the reply to the commit
// can be lost. Retrying with the same key is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func AddComment(ctx context.Context, db *sql.DB, r CommentRequest) (Comment, error) {
	if err := r.check(); err != nil {
		return Comment{}, err
	}
	v := r.Version
	k := r.keyUse()
	var c Comment
	err := collabdb.WriteRepository(ctx, db, r.Version.RepositoryID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertComment,
			v.RepositoryID, v.PullRequestID, v.VersionID, newID(time.Now()),
			k.accountID, []byte(r.Author.Subject), k.key, k.digest, r.Body, r.ParentID,
			[]byte(r.Position.Path), r.Position.Side, r.Position.Line)
		if err != nil {
			return fmt.Errorf("pulls: insert comment: %w", err)
		}

		// Without the version or the parent, the insert claimed no key. This is then
		// ErrNotFound, or ErrConflict if an earlier request used the key.
		c, err = commentByKey(ctx, tx, v, k)
		return err
	})
	if err != nil {
		return Comment{}, err
	}
	return c, nil
}

func (r CommentRequest) keyUse() keyUse {
	return keyUse{r.Version.RepositoryID, r.Author.AccountID, r.IdempotencyKey, r.digest()}
}

// replayComment looks up a checked request before inspecting the diff, which
// may no longer be available. ErrNotFound leaves the key free for AddComment.
func replayComment(ctx context.Context, db *sql.DB, r CommentRequest) (Comment, error) {
	var c Comment
	err := collabdb.ReadRepository(ctx, db, r.Version.RepositoryID, func(tx *sql.Tx) error {
		var err error
		c, err = commentByKey(ctx, tx, r.Version, r.keyUse())
		return err
	})
	if err != nil {
		return Comment{}, err
	}
	return c, nil
}

func commentByKey(ctx context.Context, tx *sql.Tx, v VersionRef, k keyUse) (Comment, error) {
	res, err := k.result(ctx, tx)
	if err != nil {
		return Comment{}, err
	}
	return scanComment(tx.QueryRowContext(ctx, selectComment, v.RepositoryID, v.PullRequestID, v.VersionID, res.commentID))
}

// ListComments returns up to limit comments on the version, and whether more
// follow. They are in ascending order of ID, which is oldest first to the
// millisecond. after is the last ID of the previous page, and "" for the first
// page. A comment gets its ID before its commit, so one that commits during
// paging can sort before after and be missed. A reply can come before its
// parent, because the clocks of two pods can differ.
//
// It returns ErrNotFound if the pull request or version isn't in the repository.
// The caller has checked read access to the repository and that limit is
// positive. If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
func ListComments(ctx context.Context, db *sql.DB, v VersionRef, after string, limit int) (comments []Comment, more bool, err error) {
	err = collabdb.ReadRepository(ctx, db, v.RepositoryID, func(tx *sql.Tx) error {
		var found bool
		if err := tx.QueryRowContext(ctx, versionExists, v.RepositoryID, v.PullRequestID, v.VersionID).Scan(&found); err != nil {
			return fmt.Errorf("pulls: look up version: %w", err)
		}
		if !found {
			return ErrNotFound
		}

		// One row past limit tells whether more follow. The cap keeps the sum from
		// overflowing.
		rows, err := tx.QueryContext(ctx, selectComments, v.RepositoryID, v.PullRequestID, v.VersionID, after, min(limit, math.MaxInt-1)+1)
		if err != nil {
			return fmt.Errorf("pulls: list comments: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			c, err := scanComment(rows)
			if err != nil {
				return err
			}
			comments = append(comments, c)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list comments: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(comments) > limit {
		return comments[:limit], true, nil
	}
	return comments, false, nil
}

func (r CommentRequest) check() error {
	if err := checkText("comment", r.Body); err != nil {
		return err
	}
	if p := r.Position; p != (Position{}) {
		if r.ParentID != "" || p.Path == "" || len(p.Path) > maxPathBytes || strings.Contains(p.Path, "\x00") ||
			p.Side != oldSide && p.Side != newSide || p.Line < 1 || p.Line > math.MaxInt32 {
			return fmt.Errorf("%w: invalid comment position", ErrInvalid)
		}
	}
	return checkKey(r.IdempotencyKey)
}

// Keep the digests of comments and replies recorded before line comments.
func (r CommentRequest) digest() []byte {
	if p := r.Position; p != (Position{}) {
		return digestOf("line-comment", r.Version.PullRequestID, r.Version.VersionID, p.Path, p.Side, strconv.Itoa(p.Line), r.Body)
	}
	if r.ParentID != "" {
		return digestOf("reply", r.Version.PullRequestID, r.Version.VersionID, r.ParentID, r.Body)
	}
	return digestOf("comment", r.Version.PullRequestID, r.Version.VersionID, r.Body)
}

// insertComment inserts both rows, or neither if the version or the parent
// doesn't exist or the key is taken. The comment on insertPull describes
// concurrent requests.
const insertComment = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, pull_request_id, version_id, comment_id, account_id, idempotency_key, request_digest)
	SELECT repository_id, pull_request_id, id, $4::text, $5::text, $7::text, $8::bytea
	FROM margit_collaboration.pull_request_versions
	WHERE repository_id = $1 AND pull_request_id = $2 AND id = $3
		AND ($10::text = '' OR EXISTS (
			SELECT FROM margit_collaboration.pull_request_comments
			WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND id = $10::text
		))
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, pull_request_id, version_id, comment_id, account_id
)
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body, parent_id,
	 position_path, position_side, position_line)
SELECT repository_id, pull_request_id, version_id, comment_id, account_id, $6::bytea, $9::text, nullif($10::text, ''),
	nullif($11::bytea, ''::bytea), nullif($12::text, ''), nullif($13::integer, 0)
FROM claimed`

const versionExists = `
SELECT EXISTS (
	SELECT FROM margit_collaboration.pull_request_versions
	WHERE repository_id = $1 AND pull_request_id = $2 AND id = $3
)`

const selectVersionComments = `
SELECT id, coalesce(parent_id, ''), author_account_id, author_subject, body, created_at,
	coalesce(position_path, ''::bytea), coalesce(position_side, ''), coalesce(position_line, 0)
FROM margit_collaboration.pull_request_comments
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 `

const (
	selectComment  = selectVersionComments + `AND id = $4`
	selectComments = selectVersionComments + `AND id > $4 ORDER BY id LIMIT $5`
)

// scanComment reads a row of selectVersionComments.
func scanComment(row interface{ Scan(dest ...any) error }) (Comment, error) {
	var c Comment
	if err := row.Scan(&c.ID, &c.ParentID, &c.Author.AccountID, &c.Author.Subject, &c.Body, &c.CreatedAt,
		&c.Position.Path, &c.Position.Side, &c.Position.Line); err != nil {
		return Comment{}, fmt.Errorf("pulls: read comment: %w", err)
	}
	return c, nil
}
