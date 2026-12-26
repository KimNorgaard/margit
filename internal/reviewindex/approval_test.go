package reviewindex_test

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func approval() *margitv1.ReviewApproval {
	return &margitv1.ReviewApproval{
		ReviewerSubject:    subject("bob"),
		TokenId:            idA,
		CredentialIssuedAt: timestamppb.New(ulid.Time(idA)),
	}
}

func withdrawal() *margitv1.ReviewWithdrawal {
	return &margitv1.ReviewWithdrawal{WithdrawerAccountId: idA, WithdrawerSubject: subject("carol")}
}

func approvalRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x05" + idC + idB + idA), Seq: 1, UncheckedValue: b}
}

func withdrawalRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x06" + idC + idB + idA), Seq: 1, UncheckedValue: b}
}

// The bytes are stored, so they never change.
func TestReviewDecisionBytes(t *testing.T) {
	field := func(num byte, s string) string { return string([]byte{num<<3 | 2, byte(len(s))}) + s }

	a := approval()
	a.TokenId = "0000000Z8Z" + idA[10:]
	a.CredentialIssuedAt = &timestamppb.Timestamp{Seconds: 32, Nanos: 31_000_000}
	r, err := reviewindex.ApprovalRecord(idC, idB, idA, 7, a)
	want := field(1, subject("bob")) + field(2, a.GetTokenId()) + field(3, "\x08\x20\x10\xc0\x8b\xe4\x0e")
	if err != nil || string(r.Key) != "\x05"+idC+idB+idA || r.Seq != 7 || string(r.UncheckedValue) != want {
		t.Errorf("ApprovalRecord = %+v, %v, want value %q", r, err, want)
	}

	r, err = reviewindex.WithdrawalRecord(idC, idB, idA, 8, withdrawal())
	want = field(1, idA) + field(2, subject("carol"))
	if err != nil || string(r.Key) != "\x06"+idC+idB+idA || r.Seq != 8 || string(r.UncheckedValue) != want {
		t.Errorf("WithdrawalRecord = %+v, %v, want value %q", r, err, want)
	}
}

// The largest values pass through a node, and a stored record can have up to
// 4,096 bytes.
func TestReviewDecisionLimits(t *testing.T) {
	longest := subject(strings.Repeat("s", accounts.MaxSubjectSize))
	last := time.Date(9999, 12, 31, 23, 59, 59, 999_000_000, time.UTC)
	a := &margitv1.ReviewApproval{ReviewerSubject: longest, TokenId: ulid.New(last), CredentialIssuedAt: timestamppb.New(last)}
	w := &margitv1.ReviewWithdrawal{WithdrawerAccountId: idC, WithdrawerSubject: longest}

	ar, err := reviewindex.ApprovalRecord(idC, idB, idA, math.MaxUint64, a)
	if err != nil || len(ar.UncheckedValue) != 339 {
		t.Fatalf("ApprovalRecord = %d bytes, %v, want 339", len(ar.UncheckedValue), err)
	}
	wr, err := reviewindex.WithdrawalRecord(idC, idB, idA, math.MaxUint64, w)
	if err != nil || len(wr.UncheckedValue) != 324 {
		t.Fatalf("WithdrawalRecord = %d bytes, %v, want 324", len(wr.UncheckedValue), err)
	}

	n := reviewindex.NewRoot(idA)
	n.Records = []reviewindex.Record{ar, wr}
	parts, err := n.Pack()
	if err != nil || len(parts) != 1 {
		t.Fatalf("Pack = %d parts, %v", len(parts), err)
	}
	n, err = reviewindex.DecodeRoot(parts[0].Bytes, idA)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reviewindex.DecodeApproval(n.Records[0]); err != nil || !proto.Equal(got, a) {
		t.Errorf("DecodeApproval = %v, %v", got, err)
	}
	if got, err := reviewindex.DecodeWithdrawal(n.Records[1]); err != nil || !proto.Equal(got, w) {
		t.Errorf("DecodeWithdrawal = %v, %v", got, err)
	}

	// Decoding keeps the last value of a string that occurs twice, so the
	// padding shows that the size is that of the stored record.
	for size, ok := range map[int]bool{4096: true, 4097: false} {
		pad := func(r reviewindex.Record) reviewindex.Record {
			stored := func(value []byte) int {
				return proto.Size(&margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: value})
			}
			n := size - stored(make([]byte, 1000)) + 1000 - len(r.UncheckedValue) - 3
			b := protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), strings.Repeat("p", n))
			r.UncheckedValue = append(b, r.UncheckedValue...)
			if got := stored(r.UncheckedValue); got != size {
				t.Fatalf("record has %d bytes, want %d", got, size)
			}
			return r
		}
		_, errA := reviewindex.DecodeApproval(pad(approvalRecord(marshal(t, approval()))))
		_, errW := reviewindex.DecodeWithdrawal(pad(withdrawalRecord(marshal(t, withdrawal()))))
		for name, err := range map[string]error{"approval": errA, "withdrawal": errW} {
			if ok != (err == nil) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
				t.Errorf("%s of %d bytes: %v", name, size, err)
			}
		}
	}
}

