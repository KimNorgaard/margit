package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func push() *margitv1.Entry {
	return &margitv1.Entry{
		Seq:    4,
		Time:   timestamppb.New(time.Unix(1_800_000_000, 0)),
		RepoId: "01JF0000000000000000000000",
		Body: &margitv1.Entry_Push{Push: &margitv1.Push{
			Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: "1111111111111111111111111111111111111111"}},
		}},
	}
}

func field(n protowire.Number) []byte {
	b := protowire.AppendTag(nil, n, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from a newer release"))
}

func TestRoundTrip(t *testing.T) {
	e := push()
	e.ReviewSha384, e.RefPolicySha384 = bytes.Repeat([]byte{8}, 48), bytes.Repeat([]byte{10}, 48)
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	se, got, err := wal.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, e) {
		t.Fatalf("entry = %v, want %v", got, e)
	}
	msg := append([]byte("margit.v1.Entry\x00"), se.GetEntry()...)
	if err := signingtest.Verifier(t, fake.New(time.Now)).Verify(t.Context(), "scope", msg, se.GetSignatures()); err != nil {
		t.Fatalf("signatures over the prefixed entry bytes: %v", err)
	}

	// Signatures cover these bytes, so they must decode to the same entry.
	var inner margitv1.Entry
	if err := proto.Unmarshal(se.GetEntry(), &inner); err != nil || !proto.Equal(&inner, e) {
		t.Fatalf("SignedEntry.entry = %v (%v), want %v", &inner, err, e)
	}
}

const marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

func enableReview(marker string) *margitv1.Entry {
	return &margitv1.Entry{Seq: 5, RepoId: "01JF0000000000000000000000", Body: &margitv1.Entry_EnableReview{
		EnableReview: &margitv1.EnableReview{Marker: marker},
	}}
}

func TestEnableReview(t *testing.T) {
	e := enableReview(marker)

	// A field that a later release adds to the body doesn't make it corrupt.
	e.GetEnableReview().ProtoReflect().SetUnknown(field(99))
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	se, got, err := wal.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, e) {
		t.Fatalf("entry = %v, want %v", got, e)
	}

	// The body is field 20 of Entry, with the marker in field 1.
	body := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), marker)
	body = append(body, field(99)...)
	if want := protowire.AppendBytes(protowire.AppendTag(nil, 20, protowire.BytesType), body); !bytes.HasSuffix(se.GetEntry(), want) {
		t.Errorf("entry = %x, want it to end in %x", se.GetEntry(), want)
	}
}

func TestEnableReviewRefused(t *testing.T) {
	for _, m := range []string{
		"", "initial-", strings.TrimPrefix(marker, "initial-"), marker + "0", strings.ToLower(marker),
		"restored-01ARYZ6S41TSV4RRFFQ69G5FAV",
	} {
		e := enableReview(m)
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%q: Encode = %x, %v, want an error", m, b, err)
		}
		eb, err := proto.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := wal.Decode(b); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%q: Decode = %v, want ErrCorrupt", m, err)
		}
	}
}

// Sequence 1 is always the CreateRepository entry.
func TestReviewSequence(t *testing.T) {
	for name, e := range map[string]*margitv1.Entry{
		"enable review": enableReview(marker), "pull request": registerPullRequest(), "version": registerVersion(),
		"approve": approve(), "withdraw": withdraw(), "merge": merge(), "cancel merge": cancelMerge(), "set ref policy": setPolicy(t), "report check": reportCheck(),
	} {
		for seq, ok := range map[uint64]bool{0: false, 1: false, 2: true} {
			e.Seq = seq
			b, err := wal.Encode(e, signingtest.Signer())
			if (err == nil) != ok || (b != nil) != ok {
				t.Errorf("%s at %d: Encode = %x, %v, want success %t", name, seq, b, err, ok)
			}
			_, _, err = wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)}))
			if ok && err != nil || !ok && !errors.Is(err, wal.ErrCorrupt) {
				t.Errorf("%s at %d: Decode = %v, want success %t or ErrCorrupt", name, seq, err, ok)
			}
		}
	}
}

func TestEncodeEnableReviewNil(t *testing.T) {
	for name, body := range map[string]*margitv1.Entry_EnableReview{"wrapper": nil, "message": {}} {
		if b, err := wal.Encode(&margitv1.Entry{Seq: 5, Body: body}, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// Encoding writes unknown fields last, where a decoder takes them over the
// marker that Encode checked.
func TestEncodeEnableReviewOverride(t *testing.T) {
	str := func(n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), v)
	}
	for _, other := range []string{"initial-01BX5ZZKBKACTAV9WEVGEMMVRZ", "restored-01ARYZ6S41TSV4RRFFQ69G5FAV", ""} {
		inBody := enableReview(marker)
		inBody.GetEnableReview().ProtoReflect().SetUnknown(str(1, other))
		inEntry := enableReview(marker)
		inEntry.ProtoReflect().SetUnknown(str(20, string(str(1, other))))
		for name, e := range map[string]*margitv1.Entry{"body": inBody, "entry": inEntry} {
			if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
				t.Errorf("%q in the unknown fields of the %s: Encode = %x, %v, want an error", other, name, b, err)
			}
		}
	}
}

// An unknown field can also hold the whole body, which a decoder takes over the
// body that Encode checked.
func TestEncodeEnableReviewUnknown(t *testing.T) {
	body := func(m string) []byte {
		b, err := proto.Marshal(&margitv1.EnableReview{Marker: m})
		if err != nil {
			t.Fatal(err)
		}
		return protowire.AppendBytes(protowire.AppendTag(nil, 20, protowire.BytesType), b)
	}
	for name, newEntry := range map[string]func() *margitv1.Entry{
		"push":    push,
		"no body": func() *margitv1.Entry { return &margitv1.Entry{Seq: 5} },
	} {
		for _, m := range []string{"", "restored-01ARYZ6S41TSV4RRFFQ69G5FAV", marker} {
			e := newEntry()
			e.ProtoReflect().SetUnknown(body(m))
			if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
				t.Errorf("%s, marker %q: Encode = %x, %v, want an error", name, m, b, err)
			}
		}

		// Other unknown fields are still signed and kept.
		e := newEntry()
		e.ProtoReflect().SetUnknown(field(99))
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		if _, got, err := wal.Decode(b); err != nil || !proto.Equal(got, e) {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, e)
		}
	}

	// Another body, here Push, removes the EnableReview.
	e := enableReview(marker)
	e.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 16, protowire.BytesType), nil))
	if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
		t.Errorf("push over enable review: Encode = %x, %v, want an error", b, err)
	}
}

