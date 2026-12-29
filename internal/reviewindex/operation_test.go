package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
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

const (
	committed = margitv1.ReviewOutcome_REVIEW_OUTCOME_COMMITTED
	canceled  = margitv1.ReviewOutcome_REVIEW_OUTCOME_CANCELLED //nolint:misspell // the spelling of ADR 0087

	// What the writer produces for the largest value.
	largestOperation = 2811
)

// The operations below are in repository idC and commit 7, as in mergeBinding.
const (
	operationEntry = "repos/" + idC + "/wal/00000000000000000007-" + idD

	mergeKey   = "\x08forge-1\x00" + idA
	accountKey = "\x07" + idA + idB
)

func mergeOperation() *margitv1.ReviewOperation {
	return &margitv1.ReviewOperation{Merge: mergeBinding(), Outcome: committed, EntryKey: operationEntry}
}

func approveOperation() *margitv1.ReviewOperation {
	return &margitv1.ReviewOperation{
		Approve: &margitv1.ApproveOperation{
			RequestDigest: bytes.Repeat([]byte{0xcd}, 48),
			PullRequestId: idD,
			VersionId:     idE,
			Approval:      approval(),
		},
		Outcome:  committed,
		EntryKey: operationEntry,
	}
}

func withdrawOperation() *margitv1.ReviewOperation {
	return &margitv1.ReviewOperation{
		Withdraw: &margitv1.WithdrawOperation{
			RequestDigest:     bytes.Repeat([]byte{0xcd}, 48),
			PullRequestId:     idD,
			VersionId:         idE,
			ReviewerAccountId: idC,
			Withdrawal:        withdrawal(),
		},
		Outcome:  committed,
		EntryKey: operationEntry,
	}
}

func operationRecord(key string, b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte(key), Seq: 7, UncheckedValue: b}
}

// The bytes are stored, so they never change.
func TestOperationBytes(t *testing.T) {
	field := func(num uint64, s string) string {
		b := protowire.AppendVarint(nil, num<<3|2)
		return string(protowire.AppendVarint(b, uint64(len(s)))) + s
	}
	digest := strings.Repeat("\xcd", 48)
	entry := field(5, operationEntry)
	cancel := mergeOperation()
	cancel.Outcome = canceled

	for name, tt := range map[string]struct {
		key  string
		op   *margitv1.ReviewOperation
		want string
	}{
		"merge":  {mergeKey, mergeOperation(), field(1, string(marshal(t, mergeBinding()))) + "\x20\x01" + entry},
		"cancel": {mergeKey, cancel, field(1, string(marshal(t, mergeBinding()))) + "\x20\x02" + entry},
		"approve": {accountKey, approveOperation(), field(2, field(1, digest)+field(2, idD)+field(3, idE)+
			field(4, string(marshal(t, approval())))) + "\x20\x01" + entry},
		"withdraw": {accountKey, withdrawOperation(), field(3, field(1, digest)+field(2, idD)+field(3, idE)+field(4, idC)+
			field(5, string(marshal(t, withdrawal())))) + "\x20\x01" + entry},
	} {
		key := []byte(tt.key)
		r, err := reviewindex.OperationRecord(idC, key, 7, tt.op)
		if err != nil || string(r.Key) != tt.key || r.Seq != 7 || string(r.UncheckedValue) != tt.want {
			t.Errorf("%s: OperationRecord = %+v, %v, want value %q", name, r, err, tt.want)
			continue
		}
		if key[0] = 0; string(r.Key) != tt.key {
			t.Errorf("%s: the record shares the key of the caller", name)
		}
		if got, err := reviewindex.DecodeOperation(idC, r); err != nil || !proto.Equal(got, tt.op) {
			t.Errorf("%s: DecodeOperation = %v, %v", name, got, err)
		}
	}
}