func TestApprovalValues(t *testing.T) {
	type test struct {
		change func(*margitv1.ReviewApproval)
		ok     bool
	}
	issued := ulid.Time(idA)
	at := func(ts *timestamppb.Timestamp) func(*margitv1.ReviewApproval) {
		return func(a *margitv1.ReviewApproval) { a.CredentialIssuedAt = ts }
	}
	epoch := "0000000000" + idA[10:]
	tests := map[string]test{
		"issued at the epoch": {func(a *margitv1.ReviewApproval) {
			a.TokenId, a.CredentialIssuedAt = epoch, &timestamppb.Timestamp{}
		}, true},
		"unset time at the epoch": {func(a *margitv1.ReviewApproval) { a.TokenId, a.CredentialIssuedAt = epoch, nil }, false},
		"no token":                {func(a *margitv1.ReviewApproval) { a.TokenId = "" }, false},
		"lowercase token":         {func(a *margitv1.ReviewApproval) { a.TokenId = strings.ToLower(idA) }, false},
		"lowercase random part":   {func(a *margitv1.ReviewApproval) { a.TokenId = idA[:10] + strings.ToLower(idA[10:]) }, false},
		"short token":             {func(a *margitv1.ReviewApproval) { a.TokenId = idA[:25] }, false},
		"overflowing token":       {func(a *margitv1.ReviewApproval) { a.TokenId = "8" + idA[1:] }, false},
		"no time":                 {at(nil), false},
		"zero time":               {at(&timestamppb.Timestamp{}), false},
		"a millisecond earlier":   {at(timestamppb.New(issued.Add(-time.Millisecond))), false},
		"a millisecond later":     {at(timestamppb.New(issued.Add(time.Millisecond))), false},
		"a nanosecond later":      {at(timestamppb.New(issued.Add(1))), false},

		// AsTime normalizes this one to the right time.
		"negative nanos": {at(&timestamppb.Timestamp{Seconds: issued.Unix() + 1, Nanos: int32(issued.Nanosecond() - 1e9)}), false},
		"after year 9999": {func(a *margitv1.ReviewApproval) {
			a.TokenId, a.CredentialIssuedAt = idC, timestamppb.New(ulid.Time(idC))
		}, false},
		"unknown field": {func(a *margitv1.ReviewApproval) { a.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"unknown field in the time": {func(a *margitv1.ReviewApproval) {
			a.GetCredentialIssuedAt().ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
		}, false},
		"wrong wire type": {func(a *margitv1.ReviewApproval) { a.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":           {func(a *margitv1.ReviewApproval) { proto.Reset(a) }, false},
	}
	for name, c := range person {
		if c.account == idA {
			tests[name] = test{func(a *margitv1.ReviewApproval) { a.ReviewerSubject = c.subject }, c.ok}
		}
	}
	for name, tt := range tests {
		a := approval()
		tt.change(a)
		r, err := reviewindex.ApprovalRecord(idC, idB, idA, 1, a)
		checkBuilt(t, name, r, err, tt.ok)

		// proto.Marshal refuses a string that isn't UTF-8.
		b, err := proto.Marshal(a)
		if err != nil {
			continue
		}
		got, err := reviewindex.DecodeApproval(approvalRecord(b))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, a) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeApproval = %v, %v", name, got, err)
		}
	}
}

// approvalWithNanos encodes approval with high added to the nanos.
func approvalWithNanos(t *testing.T, high uint64) []byte {
	t.Helper()
	a := approval()
	nanos := uint64(a.GetCredentialIssuedAt().GetNanos())
	a.CredentialIssuedAt.Nanos = 0
	issued := protowire.AppendVarint(protowire.AppendTag(marshal(t, a.GetCredentialIssuedAt()), 2, protowire.VarintType), nanos+high)
	a.CredentialIssuedAt = nil
	return protowire.AppendBytes(protowire.AppendTag(marshal(t, a), 3, protowire.BytesType), issued)
}

// Protobuf keeps the low 32 bits of the nanos, which are the right ones.
func TestApprovalTruncated(t *testing.T) {
	for high, ok := range map[uint64]bool{0: true, 1 << 32: false, 1 << 63: false} {
		b := approvalWithNanos(t, high)
		if err := reviewindex.CheckStoredIssueTime(b); ok != (err == nil) {
			t.Errorf("nanos with %d added: CheckStoredIssueTime = %v, want success %t", high, err, ok)
		}
		got, err := reviewindex.DecodeApproval(approvalRecord(b))
		if ok != (err == nil) || ok != proto.Equal(got, approval()) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("nanos with %d added: DecodeApproval = %v, %v", high, got, err)
		}
	}
}

func TestWithdrawalValues(t *testing.T) {
	type test struct {
		change func(*margitv1.ReviewWithdrawal)
		ok     bool
	}
	tests := map[string]test{
		"by an admin":     {func(w *margitv1.ReviewWithdrawal) { w.WithdrawerAccountId = idC }, true},
		"unknown field":   {func(w *margitv1.ReviewWithdrawal) { w.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type": {func(w *margitv1.ReviewWithdrawal) { w.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":           {func(w *margitv1.ReviewWithdrawal) { proto.Reset(w) }, false},
	}
	for name, c := range person {
		tests[name] = test{func(w *margitv1.ReviewWithdrawal) { w.WithdrawerAccountId, w.WithdrawerSubject = c.account, c.subject }, c.ok}
	}
	for name, tt := range tests {
		w := withdrawal()
		tt.change(w)
		r, err := reviewindex.WithdrawalRecord(idC, idB, idA, 1, w)
		checkBuilt(t, name, r, err, tt.ok)

		// proto.Marshal refuses a string that isn't UTF-8.
		b, err := proto.Marshal(w)
		if err != nil {
			continue
		}
		got, err := reviewindex.DecodeWithdrawal(withdrawalRecord(b))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, w) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeWithdrawal = %v, %v", name, got, err)
		}
	}
}

func TestReviewDecisionRefused(t *testing.T) {
	for name, ids := range map[string][3]string{
		"pull request ID": {"", idB, idA},
		"version ID":      {idC, "", idA},
		"reviewer":        {idC, idB, ""},
		"unattributed":    {idC, idB, reviewindex.Unattributed},
	} {
		if _, err := reviewindex.ApprovalRecord(ids[0], ids[1], ids[2], 1, approval()); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("approval, %s: %v, want ErrKey", name, err)
		}
		if _, err := reviewindex.WithdrawalRecord(ids[0], ids[1], ids[2], 1, withdrawal()); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("withdrawal, %s: %v, want ErrKey", name, err)
		}
	}

	r, err := reviewindex.ApprovalRecord(idC, idB, idA, 1, nil)
	checkBuilt(t, "nil approval", r, err, false)
	r, err = reviewindex.WithdrawalRecord(idC, idB, idA, 1, nil)
	checkBuilt(t, "nil withdrawal", r, err, false)
	r, err = reviewindex.ApprovalRecord(idC, idB, idA, 0, approval())
	checkBuilt(t, "approval without a sequence", r, err, false)
	r, err = reviewindex.WithdrawalRecord(idC, idB, idA, 0, withdrawal())
	checkBuilt(t, "withdrawal without a sequence", r, err, false)

	refused := map[string]error{}
	a, w := marshal(t, approval()), marshal(t, withdrawal())
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"withdrawal key":     withdrawalRecord(a),
		"version key":        versionRecord(a),
		"without a sequence": {Key: approvalRecord(nil).Key, UncheckedValue: a},
		"malformed key":      {Key: []byte("\x05" + idC + idB), Seq: 1, UncheckedValue: a},
		"no value":           approvalRecord(nil),
		"truncated":          approvalRecord(a[:len(a)-1]),
		"broken end":         approvalRecord(append(a[:len(a):len(a)], 0x0a)),
		"withdrawal value":   approvalRecord(w),
	} {
		_, refused["decode approval, "+name] = reviewindex.DecodeApproval(r)
	}
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"approval key":       approvalRecord(w),
		"without a sequence": {Key: withdrawalRecord(nil).Key, UncheckedValue: w},
		"malformed key":      {Key: []byte("\x06" + idC + idB), Seq: 1, UncheckedValue: w},
		"no value":           withdrawalRecord(nil),
		"truncated":          withdrawalRecord(w[:len(w)-1]),
		"broken end":         withdrawalRecord(append(w[:len(w):len(w)], 0x0a)),
		"approval value":     withdrawalRecord(a),
	} {
		_, refused["decode withdrawal, "+name] = reviewindex.DecodeWithdrawal(r)
	}
	for name, err := range refused {
		if !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: %v, want ErrRecord", name, err)
		}
	}
}