const (
	accountID     = "01ARYZ6S41TSV4RRFFQ69G5FA0"
	pullRequestID = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	versionID     = "01ARYZ6S41TSV4RRFFQ69G5FA2"
)

var alice = authn.HumanSubject("https://issuer.example", "alice")

func reviewVersion() *margitv1.ReviewVersion {
	return &margitv1.ReviewVersion{
		AuthorAccountId: accountID, AuthorSubject: alice,
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
}

func registerPullRequest() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 6, RepoId: "01JF0000000000000000000000", Actor: alice, ActorAccountId: accountID,
		Body: &margitv1.Entry_RegisterPullRequest{RegisterPullRequest: &margitv1.RegisterPullRequest{
			PullRequestId: pullRequestID,
			PullRequest: &margitv1.ReviewPullRequest{
				OpenerAccountId: accountID, OpenerSubject: alice,
				SourceRef: []byte("refs/heads/\xff"), TargetRef: []byte("refs/heads/main"), FirstVersionId: versionID,
			},
			FirstVersion: reviewVersion(),
		}},
	}
}

func registerVersion() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 7, RepoId: "01JF0000000000000000000000", Actor: alice, ActorAccountId: accountID,
		Body: &margitv1.Entry_RegisterVersion{RegisterVersion: &margitv1.RegisterVersion{
			PullRequestId: pullRequestID, VersionId: versionID, Version: reviewVersion(),
		}},
	}
}

func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestRegister(t *testing.T) {
	bytesField := func(n protowire.Number, b []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), b)
	}
	pr, ver := registerPullRequest(), registerVersion()

	// A field that a later release adds to the body doesn't make it corrupt.
	pr.GetRegisterPullRequest().ProtoReflect().SetUnknown(field(99))
	ver.GetRegisterVersion().ProtoReflect().SetUnknown(field(99))
	prBody := bytes.Join([][]byte{
		bytesField(1, []byte(pullRequestID)), bytesField(2, marshal(t, pr.GetRegisterPullRequest().GetPullRequest())),
		bytesField(3, marshal(t, reviewVersion())), field(99),
	}, nil)
	verBody := bytes.Join([][]byte{
		bytesField(1, []byte(pullRequestID)), bytesField(2, []byte(versionID)), bytesField(3, marshal(t, reviewVersion())), field(99),
	}, nil)
	for name, tt := range map[string]struct {
		entry *margitv1.Entry
		body  []byte
	}{
		"pull request": {pr, bytesField(21, prBody)},
		"version":      {ver, bytesField(22, verBody)},
	} {
		b, err := wal.Encode(tt.entry, signingtest.Signer())
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		se, got, err := wal.Decode(b)
		if err != nil || !proto.Equal(got, tt.entry) {
			t.Fatalf("%s: Decode = %v, %v, want %v", name, got, err, tt.entry)
		}
		if !bytes.HasSuffix(se.GetEntry(), tt.body) {
			t.Errorf("%s: entry = %x, want it to end in %x", name, se.GetEntry(), tt.body)
		}
	}
}

// The rules for the values themselves are tested in internal/reviewindex.
func TestRegisterRefused(t *testing.T) {
	const other = "01ARYZ6S41TSV4RRFFQ69G5FA3"
	bob := authn.HumanSubject("https://issuer.example", "bob")
	both := map[string]func(*margitv1.Entry, *margitv1.ReviewVersion){
		"no sequence":           func(e *margitv1.Entry, _ *margitv1.ReviewVersion) { e.Seq = 0 },
		"no actor":              func(e *margitv1.Entry, _ *margitv1.ReviewVersion) { e.Actor = "" },
		"no actor account":      func(e *margitv1.Entry, _ *margitv1.ReviewVersion) { e.ActorAccountId = "" },
		"other author":          func(_ *margitv1.Entry, v *margitv1.ReviewVersion) { v.AuthorSubject = bob },
		"other author account":  func(_ *margitv1.Entry, v *margitv1.ReviewVersion) { v.AuthorAccountId = other },
		"no merge base":         func(_ *margitv1.Entry, v *margitv1.ReviewVersion) { v.MergeBase = "" },
		"unknown version field": func(_ *margitv1.Entry, v *margitv1.ReviewVersion) { v.ProtoReflect().SetUnknown(field(99)) },
	}
	tests := map[string]*margitv1.Entry{}
	for name, change := range both {
		e := registerPullRequest()
		change(e, e.GetRegisterPullRequest().GetFirstVersion())
		tests["pull request, "+name] = e
		e = registerVersion()
		change(e, e.GetRegisterVersion().GetVersion())
		tests["version, "+name] = e
	}
	for name, change := range map[string]func(*margitv1.RegisterPullRequest){
		"empty":                func(r *margitv1.RegisterPullRequest) { proto.Reset(r) },
		"no ID":                func(r *margitv1.RegisterPullRequest) { r.PullRequestId = "" },
		"no pull request":      func(r *margitv1.RegisterPullRequest) { r.PullRequest = nil },
		"no first version":     func(r *margitv1.RegisterPullRequest) { r.FirstVersion = nil },
		"no first version ID":  func(r *margitv1.RegisterPullRequest) { r.PullRequest.FirstVersionId = "" },
		"same refs":            func(r *margitv1.RegisterPullRequest) { r.PullRequest.SourceRef = r.GetPullRequest().GetTargetRef() },
		"other opener":         func(r *margitv1.RegisterPullRequest) { r.PullRequest.OpenerSubject = bob },
		"other opener account": func(r *margitv1.RegisterPullRequest) { r.PullRequest.OpenerAccountId = other },
		"unknown field":        func(r *margitv1.RegisterPullRequest) { r.GetPullRequest().ProtoReflect().SetUnknown(field(99)) },
	} {
		e := registerPullRequest()
		change(e.GetRegisterPullRequest())
		tests["pull request, "+name] = e
	}
	for name, change := range map[string]func(*margitv1.RegisterVersion){
		"empty":              func(r *margitv1.RegisterVersion) { proto.Reset(r) },
		"no pull request ID": func(r *margitv1.RegisterVersion) { r.PullRequestId = "" },
		"no ID":              func(r *margitv1.RegisterVersion) { r.VersionId = "" },
		"no version":         func(r *margitv1.RegisterVersion) { r.Version = nil },
	} {
		e := registerVersion()
		change(e.GetRegisterVersion())
		tests["version, "+name] = e
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
		if _, _, err := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)})); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, want ErrCorrupt", name, err)
		}
	}
}