// A binding of the largest stored size fits a record with the largest key,
// sequence and entry key, so size never blocks a cancellation.
func TestOperationLimits(t *testing.T) {
	op := mergeOperation()
	op.Merge = largestMergeBinding()
	op.Outcome = canceled
	op.EntryKey = fmt.Sprintf("repos/%s/wal/%d-%s", idC, uint64(math.MaxUint64), idD)
	key, err := reviewindex.ForgeOperationKey(op.GetMerge().GetForgeClientId(), idA)
	if err != nil {
		t.Fatal(err)
	}
	r, err := reviewindex.OperationRecord(idC, key, math.MaxUint64, op)
	if err != nil || len(r.UncheckedValue) != largestOperation {
		t.Fatalf("OperationRecord = %d bytes, %v, want %d", len(r.UncheckedValue), err, largestOperation)
	}

	n := reviewindex.NewRoot(idC)
	n.Records = []reviewindex.Record{r}
	parts, err := n.Pack()
	if err != nil || len(parts) != 1 {
		t.Fatalf("Pack = %d parts, %v", len(parts), err)
	}
	if n, err = reviewindex.DecodeRoot(parts[0].Bytes, idC); err != nil {
		t.Fatal(err)
	}
	if got, err := reviewindex.DecodeOperation(idC, n.Records[0]); err != nil || !proto.Equal(got, op) {
		t.Errorf("DecodeOperation = %v, %v", got, err)
	}

	// Decoding keeps the last value of a field that occurs twice, so the padding
	// shows that the limit is on the binding as stored, in one part or two.
	binding := marshal(t, op.GetMerge())
	rest := proto.CloneOf(op)
	rest.Merge = nil
	appendMerge := func(b, binding []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(b, 1, protowire.BytesType), binding)
	}
	for size, ok := range map[int]bool{bindingLimit: true, bindingLimit + 1: false} {
		pad := protowire.AppendTag(nil, 8, protowire.BytesType)
		pad = protowire.AppendBytes(pad, make([]byte, size-len(binding)-3))
		if len(pad)+len(binding) != size {
			t.Fatalf("binding has %d bytes, want %d", len(pad)+len(binding), size)
		}
		for name, value := range map[string][]byte{
			"one part":  appendMerge(nil, append(pad[:len(pad):len(pad)], binding...)),
			"two parts": appendMerge(appendMerge(nil, pad), binding),
		} {
			stored := reviewindex.Record{Key: key, Seq: math.MaxUint64, UncheckedValue: append(value, marshal(t, rest)...)}
			if size := proto.Size(&margitv1.ReviewRecord{Key: stored.Key, Seq: stored.Seq, Value: stored.UncheckedValue}); size > 4096 {
				t.Fatalf("record has %d bytes, over the limit of a record", size)
			}
			got, err := reviewindex.DecodeOperation(idC, stored)
			if ok && (err != nil || !proto.Equal(got, op)) || !ok && (got != nil || !errors.Is(err, reviewindex.ErrRecord)) {
				t.Errorf("binding of %d bytes in %s: %v, %v", size, name, got, err)
			}
		}
	}
}

func TestAccountOperationLimits(t *testing.T) {
	longest := subject(strings.Repeat("s", accounts.MaxSubjectSize))
	last := time.Date(9999, 12, 31, 23, 59, 59, 999_000_000, time.UTC)
	a, w := approveOperation(), withdrawOperation()
	a.Approve.Approval = &margitv1.ReviewApproval{ReviewerSubject: longest, TokenId: ulid.New(last), CredentialIssuedAt: timestamppb.New(last)}
	w.Withdraw.Withdrawal.WithdrawerSubject = longest
	for name, tt := range map[string]struct {
		op   *margitv1.ReviewOperation
		size int
	}{"approve": {a, 539}, "withdraw": {w, 552}} {
		r, err := reviewindex.OperationRecord(idC, []byte(accountKey), 7, tt.op)
		if err != nil || len(r.UncheckedValue) != tt.size {
			t.Errorf("%s: OperationRecord = %d bytes, %v, want %d", name, len(r.UncheckedValue), err, tt.size)
		}
	}
}