// Whatever a decoder accepts, the writer accepts too and encodes to a value that
// decodes to the same message.
func FuzzDecodeReviewDecision(f *testing.F) {
	unknown := approval()
	unknown.GetCredentialIssuedAt().ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	a, w := marshal(f, approval()), marshal(f, withdrawal())
	for _, b := range [][]byte{nil, {0xff}, a, w, append(a[:len(a):len(a)], a...), a[:len(a)-1], marshal(f, unknown), make([]byte, 5000)} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		a, err := reviewindex.DecodeApproval(approvalRecord(b))
		if err != nil {
			if a != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeApproval = %v, %v, want ErrRecord", a, err)
			}
		} else {
			r, err := reviewindex.ApprovalRecord(idC, idB, idA, 1, a)
			if err != nil {
				t.Fatalf("ApprovalRecord refuses a decoded value: %v", err)
			}
			if again, err := reviewindex.DecodeApproval(r); err != nil || !proto.Equal(again, a) || len(r.UncheckedValue) > 339 {
				t.Fatalf("second decoding = %v, %v, want %v", again, err, a)
			}
		}

		w, err := reviewindex.DecodeWithdrawal(withdrawalRecord(b))
		if err != nil {
			if w != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeWithdrawal = %v, %v, want ErrRecord", w, err)
			}
			return
		}
		r, err := reviewindex.WithdrawalRecord(idC, idB, idA, 1, w)
		if err != nil {
			t.Fatalf("WithdrawalRecord refuses a decoded value: %v", err)
		}
		if again, err := reviewindex.DecodeWithdrawal(r); err != nil || !proto.Equal(again, w) || len(r.UncheckedValue) > 324 {
			t.Fatalf("second decoding = %v, %v, want %v", again, err, w)
		}
	})
}
