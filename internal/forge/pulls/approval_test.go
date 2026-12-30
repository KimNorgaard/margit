package pulls_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

func approval(pr pulls.PullRequest) reviewdigest.Approval {
	v := pr.Version
	return reviewdigest.Approval{
		RepoID: pr.RepositoryID, PullRequestID: pr.ID, VersionID: v.ID, Marker: marker,
		AccountID: bob, Subject: issuer + "bob\x00\\000", SourceRef: []byte(v.SourceRef), TargetRef: []byte(v.TargetRef),
		SourceOID: v.SourceOID, TargetOID: v.TargetOID, MergeBase: v.MergeBaseOID,
	}
}

func TestApprovalReservation(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := approval(pr)
	a.WithdrawalSeq = math.MaxUint64
	id, err := pulls.ReserveApproval(t.Context(), db, "approve", a)
	if err != nil || id == "" {
		t.Fatalf("reservation: %q, %v", id, err)
	}
	var subject, digest []byte
	var epoch, seq string
	if err := db.QueryRowContext(t.Context(), `
SELECT approval_subject, approval_marker, approval_withdrawal_seq::text, request_digest
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND pull_request_id = $3 AND version_id = $4
	AND idempotency_key = 'approve' AND approval_operation_id = $5`, repo, bob, pr.ID, pr.Version.ID, id).Scan(&subject, &epoch, &seq, &digest); err != nil {
		t.Fatal(err)
	}
	want := a
	want.OperationID = id
	wantDigest := sha512.Sum384(append([]byte("approval\x00"), reviewdigest.Approve(want)...))
	if string(subject) != a.Subject || epoch != marker || seq != "18446744073709551615" || !bytes.Equal(digest, wantDigest[:]) {
		t.Error("the key did not record the login, marker, withdrawal and approval digest")
	}

	// Alice has her own keys. Only storage decides whether she can approve.
	other := a
	other.AccountID, other.Subject = alice, pr.Opener.Subject
	if got, err := pulls.ReserveApproval(t.Context(), db, "approve", other); err != nil || got == id || got == "" {
		t.Errorf("other account: got %q, %v, want another operation", got, err)
	}
	r := comment(pr)
	mustComment(t, db, r)
	if got, err := pulls.ReserveApproval(t.Context(), db, r.IdempotencyKey, a); !errors.Is(err, pulls.ErrConflict) || got != "" {
		t.Errorf("comment key: got %q, %v, want conflict", got, err)
	}
	r.IdempotencyKey = "approve"
	if _, err := pulls.AddComment(t.Context(), db, r); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("comment with approval key: got %v, want conflict", err)
	}
	wantKeys(t, db, 4)
}

func TestApprovalReplay(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := approval(pr)
	refused := func(key string, r reviewdigest.Approval, want error) {
		t.Helper()
		if got, err := pulls.ReserveApproval(t.Context(), db, key, r); !errors.Is(err, want) || got != "" {
			t.Errorf("%s: got %q, %v, want %v", key, got, err, want)
		}
	}
	refused("", a, pulls.ErrInvalid)
	supplied := a
	supplied.OperationID = pr.ID
	refused("caller-id", supplied, pulls.ErrInvalid)
	other := a
	other.RepoID = otherRepo
	refused("approve", other, pulls.ErrNotFound)

	id, err := pulls.ReserveApproval(t.Context(), db, "approve", a)
	if err != nil || id == "" {
		t.Fatalf("reservation: %q, %v", id, err)
	}
	for name, change := range map[string]func(*reviewdigest.Approval){
		"login":      func(r *reviewdigest.Approval) { r.Subject = issuer + "bob\x00other" },
		"withdrawal": func(r *reviewdigest.Approval) { r.WithdrawalSeq = 2 },
		"marker":     func(r *reviewdigest.Approval) { r.Marker = "initial-" + repo },
		"pull":       func(r *reviewdigest.Approval) { r.PullRequestID = r.VersionID },
		"version":    func(r *reviewdigest.Approval) { r.VersionID = r.PullRequestID },
		"source":     func(r *reviewdigest.Approval) { r.SourceRef = []byte("refs/heads/caf\uFFFD") },
		"target":     func(r *reviewdigest.Approval) { r.TargetRef = []byte("refs/heads/another") },
		"head":       func(r *reviewdigest.Approval) { r.SourceOID = strings.Repeat("a", 40) },
		"base":       func(r *reviewdigest.Approval) { r.TargetOID = strings.Repeat("b", 40) },
		"merge-base": func(r *reviewdigest.Approval) { r.MergeBase = strings.Repeat("c", 40) },
	} {
		r := a
		change(&r)
		refused("approve", r, pulls.ErrConflict)
		switch name {
		case "pull", "version":
			refused(name, r, pulls.ErrNotFound)
		case "source", "target", "head", "base", "merge-base":
			refused(name, r, pulls.ErrApprovalComparison)
		}
	}
	wantKeys(t, db, 2)
	mustClose(t, db, closing(mustRefresh(t, db, refreshing(pr))))
	if got, err := pulls.ReserveApproval(t.Context(), db, "approve", a); err != nil || got != id {
		t.Errorf("after refresh and close: got %q, %v, want %q", got, err, id)
	}
}

func TestApprovalRace(t *testing.T) {
	db, cfg := newDatabase(t)
	a := approval(mustOpenRegistered(t, db))
	serve := documentedRole(t, db, cfg)
	type result struct {
		id  string
		err error
	}
	const n = 8
	start, done := make(chan struct{}), make(chan result, n)
	for range n {
		go func() {
			<-start
			id, err := pulls.ReserveApproval(t.Context(), serve, "approve", a)
			done <- result{id, err}
		}()
	}
	close(start)
	var winner string
	for range n {
		got := <-done
		if winner == "" {
			winner = got.id
		}
		if got.err != nil || got.id == "" || winner != got.id {
			t.Errorf("got %q, %v, want one operation %q", got.id, got.err, winner)
		}
	}
	wantKeys(t, db, 2)
}

func TestApprovalLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	a := approval(mustOpenRegistered(t, db))
	faulty, lost := losingCommits(t, cfg)
	if got, err := pulls.ReserveApproval(t.Context(), faulty, "approve", a); err == nil || got != "" || !lost.Load() {
		t.Fatalf("got %q, %v, lost %v, want no ID after losing the commit reply", got, err, lost.Load())
	}
	var id string
	if err := db.QueryRowContext(t.Context(), "SELECT approval_operation_id FROM margit_collaboration.idempotency_keys WHERE idempotency_key = 'approve'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if got, err := pulls.ReserveApproval(t.Context(), db, "approve", a); err != nil || got != id {
		t.Errorf("retry: got %q, %v, want %q", got, err, id)
	}
}