func TestOperationValues(t *testing.T) {
	type op = margitv1.ReviewOperation
	unknown := []byte{0x98, 0x06, 0x01}
	merge, approve, withdraw := mergeOperation, approveOperation, withdrawOperation

	for name, tt := range map[string]struct {
		key    string
		base   func() *op
		change func(*op)
		ok     bool
	}{
		"canceled merge":      {mergeKey, merge, func(o *op) { o.Outcome = canceled }, true},
		"canceled approval":   {accountKey, approve, func(o *op) { o.Outcome = canceled }, false},
		"canceled withdrawal": {accountKey, withdraw, func(o *op) { o.Outcome = canceled }, false},
		"no outcome":          {mergeKey, merge, func(o *op) { o.Outcome = 0 }, false},
		"unknown outcome":     {mergeKey, merge, func(o *op) { o.Outcome = 3 }, false},

		"no kind":              {mergeKey, merge, func(o *op) { o.Merge = nil }, false},
		"empty":                {mergeKey, merge, func(o *op) { proto.Reset(o) }, false},
		"merge and approve":    {mergeKey, merge, func(o *op) { o.Approve = approve().GetApprove() }, false},
		"merge and withdraw":   {mergeKey, merge, func(o *op) { o.Withdraw = withdraw().GetWithdraw() }, false},
		"approve and merge":    {accountKey, approve, func(o *op) { o.Merge = mergeBinding() }, false},
		"approve and withdraw": {accountKey, approve, func(o *op) { o.Withdraw = withdraw().GetWithdraw() }, false},

		"no entry key":         {mergeKey, merge, func(o *op) { o.EntryKey = "" }, false},
		"entry of repository":  {mergeKey, merge, func(o *op) { o.EntryKey = strings.Replace(operationEntry, idC, idA, 1) }, false},
		"entry of sequence":    {mergeKey, merge, func(o *op) { o.EntryKey = strings.Replace(operationEntry, "07-", "08-", 1) }, false},
		"entry without zeros":  {mergeKey, merge, func(o *op) { o.EntryKey = "repos/" + idC + "/wal/7-" + idD }, false},
		"entry without ID":     {mergeKey, merge, func(o *op) { o.EntryKey = strings.TrimSuffix(operationEntry, idD) }, false},
		"entry with more":      {mergeKey, merge, func(o *op) { o.EntryKey += "0" }, false},
		"approval, other seq":  {accountKey, approve, func(o *op) { o.EntryKey = strings.Replace(operationEntry, "07-", "08-", 1) }, false},
		"approval, other repo": {accountKey, approve, func(o *op) { o.EntryKey = strings.Replace(operationEntry, idC, idA, 1) }, false},

		"merge, account key":       {accountKey, merge, func(*op) {}, false},
		"merge, other client":      {mergeKey, merge, func(o *op) { o.Merge.ForgeClientId = "forge-2" }, false},
		"merge, other operation":   {mergeKey, merge, func(o *op) { o.Merge.OperationId = idB }, false},
		"merge, other repository":  {mergeKey, merge, func(o *op) { o.Merge.RepoId = idA }, false},
		"merge, invalid binding":   {mergeKey, merge, func(o *op) { o.Merge.RequestDigest = nil }, false},
		"approval, forge key":      {mergeKey, approve, func(*op) {}, false},
		"withdrawal, forge key":    {mergeKey, withdraw, func(*op) {}, false},
		"withdrawal, other caller": {accountKey, withdraw, func(o *op) { o.Withdraw.Withdrawal.WithdrawerAccountId = idC }, false},
		"withdrawal of own":        {accountKey, withdraw, func(o *op) { o.Withdraw.ReviewerAccountId = idA }, true},

		"approval, no digest":         {accountKey, approve, func(o *op) { o.Approve.RequestDigest = nil }, false},
		"approval, long digest":       {accountKey, approve, func(o *op) { o.Approve.RequestDigest = make([]byte, 49) }, false},
		"approval, no pull request":   {accountKey, approve, func(o *op) { o.Approve.PullRequestId = "" }, false},
		"approval, no version":        {accountKey, approve, func(o *op) { o.Approve.VersionId = "" }, false},
		"approval, no values":         {accountKey, approve, func(o *op) { o.Approve.Approval = nil }, false},
		"approval, no token":          {accountKey, approve, func(o *op) { o.Approve.Approval.TokenId = "" }, false},
		"withdrawal, short digest":    {accountKey, withdraw, func(o *op) { o.Withdraw.RequestDigest = make([]byte, 47) }, false},
		"withdrawal, no pull request": {accountKey, withdraw, func(o *op) { o.Withdraw.PullRequestId = "" }, false},
		"withdrawal, no version":      {accountKey, withdraw, func(o *op) { o.Withdraw.VersionId = "" }, false},
		"withdrawal, no reviewer":     {accountKey, withdraw, func(o *op) { o.Withdraw.ReviewerAccountId = "" }, false},
		"withdrawal, unattributed":    {accountKey, withdraw, func(o *op) { o.Withdraw.ReviewerAccountId = reviewindex.Unattributed }, false},
		"withdrawal, no values":       {accountKey, withdraw, func(o *op) { o.Withdraw.Withdrawal = nil }, false},
		"withdrawal, no subject":      {accountKey, withdraw, func(o *op) { o.Withdraw.Withdrawal.WithdrawerSubject = "" }, false},

		"unknown field":               {mergeKey, merge, func(o *op) { o.ProtoReflect().SetUnknown(unknown) }, false},
		"wrong wire type":             {mergeKey, merge, func(o *op) { o.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"unknown field in merge":      {mergeKey, merge, func(o *op) { o.GetMerge().ProtoReflect().SetUnknown(unknown) }, false},
		"unknown field in approve":    {accountKey, approve, func(o *op) { o.GetApprove().ProtoReflect().SetUnknown(unknown) }, false},
		"unknown field in approval":   {accountKey, approve, func(o *op) { o.GetApprove().GetApproval().ProtoReflect().SetUnknown(unknown) }, false},
		"unknown field in withdraw":   {accountKey, withdraw, func(o *op) { o.GetWithdraw().ProtoReflect().SetUnknown(unknown) }, false},
		"unknown field in withdrawal": {accountKey, withdraw, func(o *op) { o.GetWithdraw().GetWithdrawal().ProtoReflect().SetUnknown(unknown) }, false},
	} {
		o := tt.base()
		tt.change(o)
		r, err := reviewindex.OperationRecord(idC, []byte(tt.key), 7, o)
		checkBuilt(t, name, r, err, tt.ok)
		got, err := reviewindex.DecodeOperation(idC, operationRecord(tt.key, marshal(t, o)))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, o) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeOperation = %v, %v", name, got, err)
		}
	}
}