func TestEncodeRegisterNil(t *testing.T) {
	for name, e := range map[string]*margitv1.Entry{
		"pull request wrapper": {Body: (*margitv1.Entry_RegisterPullRequest)(nil)},
		"pull request message": {Body: &margitv1.Entry_RegisterPullRequest{}},
		"version wrapper":      {Body: (*margitv1.Entry_RegisterVersion)(nil)},
		"version message":      {Body: &margitv1.Entry_RegisterVersion{}},
	} {
		e.Seq, e.Actor, e.ActorAccountId = 6, alice, accountID
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// A decoder takes a known field that Encode finds among the unknown ones over
// the value that Encode checked, also when that value is valid.
func TestEncodeRegisterUnknown(t *testing.T) {
	other := registerVersion()
	other.GetRegisterVersion().VersionId = "01ARYZ6S41TSV4RRFFQ69G5FA3"
	otherBody := marshal(t, &margitv1.Entry{Body: other.GetBody()})
	account := marshal(t, &margitv1.Entry{ActorAccountId: "01ARYZ6S41TSV4RRFFQ69G5FA3"})
	policy := marshal(t, &margitv1.Entry{RefPolicySha384: bytes.Repeat([]byte{10}, 48)})
	pushBody := marshal(t, &margitv1.Entry{Body: push().GetBody()})

	inBody := registerPullRequest()
	inBody.GetRegisterPullRequest().ProtoReflect().SetUnknown(marshal(t, &margitv1.RegisterPullRequest{PullRequestId: versionID}))
	tests := map[string]*margitv1.Entry{"ID in the body": inBody}
	for name, tt := range map[string]struct {
		entry   *margitv1.Entry
		unknown []byte
	}{
		"version over push":         {push(), otherBody},
		"version over no body":      {&margitv1.Entry{Seq: 5}, otherBody},
		"version over version":      {registerVersion(), otherBody},
		"version over pull request": {registerPullRequest(), otherBody},
		"push over version":         {registerVersion(), pushBody},
		"actor over pull request":   {registerPullRequest(), account},
		"policy hash over version":  {registerVersion(), policy},
	} {
		tt.entry.ProtoReflect().SetUnknown(tt.unknown)
		tests[name] = tt.entry
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
	}

	// Other unknown fields are still signed and kept.
	e := registerPullRequest()
	e.ProtoReflect().SetUnknown(field(99))
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	if _, got, err := wal.Decode(b); err != nil || !proto.Equal(got, e) {
		t.Errorf("Decode = %v, %v, want %v", got, err, e)
	}
}

const (
	otherID              = "01ARYZ6S41TSV4RRFFQ69G5FA3"
	reviewerCredentialID = "01ARYZ6S41TSV4RRFFQ69G5FA4"
	requestID            = "01ARYZ6S41TSV4RRFFQ69G5FB1"
)

func approve() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 8, RepoId: "01JF0000000000000000000000", Actor: alice, ActorAccountId: accountID, ActorTokenId: reviewerCredentialID,
		Body: &margitv1.Entry_Approve{Approve: &margitv1.Approve{
			OperationId: otherID, RequestDigest: bytes.Repeat([]byte{1}, 48), PullRequestId: pullRequestID, VersionId: versionID,
			SourceRef: []byte("refs/heads/\xff"), TargetRef: []byte("refs/heads/main"),
			SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
			Approval: &margitv1.ReviewApproval{
				ReviewerSubject: alice, TokenId: reviewerCredentialID, CredentialIssuedAt: timestamppb.New(ulid.Time(reviewerCredentialID)),
			},
		}},
	}
}

// withdraw is by an admin, so the reviewer is another account.
func withdraw() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 9, RepoId: "01JF0000000000000000000000", Actor: alice, ActorAccountId: accountID, ActorTokenId: reviewerCredentialID,
		Body: &margitv1.Entry_Withdraw{Withdraw: &margitv1.Withdraw{
			OperationId: reviewerCredentialID, RequestDigest: bytes.Repeat([]byte{2}, 48), PullRequestId: pullRequestID, VersionId: versionID,
			ReviewerAccountId: otherID,
			Withdrawal:        &margitv1.ReviewWithdrawal{WithdrawerAccountId: accountID, WithdrawerSubject: alice},
		}},
	}
}

func TestVote(t *testing.T) {
	again := approve()
	again.GetApprove().LatestWithdrawalSeq = 7
	own := withdraw()
	own.GetWithdraw().ReviewerAccountId = accountID

	// A field that a later release adds to the body doesn't make it corrupt.
	newer, newerWithdraw := approve(), withdraw()
	newer.GetApprove().ProtoReflect().SetUnknown(field(99))
	newerWithdraw.GetWithdraw().ProtoReflect().SetUnknown(field(99))

	for name, tt := range map[string]struct {
		entry *margitv1.Entry
		field protowire.Number
		body  proto.Message
	}{
		"approve after a withdrawal":  {again, 23, again.GetApprove()},
		"first approval":              {approve(), 23, approve().GetApprove()},
		"approve with a new field":    {newer, 23, newer.GetApprove()},
		"withdraw by an admin":        {withdraw(), 24, withdraw().GetWithdraw()},
		"withdraw by the reviewer":    {own, 24, own.GetWithdraw()},
		"withdrawal with a new field": {newerWithdraw, 24, newerWithdraw.GetWithdraw()},
	} {
		b, err := wal.Encode(tt.entry, signingtest.Signer())
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		se, got, err := wal.Decode(b)
		if err != nil || !proto.Equal(got, tt.entry) {
			t.Fatalf("%s: Decode = %v, %v, want %v", name, got, err, tt.entry)
		}
		if want := protowire.AppendBytes(protowire.AppendTag(nil, tt.field, protowire.BytesType), marshal(t, tt.body)); !bytes.HasSuffix(se.GetEntry(), want) {
			t.Errorf("%s: entry = %x, want it to end in %x", name, se.GetEntry(), want)
		}
	}
}

