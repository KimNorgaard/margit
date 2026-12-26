package wal_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	reporter             = "serviceaccount:ci"
	reportID             = "01ARYZ6S41TSV4RRFFQ69G5FA4"
	reporterCredentialID = "01ARYZ6S41TSV4RRFFQ69G5FA5"
)

func reportCheck() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 8, RepoId: "01JF0000000000000000000000", Actor: reporter, ActorTokenId: reporterCredentialID,
		Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{
			Commit: strings.Repeat("a", 40),
			Result: &margitv1.ReviewCheckResult{
				Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_FAILURE, Id: reportID,
				ReporterSubject: reporter, TokenId: reporterCredentialID,
			},
		}},
	}
}

func TestReportCheck(t *testing.T) {
	e := reportCheck()
	e.ReviewSha384, e.RefPolicySha384 = unhex(t, reviewCurrent), unhex(t, threeRulesHash)

	// A field that a later release adds to the body doesn't make it corrupt.
	e.GetReportCheck().ProtoReflect().SetUnknown(field(99))
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	se, got, err := wal.Decode(b)
	if err != nil || !proto.Equal(got, e) {
		t.Fatalf("Decode = %v, %v, want %v", got, err, e)
	}
	if err := signingtest.Verifier(t, fake.New(time.Now)).Verify(t.Context(), "scope", wal.Message(se.GetEntry()), se.GetSignatures()); err != nil {
		t.Errorf("signatures: %v", err)
	}

	// The body is field 27 of Entry, with the commit in field 1 and the result in
	// field 2.
	body := slices.Concat(bytesField(1, []byte(strings.Repeat("a", 40))), bytesField(2, marshal(t, e.GetReportCheck().GetResult())), field(99))
	if want := bytesField(27, body); !strings.HasSuffix(string(se.GetEntry()), string(want)) {
		t.Errorf("entry = %x, want it to end in %x", se.GetEntry(), want)
	}
}

// The rules for the values themselves are tested in internal/reviewindex.
func TestReportCheckRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(e *margitv1.Entry, r *margitv1.ReportCheck)
		want string
	}{
		"empty":             {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { proto.Reset(r) }, "invalid context"},
		"no result":         {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Result = nil }, "invalid context"},
		"no commit":         {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Commit = "" }, "OID"},
		"short commit":      {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Commit = r.GetCommit()[:39] }, "OID"},
		"no state":          {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Result.State = 0 }, "invalid state"},
		"unknown state":     {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Result.State = 6 }, "invalid state"},
		"replaces itself":   {func(e *margitv1.Entry, r *margitv1.ReportCheck) { r.Result.After = e.GetSeq() }, "earlier report"},
		"replaces creation": {func(e *margitv1.Entry, r *margitv1.ReportCheck) { e.Seq, r.Result.After = 2, 1 }, "earlier report"},
		"unknown field":     {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.GetResult().ProtoReflect().SetUnknown(field(99)) }, "unknown field"},
		"password in URL": {func(_ *margitv1.Entry, r *margitv1.ReportCheck) {
			r.Result.TargetUrl = "https://ci:password@ci.example/run/42"
		}, "invalid target URL"},
		"token in URL query": {func(_ *margitv1.Entry, r *margitv1.ReportCheck) {
			r.Result.TargetUrl = "https://ci.example/run/42?access_token=SECRET"
		}, "invalid target URL"},
		"token in URL fragment": {func(_ *margitv1.Entry, r *margitv1.ReportCheck) {
			r.Result.TargetUrl = "https://ci.example/run/42#access%5Ftoken=SECRET"
		}, "invalid target URL"},
		"other reporter":    {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Result.ReporterSubject = "serviceaccount:other" }, "the reporter isn't the entry's actor"},
		"no actor":          {func(e *margitv1.Entry, _ *margitv1.ReportCheck) { e.Actor = "" }, "the reporter isn't the entry's actor"},
		"human reporter":    {func(e *margitv1.Entry, r *margitv1.ReportCheck) { e.Actor, r.Result.ReporterSubject = alice, alice }, "invalid reporter"},
		"other token":       {func(_ *margitv1.Entry, r *margitv1.ReportCheck) { r.Result.TokenId = reportID }, "the token isn't"},
		"no actor token":    {func(e *margitv1.Entry, _ *margitv1.ReportCheck) { e.ActorTokenId = "" }, "the token isn't"},
		"actor has account": {func(e *margitv1.Entry, _ *margitv1.ReportCheck) { e.ActorAccountId = accountID }, "human account"},
	} {
		t.Run(name, func(t *testing.T) {
			e := reportCheck()
			tc.edit(e, e.GetReportCheck())
			if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Encode = %x, %v, want %q", b, err, tc.want)
			}
			if _, got, err := wal.Decode(signedBytes(t, marshal(t, e))); got != nil || !errors.Is(err, wal.ErrCorrupt) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Decode = %v, %v, want ErrCorrupt and %q", got, err, tc.want)
			}
		})
	}
}