func TestOperationRefused(t *testing.T) {
	for name, key := range map[string]string{"no key": "", "malformed key": accountKey[:30], "unknown kind": "\x0a" + idA} {
		if r, err := reviewindex.OperationRecord(idC, []byte(key), 7, approveOperation()); r.Key != nil || !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: %+v, %v, want ErrKey", name, r, err)
		}
	}
	r, err := reviewindex.OperationRecord(idC, []byte(mergeKey), 7, nil)
	checkBuilt(t, "nil operation", r, err, false)
	r, err = reviewindex.OperationRecord(idC, []byte("\x05"+idD+idE+idA), 7, approveOperation())
	checkBuilt(t, "approval key", r, err, false)

	noSeq := mergeOperation()
	noSeq.EntryKey = strings.Replace(operationEntry, "07-", "00-", 1)
	r, err = reviewindex.OperationRecord(idC, []byte(mergeKey), 0, noSeq)
	checkBuilt(t, "no sequence", r, err, false)

	// Sequence 1 creates the repository, so 2 is the first that can hold an operation.
	// The entry key agrees with the sequence each time.
	for name, tt := range map[string]struct {
		key string
		op  *margitv1.ReviewOperation
	}{
		"merge":    {mergeKey, mergeOperation()},
		"approve":  {accountKey, approveOperation()},
		"withdraw": {accountKey, withdrawOperation()},
	} {
		for seq, ok := range map[uint64]bool{1: false, 2: true} {
			tt.op.EntryKey = fmt.Sprintf("repos/%s/wal/%020d-%s", idC, seq, idD)
			r, err := reviewindex.OperationRecord(idC, []byte(tt.key), seq, tt.op)
			checkBuilt(t, fmt.Sprintf("%s built at sequence %d", name, seq), r, err, ok)
			got, err := reviewindex.DecodeOperation(idC, reviewindex.Record{Key: []byte(tt.key), Seq: seq, UncheckedValue: marshal(t, tt.op)})
			if ok != (err == nil) || ok != proto.Equal(got, tt.op) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
				t.Errorf("%s decoded at sequence %d: %v, %v, want success %t", name, seq, got, err, ok)
			}
		}
	}

	badRepo := approveOperation()
	badRepo.EntryKey = strings.Replace(operationEntry, idC, "x", 1)
	r, err = reviewindex.OperationRecord("x", []byte(accountKey), 7, badRepo)
	checkBuilt(t, "invalid repository ID", r, err, false)

	m, a := marshal(t, mergeOperation()), marshal(t, approveOperation())
	refused := map[string]error{}
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"approval key":       operationRecord("\x05"+idD+idE+idA, a),
		"malformed key":      operationRecord(accountKey[:30], a),
		"only the kind":      operationRecord("\x07", a),
		"without a sequence": {Key: []byte(mergeKey), UncheckedValue: marshal(t, noSeq)},
		"other sequence":     {Key: []byte(mergeKey), Seq: 8, UncheckedValue: m},
		"no value":           operationRecord(mergeKey, nil),
		"truncated":          operationRecord(mergeKey, m[:len(m)-1]),
		"broken end":         operationRecord(mergeKey, append(m[:len(m):len(m)], 0x0a)),
		"broken binding":     operationRecord(mergeKey, append([]byte{0x0a, 0x01, 0x0a}, m...)),
		"binding":            operationRecord(mergeKey, marshal(t, mergeBinding())),
		"over the limit":     operationRecord(accountKey, append(append([]byte{0x2a, 0xa0, 0x1f}, make([]byte, 4000)...), a...)),
	} {
		_, refused[name] = reviewindex.DecodeOperation(idC, r)
	}
	_, refused["other repository"] = reviewindex.DecodeOperation(idA, operationRecord(accountKey, a))
	for name, err := range refused {
		if !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: %v, want ErrRecord", name, err)
		}
	}
}