// The rules for the values themselves are tested in internal/reviewindex.
func TestVoteRefused(t *testing.T) {
	bob := authn.HumanSubject("https://issuer.example", "bob")
	tests := map[string]*margitv1.Entry{}
	for name, change := range map[string]func(*margitv1.Entry){
		"no sequence":        func(e *margitv1.Entry) { e.Seq = 0 },
		"no actor":           func(e *margitv1.Entry) { e.Actor = "" },
		"other actor":        func(e *margitv1.Entry) { e.Actor = bob },
		"no actor account":   func(e *margitv1.Entry) { e.ActorAccountId = "" },
		"unattributed actor": func(e *margitv1.Entry) { e.ActorAccountId = "unattributed" },
	} {
		tests["approve, "+name], tests["withdraw, "+name] = approve(), withdraw()
		change(tests["approve, "+name])
		change(tests["withdraw, "+name])
	}
	for name, change := range map[string]func(*margitv1.Entry, *margitv1.Approve){
		"empty":                    func(_ *margitv1.Entry, a *margitv1.Approve) { proto.Reset(a) },
		"no operation ID":          func(_ *margitv1.Entry, a *margitv1.Approve) { a.OperationId = "" },
		"no digest":                func(_ *margitv1.Entry, a *margitv1.Approve) { a.RequestDigest = nil },
		"short digest":             func(_ *margitv1.Entry, a *margitv1.Approve) { a.RequestDigest = a.GetRequestDigest()[1:] },
		"no pull request ID":       func(_ *margitv1.Entry, a *margitv1.Approve) { a.PullRequestId = "" },
		"no version ID":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.VersionId = "" },
		"no source ref":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.SourceRef = nil },
		"no target ref":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.TargetRef = nil },
		"same refs":                func(_ *margitv1.Entry, a *margitv1.Approve) { a.SourceRef = a.GetTargetRef() },
		"no source OID":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.SourceOid = "" },
		"no target OID":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.TargetOid = "" },
		"no merge base":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.MergeBase = "" },
		"withdrawal at creation":   func(_ *margitv1.Entry, a *margitv1.Approve) { a.LatestWithdrawalSeq = 1 },
		"withdrawal by this entry": func(e *margitv1.Entry, a *margitv1.Approve) { a.LatestWithdrawalSeq = e.GetSeq() },
		"no approval":              func(_ *margitv1.Entry, a *margitv1.Approve) { a.Approval = nil },
		"other reviewer":           func(_ *margitv1.Entry, a *margitv1.Approve) { a.Approval.ReviewerSubject = bob },
		"no actor token":           func(e *margitv1.Entry, _ *margitv1.Approve) { e.ActorTokenId = "" },
		"other actor token":        func(e *margitv1.Entry, _ *margitv1.Approve) { e.ActorTokenId = otherID },
		"no issue time":            func(_ *margitv1.Entry, a *margitv1.Approve) { a.Approval.CredentialIssuedAt = nil },
		"unknown approval field":   func(_ *margitv1.Entry, a *margitv1.Approve) { a.GetApproval().ProtoReflect().SetUnknown(field(99)) },
	} {
		e := approve()
		change(e, e.GetApprove())
		tests["approve, "+name] = e
	}
	for name, change := range map[string]func(*margitv1.Withdraw){
		"empty":                    func(w *margitv1.Withdraw) { proto.Reset(w) },
		"no operation ID":          func(w *margitv1.Withdraw) { w.OperationId = "" },
		"no digest":                func(w *margitv1.Withdraw) { w.RequestDigest = nil },
		"long digest":              func(w *margitv1.Withdraw) { w.RequestDigest = make([]byte, 49) },
		"no pull request ID":       func(w *margitv1.Withdraw) { w.PullRequestId = "" },
		"no version ID":            func(w *margitv1.Withdraw) { w.VersionId = "" },
		"no reviewer":              func(w *margitv1.Withdraw) { w.ReviewerAccountId = "" },
		"no withdrawal":            func(w *margitv1.Withdraw) { w.Withdrawal = nil },
		"other withdrawer":         func(w *margitv1.Withdraw) { w.Withdrawal.WithdrawerSubject = bob },
		"other withdrawer account": func(w *margitv1.Withdraw) { w.Withdrawal.WithdrawerAccountId = otherID },
		"unknown withdrawal field": func(w *margitv1.Withdraw) { w.GetWithdrawal().ProtoReflect().SetUnknown(field(99)) },
	} {
		e := withdraw()
		change(e.GetWithdraw())
		tests["withdraw, "+name] = e
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
		if _, _, err := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)})); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, want ErrCorrupt", name, err)
		}
	}
}

// Decoding would hide each of these. It cuts the nanos to 32 bits, keeps a field
// with another wire type as an unknown one, and takes the last of several bodies.
func TestApproveStored(t *testing.T) {
	entry := marshal(t, approve())
	issued := approve().GetApprove().GetApproval().GetCredentialIssuedAt()
	nanos := func(high uint64) []byte {
		b := protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), uint64(issued.GetNanos())+high)
		return bytesField(23, bytesField(11, bytesField(3, b)))
	}
	for name, tc := range map[string]struct {
		stored []byte
		ok     bool
	}{
		"valid":                         {entry, true},
		"nanos joined from two":         {slices.Concat(entry, nanos(0)), true},
		"nanos over 32 bits":            {slices.Concat(entry, nanos(1<<32)), false},
		"nanos over 32 bits, first":     {slices.Concat(nanos(1<<32), entry), false},
		"nanos over 32 bits, push":      {slices.Concat(nanos(1<<32), marshal(t, push())), false},
		"nanos over 63 bits":            {slices.Concat(entry, nanos(1<<63)), false},
		"body with another wire type":   {slices.Concat(entry, varintField(23)), false},
		"only a varint body":            {slices.Concat([]byte{1 << 3, 8}, varintField(23)), false},
		"approval with a varint":        {slices.Concat(entry, bytesField(23, varintField(11))), false},
		"approval that isn't a message": {slices.Concat(entry, bytesField(23, bytesField(11, []byte{0xff}))), false},
	} {
		_, got, err := wal.Decode(signedBytes(t, tc.stored))
		if tc.ok != (err == nil) || tc.ok && !proto.Equal(got, approve()) || !tc.ok && (got != nil || !errors.Is(err, wal.ErrCorrupt)) {
			t.Errorf("%s: Decode = %v, %v, want success %t or ErrCorrupt", name, got, err, tc.ok)
		}
	}
}

