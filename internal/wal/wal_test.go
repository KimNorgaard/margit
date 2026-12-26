package wal_test

import (
	"bytes"
	"errors"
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
		"approve": approve(), "withdraw": withdraw(), "set ref policy": setPolicy(t),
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

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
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
	for _, e := range []*margitv1.Entry{push(), enableReview(marker), registerPullRequest(), registerVersion(), approve(), withdraw(), setPolicy(f)} {
		b, err := wal.Encode(e, signingtest.Signer())
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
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