// Protobuf keeps the low 32 bits of these values, which are valid.
func TestOperationTruncated(t *testing.T) {
	noOutcome := mergeOperation()
	noOutcome.Outcome = 0
	m := marshal(t, noOutcome)
	outcome := func(v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), v)
	}

	o := approveOperation()
	o.Approve.Approval = nil
	a := marshal(t, o)
	nanos := func(high uint64) []byte {
		b := protowire.AppendBytes(protowire.AppendTag(nil, 4, protowire.BytesType), approvalWithNanos(t, high))
		return protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), b)
	}

	for name, tt := range map[string]struct {
		key   string
		value []byte
		ok    bool
	}{
		"committed":                {mergeKey, slices.Concat(m, outcome(1)), true},
		"canceled":                 {mergeKey, slices.Concat(m, outcome(2)), true},
		"reads as committed":       {mergeKey, slices.Concat(m, outcome(1<<32+1)), false},
		"reads as canceled":        {mergeKey, slices.Concat(m, outcome(1<<32+2)), false},
		"replaced by a valid one":  {mergeKey, slices.Concat(m, outcome(1<<32+1), outcome(1)), false},
		"approval":                 {accountKey, slices.Concat(a, nanos(0)), true},
		"approval, nanos too high": {accountKey, slices.Concat(a, nanos(1<<32)), false},
	} {
		got, err := reviewindex.DecodeOperation(idC, operationRecord(tt.key, tt.value))
		if tt.ok != (err == nil) || tt.ok != (got != nil) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeOperation = %v, %v", name, got, err)
		}
	}
}

// Whatever the decoder accepts, the writer accepts too and encodes to a value
// that decodes to the same message.
func FuzzDecodeOperation(f *testing.F) {
	cancel, both := mergeOperation(), mergeOperation()
	cancel.Outcome = canceled
	both.Approve = approveOperation().GetApprove()
	m := marshal(f, mergeOperation())
	for _, b := range [][]byte{
		nil,
		{0xff},
		m, m[:len(m)-1], append(m[:len(m):len(m)], m...),
		marshal(f, cancel), marshal(f, both),
		marshal(f, approveOperation()), marshal(f, withdrawOperation()), make([]byte, 5000),
	} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, key := range []string{mergeKey, accountKey} {
			op, err := reviewindex.DecodeOperation(idC, operationRecord(key, b))
			if err != nil {
				if op != nil || !errors.Is(err, reviewindex.ErrRecord) {
					t.Fatalf("DecodeOperation = %v, %v, want ErrRecord", op, err)
				}
				continue
			}
			if (op.GetMerge() != nil) != (key == mergeKey) {
				t.Fatalf("key %q accepts %v", key, op)
			}
			r, err := reviewindex.OperationRecord(idC, []byte(key), 7, op)
			if err != nil || len(r.UncheckedValue) > largestOperation {
				t.Fatalf("OperationRecord of a decoded value = %d bytes, %v", len(r.UncheckedValue), err)
			}
			if again, err := reviewindex.DecodeOperation(idC, r); err != nil || !proto.Equal(again, op) {
				t.Fatalf("second decoding = %v, %v, want %v", again, err, op)
			}
		}
	})
}