func TestEncodeVoteNil(t *testing.T) {
	for name, e := range map[string]*margitv1.Entry{
		"approve wrapper":  {Body: (*margitv1.Entry_Approve)(nil)},
		"approve message":  {Body: &margitv1.Entry_Approve{}},
		"withdraw wrapper": {Body: (*margitv1.Entry_Withdraw)(nil)},
		"withdraw message": {Body: &margitv1.Entry_Withdraw{}},
	} {
		e.Seq, e.Actor, e.ActorAccountId, e.ActorTokenId = 8, alice, accountID, reviewerCredentialID
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// A decoder takes a known field that Encode finds among the unknown ones over
// the value that Encode checked, also when that value is valid.
func TestEncodeVoteUnknown(t *testing.T) {
	inApprove, inWithdraw := approve(), withdraw()
	inApprove.GetApprove().ProtoReflect().SetUnknown(marshal(t, &margitv1.Approve{VersionId: otherID}))
	inWithdraw.GetWithdraw().ProtoReflect().SetUnknown(marshal(t, &margitv1.Withdraw{ReviewerAccountId: accountID}))
	policyApprove, policyWithdraw := approve(), withdraw()
	policy := marshal(t, &margitv1.Entry{RefPolicySha384: bytes.Repeat([]byte{10}, 48)})
	policyApprove.ProtoReflect().SetUnknown(policy)
	policyWithdraw.ProtoReflect().SetUnknown(policy)
	tests := map[string]*margitv1.Entry{
		"version in approve": inApprove, "reviewer in withdraw": inWithdraw,
		"policy hash over approve": policyApprove, "policy hash over withdraw": policyWithdraw,
	}
	for name, tt := range map[string]struct{ entry, unknown *margitv1.Entry }{
		"approve over push":     {push(), approve()},
		"withdraw over push":    {push(), withdraw()},
		"withdraw over approve": {approve(), withdraw()},
		"approve over withdraw": {withdraw(), approve()},
		"push over approve":     {approve(), push()},
		"push over withdraw":    {withdraw(), push()},
	} {
		tt.entry.ProtoReflect().SetUnknown(marshal(t, &margitv1.Entry{Body: tt.unknown.GetBody()}))
		tests[name] = tt.entry
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

func mergeBinding() *margitv1.MergeBinding {
	return &margitv1.MergeBinding{
		OperationId: otherID, RequestDigest: bytes.Repeat([]byte{3}, 48), Marker: marker, ForgeClientId: "forge-1",
		RepoId: "01JF0000000000000000000000", PullRequestId: pullRequestID, VersionId: versionID,
		SourceRef: []byte("refs/heads/topic"), TargetRef: []byte("refs/heads/\xff"),
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("b", 40),
		ActorAccountId: accountID, ActorSubject: alice,
	}
}

func merge() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 10, RepoId: "01JF0000000000000000000000", Actor: alice, ActorAccountId: accountID, ActorTokenId: reviewerCredentialID,
		Body: &margitv1.Entry_Push{Push: &margitv1.Push{
			Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/\xff"), OldOid: strings.Repeat("b", 40), NewOid: strings.Repeat("a", 40)}},
			Merge:   mergeBinding(),
		}},
	}
}

func cancelMerge() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 11, RepoId: "01JF0000000000000000000000", Actor: "forge:forge-1", RequestId: requestID,
		Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: mergeBinding()}},
	}
}

// maxBinding is the limit in docs/adr/0089-review-index.md.
const maxBinding = 3584

// padding returns n bytes of a binding, which hold only its source ref. n must
// leave the ref a 2-byte length.
func padding(t *testing.T, n int) []byte {
	t.Helper()
	b := bytesField(8, make([]byte, n-3))
	if len(b) != n {
		t.Fatalf("padding has %d bytes, want %d", len(b), n)
	}
	return b
}

func TestMerge(t *testing.T) {
	binding := marshal(t, mergeBinding())
	updates := marshal(t, &margitv1.Push{Updates: merge().GetPush().GetUpdates()})

	// A field that a later release adds to the body doesn't make it corrupt.
	newer, newerCancel := merge(), cancelMerge()
	newer.GetPush().ProtoReflect().SetUnknown(field(99))
	newerCancel.GetCancelMerge().ProtoReflect().SetUnknown(field(99))

	// Storage refuses to merge these, and the forge must still be able to cancel.
	diverged, equal := cancelMerge(), cancelMerge()
	diverged.GetCancelMerge().Merge.MergeBase = strings.Repeat("c", 40)
	equal.GetCancelMerge().Merge.SourceOid = strings.Repeat("b", 40)

	for name, tt := range map[string]struct {
		entry *margitv1.Entry
		body  []byte
	}{
		"merge":                   {merge(), bytesField(16, append(updates, bytesField(3, binding)...))},
		"merge with a new field":  {newer, bytesField(16, bytes.Join([][]byte{updates, bytesField(3, binding), field(99)}, nil))},
		"cancel":                  {cancelMerge(), bytesField(25, bytesField(1, binding))},
		"cancel with a new field": {newerCancel, bytesField(25, append(bytesField(1, binding), field(99)...))},
		"cancel a diverged merge": {diverged, bytesField(25, bytesField(1, marshal(t, diverged.GetCancelMerge().GetMerge())))},
		"cancel an empty merge":   {equal, bytesField(25, bytesField(1, marshal(t, equal.GetCancelMerge().GetMerge())))},
	} {
		b, err := wal.Encode(tt.entry, signingtest.Signer())
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		se, got, err := wal.Decode(b)
		if err != nil || !proto.Equal(got, tt.entry) {
			t.Fatalf("%s: Decode = %v, %v, want %v", name, got, err, tt.entry)
		}
		if !bytes.HasSuffix(se.GetEntry(), tt.body) {
			t.Errorf("%s: entry = %x, want it to end in %x", name, se.GetEntry(), tt.body)
		}
	}
}

