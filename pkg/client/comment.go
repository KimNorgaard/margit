package client

import (
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

var (
	// ErrWriteIntentStale means the forge refused the saved intent (Spec 14 section 5.1).
	ErrWriteIntentStale = errors.New("client: stale write intent")

	// ErrIdempotencyKeyReused means the forge has another request under this key.
	ErrIdempotencyKeyReused = errors.New("client: idempotency key already used")
)

// CommentRequest names the version the person saw. ParentID is empty unless
// the comment replies to another comment on that version.
type CommentRequest struct {
	PullRequestID, VersionID, ParentID string
	Body, Intent, IdempotencyKey       string
}

// Comment is the recorded comment (Spec 14 section 6.6).
type Comment struct {
	ID        string `json:"id"`
	ParentID  string `json:"parent_id,omitzero"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// CheckComment validates r and returns the exact JSON body AddComment sends.
// The 16 KiB limit includes escapes. ErrName and ErrForgeRequest mean the
// request is invalid. No access check is made.
func CheckComment(org, repo string, r CommentRequest) ([]byte, error) {
	_, b, err := prepareComment(org, repo, r)
	return b, err
}

func prepareComment(org, repo string, r CommentRequest) (string, []byte, error) {
	const limit = 16 << 10
	if !ulidForm.MatchString(r.PullRequestID) || !ulidForm.MatchString(r.VersionID) ||
		r.ParentID != "" && !ulidForm.MatchString(r.ParentID) ||
		!forgeMACForm.MatchString(r.Intent) || len(r.IdempotencyKey) > maxIdempotencyKey || !visibleASCII(r.IdempotencyKey) ||
		r.Body == "" || len(r.Body) > limit || !utf8.ValidString(r.Body) || strings.ContainsRune(r.Body, 0) {
		return "", nil, ErrForgeRequest
	}
	path, err := forgePathFor(org, repo, "/pulls/"+r.PullRequestID+"/comments")
	if err != nil {
		return "", nil, err
	}
	b, err := jsonv1.Marshal(struct {
		VersionID string `json:"version_id"`
		Body      string `json:"body"`
		ParentID  string `json:"parent_id,omitempty"`
	}{r.VersionID, r.Body, r.ParentID})
	if err != nil || len(b) > limit {
		return "", nil, ErrForgeRequest
	}
	return path, b, nil
}

// AddComment sends r once and sets no deadline of its own. Get a CheckedWriteIntent
// before confirmation. Before sending, save both origins, the account and repository
// IDs, the request including its intent and fresh key, and the bytes from CheckComment.
//
// Check for ErrOutcomeUnknown first. The comment may exist or still be recorded.
// A retry needs the same request and key, matching saved bytes, fresh identity
// checks and confirmation. Keep the saved intent except as Spec 14 section 5.1
// permits after ErrWriteIntentStale. Stop on ErrIdempotencyKeyReused.
// Neither refusal settles an earlier send. Other errors mean nothing was sent.
func (f *Forge) AddComment(ctx context.Context, org, repo string, r CommentRequest) (*Comment, error) {
	path, body, err := prepareComment(org, repo, r)
	if err != nil {
		return nil, err
	}
	status, answer, err := f.sendWrite(ctx, http.MethodPost, path, writeHeaders{r.Intent, r.IdempotencyKey}, body)
	if err != nil {
		return nil, err
	}
	return commentAnswer(status, answer, r)
}

type writeHeaders struct{ intent, key string }

func (f *Forge) sendWrite(ctx context.Context, method, path string, h writeHeaders, body []byte) (int, []byte, error) {
	one := *f.api
	one.writeIntent, one.writeKey = h.intent, h.key
	resp, err := one.roundTripBody(ctx, method, path, "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, nil, noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, pullViewLimit+1))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, nil))
	}
	return resp.StatusCode, b, nil
}

// Spec 14 section 5.1.1 recognizes only an exact refusal for this route.
// Even a request ID can echo a private value.
func writeMessage(b []byte) string {
	var refusal struct {
		Message string `json:"message"`
	}
	if len(b) > pullViewLimit || json.Unmarshal(b, &refusal, json.RejectUnknownMembers(true)) != nil {
		return ""
	}
	return refusal.Message
}

func writeFailure(status int, message string) error {
	cause := ErrOutcomeUnknown
	if status == http.StatusConflict {
		switch message {
		case "intent value is stale":
			cause = ErrWriteIntentStale
		case reusedMessage:
			cause = ErrIdempotencyKeyReused
		}
	}
	return fmt.Errorf("%w: %w", cause, statusError(status, nil))
}

func commentAnswer(status int, b []byte, r CommentRequest) (*Comment, error) {
	if status != http.StatusCreated || len(b) > pullViewLimit {
		return nil, writeFailure(status, writeMessage(b))
	}

	var out Comment
	// A top-level comment must omit parent_id, even when its value is null.
	var fields struct {
		Parent jsontext.Value `json:"parent_id"`
	}
	if json.Unmarshal(b, &out, json.RejectUnknownMembers(true)) != nil || !ulidForm.MatchString(out.ID) ||
		!pullTime(out.CreatedAt) || out.Body != r.Body || out.ParentID != r.ParentID ||
		r.ParentID == "" && (json.Unmarshal(b, &fields) != nil || len(fields.Parent) != 0) {
		return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, errForgeResponse, statusError(status, nil))
	}
	return &out, nil
}