// Protobuf encodes a nil body as no body, so signing one would lose the report.
func TestEncodeReportCheckNil(t *testing.T) {
	for name, body := range map[string]*margitv1.Entry_ReportCheck{"wrapper": nil, "message": {}} {
		e := reportCheck()
		e.Body = body
		if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
			t.Errorf("nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// Decoding would hide each of these. It cuts a state to 32 bits, keeps a field
// with another wire type as an unknown one, and takes the last of several bodies.
func TestReportCheckStored(t *testing.T) {
	entry := marshal(t, reportCheck())
	state := func(v uint64) []byte {
		b := protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), v)
		return bytesField(27, bytesField(2, b))
	}
	const success = 1<<32 + 2
	for name, tc := range map[string]struct {
		stored []byte
		ok     bool
	}{
		"valid":                       {entry, true},
		"state joined from two":       {slices.Concat(entry, state(2)), true},
		"state over 32 bits":          {slices.Concat(entry, state(success)), false},
		"state over 32 bits, first":   {slices.Concat(state(success), entry), false},
		"state over 32 bits, push":    {slices.Concat(state(success), marshal(t, push())), false},
		"body with another wire type": {slices.Concat(entry, varintField(27)), false},
		"only a varint body":          {slices.Concat([]byte{1 << 3, 8}, varintField(27)), false},
		"result with a varint":        {slices.Concat(entry, bytesField(27, varintField(2))), false},
		"result that isn't a message": {slices.Concat(entry, bytesField(27, bytesField(2, []byte{0xff}))), false},
	} {
		_, got, err := wal.Decode(signedBytes(t, tc.stored))
		if tc.ok != (err == nil) || !tc.ok && (got != nil || !errors.Is(err, wal.ErrCorrupt)) {
			t.Errorf("%s: Decode = %v, %v, want success %t or ErrCorrupt", name, got, err, tc.ok)
		}
	}
}

// Encoding writes unknown fields last, where a decoder takes them over the
// values that Encode checked.
func TestEncodeReportCheckUnknown(t *testing.T) {
	other := reportCheck()
	other.GetReportCheck().Result.State = margitv1.CheckState_CHECK_STATE_SUCCESS
	otherBody := marshal(t, &margitv1.Entry{Body: other.GetBody()})
	inBody := reportCheck()
	inBody.GetReportCheck().ProtoReflect().SetUnknown(bytesField(1, []byte(strings.Repeat("b", 40))))
	tests := map[string]*margitv1.Entry{"commit in the body": inBody}
	for name, tc := range map[string]struct {
		e       *margitv1.Entry
		unknown []byte
	}{
		"report over report":      {reportCheck(), otherBody},
		"report over push":        {push(), otherBody},
		"push over report":        {reportCheck(), bytesField(16, nil)},
		"report over cancel":      {cancelMerge(), otherBody},
		"cancel over report":      {reportCheck(), marshal(t, &margitv1.Entry{Body: cancelMerge().GetBody()})},
		"policy hash over report": {reportCheck(), bytesField(10, unhex(t, threeRulesHash))},
	} {
		tc.e.ProtoReflect().SetUnknown(tc.unknown)
		tests[name] = tc.e
	}
	for name, e := range tests {
		if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
			t.Errorf("%s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}