// The rules for the values themselves are tested in internal/reviewindex.
func TestMergeRefused(t *testing.T) {
	bob := authn.HumanSubject("https://issuer.example", "bob")
	tests := map[string]*margitv1.Entry{}
	for name, change := range map[string]func(*margitv1.Entry, *margitv1.MergeBinding){
		"empty binding":               func(_ *margitv1.Entry, b *margitv1.MergeBinding) { proto.Reset(b) },
		"no digest":                   func(_ *margitv1.Entry, b *margitv1.MergeBinding) { b.RequestDigest = nil },
		"restored marker":             func(_ *margitv1.Entry, b *margitv1.MergeBinding) { b.Marker = "restored-" + otherID },
		"unknown binding field":       func(_ *margitv1.Entry, b *margitv1.MergeBinding) { b.ProtoReflect().SetUnknown(field(99)) },
		"other repository":            func(_ *margitv1.Entry, b *margitv1.MergeBinding) { b.RepoId = otherID },
		"entry of another repository": func(e *margitv1.Entry, _ *margitv1.MergeBinding) { e.RepoId = otherID },
	} {
		m, c := merge(), cancelMerge()
		change(m, m.GetPush().GetMerge())
		change(c, c.GetCancelMerge().GetMerge())
		tests["merge, "+name], tests["cancel, "+name] = m, c
	}
	for name, change := range map[string]func(*margitv1.Entry, *margitv1.Push){
		"no actor":          func(e *margitv1.Entry, _ *margitv1.Push) { e.Actor = "" },
		"other actor":       func(e *margitv1.Entry, _ *margitv1.Push) { e.Actor = bob },
		"no account":        func(e *margitv1.Entry, _ *margitv1.Push) { e.ActorAccountId = "" },
		"other account":     func(e *margitv1.Entry, _ *margitv1.Push) { e.ActorAccountId = otherID },
		"diverged branches": func(_ *margitv1.Entry, p *margitv1.Push) { p.Merge.MergeBase = strings.Repeat("c", 40) },
		"equal tips": func(_ *margitv1.Entry, p *margitv1.Push) {
			p.Merge.SourceOid, p.Updates[0].NewOid = p.GetMerge().GetTargetOid(), p.GetMerge().GetTargetOid()
		},
		"pack":      func(_ *margitv1.Entry, p *margitv1.Push) { p.Pack = &margitv1.Pack{} },
		"no update": func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates = nil },
		"another update": func(_ *margitv1.Entry, p *margitv1.Push) {
			p.Updates = append(p.Updates, push().GetPush().GetUpdates()...)
		},
		"source ref":     func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates[0].Ref = p.GetMerge().GetSourceRef() },
		"new target ref": func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates[0].OldOid = "" },
		"other old OID":  func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates[0].OldOid = strings.Repeat("c", 40) },
		"deletion":       func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates[0].NewOid = "" },
		"other new OID":  func(_ *margitv1.Entry, p *margitv1.Push) { p.Updates[0].NewOid = strings.Repeat("c", 40) },
	} {
		e := merge()
		change(e, e.GetPush())
		tests["merge, "+name] = e
	}
	for name, change := range map[string]func(*margitv1.Entry){
		"no binding":                       func(e *margitv1.Entry) { e.GetCancelMerge().Merge = nil },
		"no actor":                         func(e *margitv1.Entry) { e.Actor = "" },
		"person":                           func(e *margitv1.Entry) { e.Actor = alice },
		"bare actor":                       func(e *margitv1.Entry) { e.Actor = "forge-1" },
		"operator":                         func(e *margitv1.Entry) { e.Actor = "operator" },
		"service account of the same name": func(e *margitv1.Entry) { e.Actor = "serviceaccount:forge-1" },
		"actor of another client":          func(e *margitv1.Entry) { e.Actor = "forge:forge-2" },
		"binding of another client":        func(e *margitv1.Entry) { e.GetCancelMerge().Merge.ForgeClientId = "forge-2" },
		"token":                            func(e *margitv1.Entry) { e.ActorTokenId = reviewerCredentialID },
		"account":                          func(e *margitv1.Entry) { e.ActorAccountId = accountID },
		"no request ID":                    func(e *margitv1.Entry) { e.RequestId = "" },
		"request ID that is no ULID":       func(e *margitv1.Entry) { e.RequestId = "request-1" },
		"lowercase request ID":             func(e *margitv1.Entry) { e.RequestId = strings.ToLower(requestID) },
	} {
		e := cancelMerge()
		change(e)
		tests["cancel, "+name] = e
	}
	for name, e := range tests {
		b, encErr := wal.Encode(e, signingtest.Signer())
		if b != nil || encErr == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, encErr)
		}
		_, _, decErr := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)}))
		if !errors.Is(decErr, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, want ErrCorrupt", name, decErr)
		}

		// Errors end up in logs and verify reports, which may name neither the
		// client nor what it wanted to merge.
		text := fmt.Sprint(encErr, decErr)
		for _, secret := range []string{"forge-1", "forge-2", otherID, marker, pullRequestID, versionID, "topic", strings.Repeat("a", 40), strings.Repeat("b", 40), accountID, alice} {
			if strings.Contains(text, secret) {
				t.Errorf("%s: error %q holds %q", name, text, secret)
			}
		}
	}
	for name, body := range map[string]*margitv1.Entry_CancelMerge{"wrapper": nil, "message": {}} {
		if b, err := wal.Encode(&margitv1.Entry{Seq: 11, Body: body}, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("cancel, nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// Only a cancellation may name a forge client as its actor, because WAL read
// hides the client ID in no other entry.
func TestForgeActorReserved(t *testing.T) {
	const actor = "forge:client-7"
	unknownBody := &margitv1.Entry{Seq: 11}
	unknownBody.ProtoReflect().SetUnknown(field(97))
	tests := map[string]*margitv1.Entry{
		"push": push(), "merge": merge(), "enable review": enableReview(marker),
		"pull request": registerPullRequest(), "version": registerVersion(), "approve": approve(), "withdraw": withdraw(), "set ref policy": setPolicy(t), "report check": reportCheck(),
		"create repository":  {Seq: 1, Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{}}},
		"set default branch": {Seq: 11, Body: &margitv1.Entry_SetDefaultBranch{SetDefaultBranch: &margitv1.SetDefaultBranch{}}},
		"set visibility":     {Seq: 11, Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{}}},
		"no body":            {Seq: 11}, "unknown body": unknownBody,
	}
	for _, e := range tests {
		e.Actor = actor
	}

	noClient := push()
	noClient.Actor = "forge:"
	tests["no client ID"] = noClient

	for name, e := range tests {
		b, encErr := wal.Encode(e, signingtest.Signer())
		_, _, decErr := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)}))
		if b != nil || encErr == nil || !errors.Is(decErr, wal.ErrCorrupt) {
			t.Errorf("%s: Encode = %x, %v, Decode = %v, want an error and ErrCorrupt", name, b, encErr, decErr)
		}
		for _, err := range []error{encErr, decErr} {
			if text := fmt.Sprint(err); !strings.Contains(text, "the actor is a forge client") || strings.Contains(text, "client-7") {
				t.Errorf("%s: error %q, want the reason without the client ID", name, text)
			}
		}
	}

	// A decoder takes this actor over the one in the entry. Encode refuses it as a
	// known field among the unknown ones.
	hidden := push()
	hidden.ProtoReflect().SetUnknown(bytesField(4, []byte(actor)))
	b, encErr := wal.Encode(hidden, noSigner{t})
	_, _, decErr := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, hidden)}))
	if b != nil || encErr == nil || !errors.Is(decErr, wal.ErrCorrupt) || strings.Contains(fmt.Sprint(encErr, decErr), "client-7") {
		t.Errorf("actor in unknown fields: Encode = %x, %v, Decode = %v, want errors without the client ID", b, encErr, decErr)
	}

	// A subject that only resembles the form is an ordinary actor.
	e := push()
	e.Actor = "serviceaccount:forge"
	if _, err := wal.Encode(e, signingtest.Signer()); err != nil {
		t.Errorf("service account named forge: Encode: %v", err)
	}
}

