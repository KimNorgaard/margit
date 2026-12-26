// Package reviewdigest computes the request digest of a review operation. The
// forge and storage must agree on it, also when they run different releases. See
// docs/spec/13-storage-api.md, section 17.
package reviewdigest

import (
	"crypto/sha512"
	"encoding/binary"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// prefix separates request digests from other SHA-384 digests.
const prefix = "margit.v1.ReviewRequest\x00"

// Approval holds what the digest of an approval covers.
type Approval struct {
	OperationID   string
	Marker        string
	RepoID        string
	PullRequestID string
	VersionID     string

	// The caller, who is also the reviewer.
	AccountID string
	Subject   string

	// Refs are raw bytes, because Git allows names that aren't UTF-8.
	SourceRef []byte
	TargetRef []byte
	SourceOID string
	TargetOID string
	MergeBase string

	// WithdrawalSeq is the WAL sequence of the latest withdrawal that the
	// request names, or 0 if the request says there is none.
	WithdrawalSeq uint64
}

// Withdrawal holds what the digest of a withdrawal covers.
type Withdrawal struct {
	OperationID   string
	Marker        string
	RepoID        string
	PullRequestID string
	VersionID     string

	// The caller, who can be the reviewer or a repository admin.
	AccountID string
	Subject   string

	// ReviewerAccountID is the account whose approval is withdrawn.
	ReviewerAccountID string
}

// Merge returns the request digest of the merge that b describes, and of its
// cancellation. It ignores b.RequestDigest. It doesn't check b, so the caller
// must.
func Merge(b *margitv1.MergeBinding) []byte {
	return sum(appendValues("merge",
		b.GetOperationId(),
		b.GetMarker(),
		b.GetForgeClientId(),
		b.GetRepoId(),
		b.GetPullRequestId(),
		b.GetVersionId(),
		string(b.GetSourceRef()),
		string(b.GetTargetRef()),
		b.GetSourceOid(),
		b.GetTargetOid(),
		b.GetMergeBase(),
		b.GetActorAccountId(),
		b.GetActorSubject(),
	))
}

// Approve returns the request digest of a. It doesn't check a, so the caller
// must.
func Approve(a Approval) []byte {
	b := appendValues("approve",
		a.OperationID,
		a.Marker,
		a.RepoID,
		a.PullRequestID,
		a.VersionID,
		a.AccountID,
		a.Subject,
		string(a.SourceRef),
		string(a.TargetRef),
		a.SourceOID,
		a.TargetOID,
		a.MergeBase,
	)
	return sum(binary.BigEndian.AppendUint64(b, a.WithdrawalSeq))
}

// Withdraw returns the request digest of w. It doesn't check w, so the caller
// must.
func Withdraw(w Withdrawal) []byte {
	return sum(appendValues("withdraw",
		w.OperationID,
		w.Marker,
		w.RepoID,
		w.PullRequestID,
		w.VersionID,
		w.AccountID,
		w.Subject,
		w.ReviewerAccountID,
	))
}

// appendValues returns the prefix, then kind and each value after its length.
// The lengths keep bytes from moving between neighboring values unnoticed.
func appendValues(kind string, values ...string) []byte {
	b := appendValue([]byte(prefix), kind)
	for _, v := range values {
		b = appendValue(b, v)
	}
	return b
}

func appendValue(b []byte, v string) []byte {
	b = binary.BigEndian.AppendUint64(b, uint64(len(v)))
	return append(b, v...)
}

func sum(b []byte) []byte {
	d := sha512.Sum384(b)
	return d[:]
}