// The limit is on the bytes as received. A decoder keeps the last value of a
// field and joins bindings, so the padding is gone after decoding.
func TestMergeBindingSize(t *testing.T) {
	size := len(marshal(t, mergeBinding()))
	for name, tt := range map[string]struct {
		entry *margitv1.Entry
		body  protowire.Number
		merge protowire.Number
	}{
		"merge":  {merge(), 16, 3},
		"cancel": {cancelMerge(), 25, 1},
	} {
		for total, ok := range map[int]bool{maxBinding: true, maxBinding + 1: false} {
			padded := append(bytesField(tt.body, bytesField(tt.merge, padding(t, total-size))), marshal(t, tt.entry)...)
			_, got, err := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: padded}))
			if ok && (err != nil || !proto.Equal(got, tt.entry)) || !ok && !errors.Is(err, wal.ErrCorrupt) {
				t.Errorf("%s of %d bytes: Decode = %v, %v, want success %t", name, total, got, err, ok)
			}
		}
	}
}

// Decode counts a binding that a later body replaces. Encode signs neither size,
// because both hold a known field among the unknown ones.
func TestDiscardedBindingSize(t *testing.T) {
	pushBody := marshal(t, &margitv1.Entry{Body: push().GetBody()})
	for total, ok := range map[int]bool{maxBinding: true, maxBinding + 1: false} {
		for name, unknown := range map[string][]byte{
			"cancel": append(bytesField(25, bytesField(1, padding(t, total))), pushBody...),
			"merge":  bytes.Join([][]byte{bytesField(16, bytesField(3, padding(t, total))), bytesField(25, nil), pushBody}, nil),
		} {
			e := push()
			e.ProtoReflect().SetUnknown(unknown)
			raw := marshal(t, e)
			_, got, err := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: raw}))
			if ok && (err != nil || !proto.Equal(got, push())) || !ok && !errors.Is(err, wal.ErrCorrupt) {
				t.Errorf("%s of %d bytes: Decode = %v, %v, want success %t", name, total, got, err, ok)
			}
			if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
				t.Errorf("%s of %d bytes: Encode = %x, %v, want an error", name, total, b, err)
			}
		}
	}
}

// A decoder takes a field of the wrong wire type for an unknown one, so without
// a check these entries would be an ordinary push, a valid merge or
// cancellation, or an entry of an unknown type.
func TestMergeWireType(t *testing.T) {
	varint := func(n protowire.Number) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), 1)
	}
	inPush, inMerge, inCancel, noBody := push(), merge(), cancelMerge(), &margitv1.Entry{Seq: 11}
	inPush.GetPush().ProtoReflect().SetUnknown(varint(3))
	inMerge.GetPush().ProtoReflect().SetUnknown(varint(3))
	inCancel.GetCancelMerge().ProtoReflect().SetUnknown(varint(1))
	noBody.ProtoReflect().SetUnknown(varint(25))
	for name, e := range map[string]*margitv1.Entry{"push": inPush, "merge": inMerge, "cancel": inCancel, "cancel body": noBody} {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
		if _, _, err := wal.Decode(marshal(t, &margitv1.SignedEntry{Entry: marshal(t, e)})); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, want ErrCorrupt", name, err)
		}
	}
}

// A decoder takes a known field that Encode finds among the unknown ones over
// the value that Encode checked, also when that value is valid.
func TestEncodeMergeUnknown(t *testing.T) {
	inPush, inMerge, inCancel := push(), merge(), cancelMerge()
	inPush.GetPush().ProtoReflect().SetUnknown(marshal(t, &margitv1.Push{Merge: mergeBinding()}))
	inMerge.GetPush().ProtoReflect().SetUnknown(marshal(t, &margitv1.Push{Merge: &margitv1.MergeBinding{VersionId: otherID}}))
	inCancel.GetCancelMerge().ProtoReflect().SetUnknown(marshal(t, &margitv1.CancelMerge{Merge: &margitv1.MergeBinding{VersionId: otherID}}))
	valid := merge()
	valid.GetPush().Merge = nil
	valid.GetPush().ProtoReflect().SetUnknown(marshal(t, &margitv1.Push{Merge: mergeBinding()}))
	tests := map[string]*margitv1.Entry{
		"merge in push": inPush, "valid merge in push": valid, "version in merge": inMerge, "version in cancel": inCancel,
	}
	for name, tt := range map[string]struct{ entry, unknown *margitv1.Entry }{
		"merge over push":   {push(), merge()},
		"push over merge":   {merge(), push()},
		"cancel over push":  {push(), cancelMerge()},
		"cancel over merge": {merge(), cancelMerge()},
		"merge over cancel": {cancelMerge(), merge()},
		"push over cancel":  {cancelMerge(), push()},
	} {
		tt.entry.ProtoReflect().SetUnknown(marshal(t, &margitv1.Entry{Body: tt.unknown.GetBody()}))
		tests[name] = tt.entry
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, signingtest.Signer()); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

func certifiedPush() *margitv1.Entry {
	e := push()
	e.Actor, e.ActorAccountId = alice, accountID
	e.GetPush().Certificate = &margitv1.PushCertificate{
		Fingerprint: bytes.Repeat([]byte{7}, 32), SignatureFormat: "rsa-sha2-512",
	}
	return e
}

// Build the bytes of a future writer without calling the release N encoder.
func TestReadPushCertificate(t *testing.T) {
	e := certifiedPush()
	c := e.GetPush().GetCertificate()
	c.ProtoReflect().SetUnknown(field(99))
	entry := marshal(t, e)
	want := bytesField(1, c.GetFingerprint())
	want = append(want, bytesField(2, []byte(c.GetSignatureFormat()))...)
	want = append(want, field(99)...)
	if !bytes.HasSuffix(entry, bytesField(4, want)) {
		t.Fatalf("entry %x lacks certificate %x at field 4", entry, want)
	}

	sigs, err := signingtest.Signer().Sign(wal.Message(entry))
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	ref := storeAt(t, s, "repos/"+repo+"/wal/00000000000000000004-"+otherID,
		marshal(t, &margitv1.SignedEntry{Entry: entry, Signatures: sigs}))
	_, got, err := wal.Read(t.Context(), s, signingtest.Verifier(t, s), repo, ref)
	if err != nil || !proto.Equal(got, e) {
		t.Fatalf("Read = %v, %v, want %v", got, err, e)
	}
}

func TestPushCertificateRefused(t *testing.T) {
	for name, change := range map[string]func(*margitv1.Entry){
		"first":      func(e *margitv1.Entry) { e.Seq = 1 },
		"no updates": func(e *margitv1.Entry) { e.GetPush().Updates = nil },
		"merge": func(e *margitv1.Entry) {
			e.Body = merge().GetBody()
			e.GetPush().Certificate = certifiedPush().GetPush().GetCertificate()
		},
		"missing account": func(e *margitv1.Entry) { e.ActorAccountId = "" },
		"bad account":     func(e *margitv1.Entry) { e.ActorAccountId = strings.ToLower(accountID) },
		"short":           func(e *margitv1.Entry) { e.GetPush().GetCertificate().Fingerprint = make([]byte, 31) },
		"long":            func(e *margitv1.Entry) { e.GetPush().GetCertificate().Fingerprint = make([]byte, 33) },
		"missing format":  func(e *margitv1.Entry) { e.GetPush().GetCertificate().SignatureFormat = "" },
		"key type":        func(e *margitv1.Entry) { e.GetPush().GetCertificate().SignatureFormat = "ssh-rsa" },
		"unsupported":     func(e *margitv1.Entry) { e.GetPush().GetCertificate().SignatureFormat = "ssh-mldsa87-p384" },
		"wire type": func(e *margitv1.Entry) {
			e.GetPush().Certificate = nil
			e.GetPush().ProtoReflect().SetUnknown(varintField(4))
		},
	} {
		e := certifiedPush()
		change(e)
		if _, _, err := wal.Decode(signedBytes(t, marshal(t, e))); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: Decode = %v, want ErrCorrupt", name, err)
		}
	}
}

func TestPushCertificateReaderOnly(t *testing.T) {
	for _, format := range []string{
		"ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		"rsa-sha2-256", "rsa-sha2-512", "sk-ssh-ed25519@openssh.com", "sk-ecdsa-sha2-nistp256@openssh.com", "ssh-mldsa44-ed25519",
	} {
		e := certifiedPush()
		e.GetPush().GetCertificate().SignatureFormat = format
		if _, got, err := wal.Decode(signedBytes(t, marshal(t, e))); err != nil || !proto.Equal(got, e) {
			t.Fatalf("%s: Decode = %v, %v", format, got, err)
		}
		if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want refusal", format, b, err)
		}
	}

	e := push()
	e.GetPush().ProtoReflect().SetUnknown(bytesField(4, marshal(t, certifiedPush().GetPush().GetCertificate())))
	if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
		t.Errorf("hidden certificate: Encode = %x, %v, want refusal", b, err)
	}
}

// Pushes without a merge or a certificate keep the old rules.
func TestPushWithoutMerge(t *testing.T) {
	first, pack, unknown := push(), push(), push()
	first.Seq = 1
	pack.GetPush().Pack = &margitv1.Pack{Data: &margitv1.ObjectRef{Key: "k", Size: 1}}
	pack.GetPush().Updates = append(pack.GetPush().Updates, &margitv1.RefUpdate{Ref: []byte("refs/tags/v1"), OldOid: "1"})
	unknown.GetPush().ProtoReflect().SetUnknown(field(99))
	for name, e := range map[string]*margitv1.Entry{
		"sequence 1": first, "pack and deletion": pack, "unknown field": unknown,
		"empty": {Seq: 4, Body: &margitv1.Entry_Push{Push: &margitv1.Push{}}},
	} {
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			t.Errorf("%s: Encode: %v", name, err)
			continue
		}
		if _, got, err := wal.Decode(b); err != nil || !proto.Equal(got, e) {
			t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, e)
		}
	}
}

// A body type added by a newer release decodes with no body, and the
// entry's other fields stay readable.
func TestUnknownBody(t *testing.T) {
	eb, err := proto.Marshal(&margitv1.Entry{Seq: 9, RepoId: "r"})
	if err != nil {
		t.Fatal(err)
	}
	eb = append(eb, field(97)...) // a body case no release defines
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb})
	if err != nil {
		t.Fatal(err)
	}

	_, e, err := wal.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if e.GetBody() != nil {
		t.Fatalf("body = %v, want none", e.GetBody())
	}
	if e.GetSeq() != 9 || e.GetRepoId() != "r" {
		t.Fatalf("entry = %v, want seq 9 and repo r", e)
	}
}

func TestUnknownFieldKept(t *testing.T) {
	eb, err := proto.Marshal(push())
	if err != nil {
		t.Fatal(err)
	}
	eb = append(eb, field(99)...)
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb})
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, field(98)...)

	se, e, err := wal.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	out, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, field(99)) {
		t.Error("unknown Entry field lost by Encode")
	}
	seb, err := proto.Marshal(se)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(seb, field(98)) {
		t.Error("unknown SignedEntry field lost by Decode")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, _, err := wal.Decode([]byte{0xff}); err == nil {
		t.Error("Decode of a bad SignedEntry succeeded")
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: []byte{0xff}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := wal.Decode(b); err == nil {
		t.Error("Decode of a bad Entry succeeded")
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(signedBytes(f, marshal(f, certifiedPush())))
	for _, e := range []*margitv1.Entry{push(), enableReview(marker), registerPullRequest(), registerVersion(), approve(), withdraw(), merge(), cancelMerge(), setPolicy(f), reportCheck(), registerAutomatic()} {
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}

	// Exercise the wire checks for pins in each policy separately.
	for _, old := range []bool{true, false} {
		e := setPolicy(f)
		set := e.GetSetRefPolicy()
		if old {
			set.Old = pinnedRules()
		} else {
			set.New.Rules = pinnedRules().GetRules()
			var err error
			if e.RefPolicySha384, err = wal.RefPolicyHash(set.GetNew()); err != nil {
				f.Fatal(err)
			}
		}
		f.Add(signedBytes(f, marshal(f, e)))
	}

	f.Fuzz(func(t *testing.T, b []byte) {
		_, e, err := wal.Decode(b)
		if err != nil {
			return
		}
		if set := e.GetSetRefPolicy(); set != nil {
			if hash, err := wal.RefPolicyHash(set.GetNew()); err != nil || !bytes.Equal(hash, e.GetRefPolicySha384()) {
				t.Fatalf("accepted %v, whose new policy has hash %x, %v", e, hash, err)
			}
			if len(set.GetOld().GetRules()) > 100 {
				t.Fatalf("accepted %d old rules", len(set.GetOld().GetRules()))
			}
		}
		out, err := wal.Encode(e, signingtest.Signer())
		if e.GetPush().GetCertificate() != nil {
			if err == nil || out != nil {
				t.Fatal("encoded a push certificate in the reader release")
			}
			return
		}
		if err != nil && strings.Contains(err.Error(), "known field among the unknown fields") {
			return // Decoding keeps a known field with the wrong wire type as an unknown one.
		}
		if err != nil {
			t.Fatalf("Encode of a decoded entry: %v", err)
		}
		_, e2, err := wal.Decode(out)
		if err != nil {
			t.Fatalf("Decode of a re-encoded entry: %v", err)
		}
		if !proto.Equal(e, e2) {
			t.Fatalf("re-encoded entry differs: %v, want %v", e2, e)
		}
	})
}
