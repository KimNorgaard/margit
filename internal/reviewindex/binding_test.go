package reviewindex_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	idD = "01ARYZ6S41TSV4RRFFQ69G5FAX"
	idE = "01ARYZ6S41TSV4RRFFQ69G5FAY"

	// What the writer produces for the largest values, and what a reader takes.
	largestBinding = 2720
	bindingLimit   = 3584
)

func mergeBinding() *margitv1.MergeBinding {
	return &margitv1.MergeBinding{
		OperationId:    idA,
		RequestDigest:  bytes.Repeat([]byte{0xab}, 48),
		Marker:         "initial-" + idB,
		ForgeClientId:  "forge-1",
		RepoId:         idC,
		PullRequestId:  idD,
		VersionId:      idE,
		SourceRef:      []byte("refs/heads/topic"),
		TargetRef:      []byte("refs/heads/main"),
		SourceOid:      oid,
		TargetOid:      oid2,
		MergeBase:      oid3,
		ActorAccountId: idB,
		ActorSubject:   subject("alice"),
	}
}

func largestMergeBinding() *margitv1.MergeBinding {
	b := mergeBinding()
	b.ForgeClientId = strings.Repeat("z", 64)
	b.SourceRef, b.TargetRef = branchOf(1000, "x"), branchOf(1000, "y")
	b.ActorSubject = subject(strings.Repeat("s", accounts.MaxSubjectSize))
	return b
}

// The bytes are stored, so they never change.
func TestMergeBindingBytes(t *testing.T) {
	var want []byte
	for i, s := range []string{
		idA, strings.Repeat("\xab", 48), "initial-" + idB, "forge-1", idC, idD, idE,
		"refs/heads/topic", "refs/heads/main", oid, oid2, oid3, idB, subject("alice"),
	} {
		want = append(want, byte((i+1)<<3|2), byte(len(s)))
		want = append(want, s...)
	}
	got, err := reviewindex.EncodeMergeBinding(mergeBinding())
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("EncodeMergeBinding = %q, %v, want %q", got, err, want)
	}
}

func TestMergeBindingLimits(t *testing.T) {
	b := largestMergeBinding()
	enc, err := reviewindex.EncodeMergeBinding(b)
	if err != nil || len(enc) != largestBinding {
		t.Fatalf("EncodeMergeBinding = %d bytes, %v, want %d", len(enc), err, largestBinding)
	}
	if got, err := reviewindex.DecodeMergeBinding(enc); err != nil || !proto.Equal(got, b) {
		t.Errorf("DecodeMergeBinding = %v, %v, want %v", got, err, b)
	}

	// Protobuf accepts a length with a padded varint, so a valid binding can be
	// larger than what the writer produces.
	long := append([]byte{enc[0], enc[1] | 0x80, 0}, enc[2:]...)
	if got, err := reviewindex.DecodeMergeBinding(long); err != nil || !proto.Equal(got, b) {
		t.Errorf("binding with a padded length: %v, %v, want %v", got, err, b)
	}

	// Decoding keeps the last value of a field that occurs twice, so the
	// padding shows that the limit is on the bytes as received.
	for _, tt := range []struct {
		size int
		ok   bool
	}{{bindingLimit, true}, {bindingLimit + 1, false}} {
		pad := tt.size - len(enc) - 3
		padded := protowire.AppendBytes(protowire.AppendTag(nil, 8, protowire.BytesType), make([]byte, pad))
		padded = append(padded, enc...)
		if len(padded) != tt.size {
			t.Fatalf("binding has %d bytes, want %d", len(padded), tt.size)
		}
		got, err := reviewindex.DecodeMergeBinding(padded)
		if tt.ok && (err != nil || !proto.Equal(got, b)) || !tt.ok && (got != nil || !errors.Is(err, reviewindex.ErrBinding)) {
			t.Errorf("binding of %d bytes: %v, %v", tt.size, got, err)
		}
	}
}

func TestMergeBindingValues(t *testing.T) {
	type test struct {
		change func(*margitv1.MergeBinding)
		ok     bool
	}
	tests := map[string]test{
		"largest":           {func(b *margitv1.MergeBinding) { proto.Reset(b); proto.Merge(b, largestMergeBinding()) }, true},
		"equal OIDs":        {func(b *margitv1.MergeBinding) { b.TargetOid, b.MergeBase = oid, oid }, true},
		"ref isn't UTF-8":   {func(b *margitv1.MergeBinding) { b.TargetRef = []byte("refs/heads/\xff") }, true},
		"no operation":      {func(b *margitv1.MergeBinding) { b.OperationId = "" }, false},
		"lowercase ID":      {func(b *margitv1.MergeBinding) { b.OperationId = strings.ToLower(idA) }, false},
		"no digest":         {func(b *margitv1.MergeBinding) { b.RequestDigest = nil }, false},
		"short digest":      {func(b *margitv1.MergeBinding) { b.RequestDigest = make([]byte, 47) }, false},
		"long digest":       {func(b *margitv1.MergeBinding) { b.RequestDigest = make([]byte, 49) }, false},
		"no marker":         {func(b *margitv1.MergeBinding) { b.Marker = "" }, false},
		"restored marker":   {func(b *margitv1.MergeBinding) { b.Marker = "restored-" + idB }, false},
		"marker without ID": {func(b *margitv1.MergeBinding) { b.Marker = "initial-" }, false},
		"marker is an ID":   {func(b *margitv1.MergeBinding) { b.Marker = idB }, false},
		"no client":         {func(b *margitv1.MergeBinding) { b.ForgeClientId = "" }, false},
		"client too long":   {func(b *margitv1.MergeBinding) { b.ForgeClientId = strings.Repeat("z", 65) }, false},
		"uppercase client":  {func(b *margitv1.MergeBinding) { b.ForgeClientId = "Forge" }, false},
		"no repository":     {func(b *margitv1.MergeBinding) { b.RepoId = "" }, false},
		"bad repository":    {func(b *margitv1.MergeBinding) { b.RepoId = "8" + idA[1:] }, false},
		"no pull request":   {func(b *margitv1.MergeBinding) { b.PullRequestId = "" }, false},
		"bad pull request":  {func(b *margitv1.MergeBinding) { b.PullRequestId = idD[1:] }, false},
		"no version":        {func(b *margitv1.MergeBinding) { b.VersionId = "" }, false},
		"bad version":       {func(b *margitv1.MergeBinding) { b.VersionId = idE + "0" }, false},
		"no source":         {func(b *margitv1.MergeBinding) { b.SourceRef = nil }, false},
		"no target":         {func(b *margitv1.MergeBinding) { b.TargetRef = nil }, false},
		"tag":               {func(b *margitv1.MergeBinding) { b.TargetRef = []byte("refs/tags/v1") }, false},
		"malformed ref":     {func(b *margitv1.MergeBinding) { b.SourceRef = []byte("refs/heads/a..b") }, false},
		"source too long":   {func(b *margitv1.MergeBinding) { b.SourceRef = branchOf(1001, "") }, false},
		"target too long":   {func(b *margitv1.MergeBinding) { b.TargetRef = branchOf(1001, "") }, false},
		"same ref":          {func(b *margitv1.MergeBinding) { b.TargetRef = b.GetSourceRef() }, false},
		"no source OID":     {func(b *margitv1.MergeBinding) { b.SourceOid = "" }, false},
		"zero source OID":   {func(b *margitv1.MergeBinding) { b.SourceOid = strings.Repeat("0", 40) }, false},
		"no target OID":     {func(b *margitv1.MergeBinding) { b.TargetOid = "" }, false},
		"uppercase OID":     {func(b *margitv1.MergeBinding) { b.TargetOid = strings.ToUpper(oid2) }, false},
		"no merge base":     {func(b *margitv1.MergeBinding) { b.MergeBase = "" }, false},
		"short merge base":  {func(b *margitv1.MergeBinding) { b.MergeBase = oid3[1:] }, false},
		"unknown field":     {func(b *margitv1.MergeBinding) { b.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type":   {func(b *margitv1.MergeBinding) { b.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":             {func(b *margitv1.MergeBinding) { proto.Reset(b) }, false},
	}
	for name, c := range person {
		tests[name] = test{func(b *margitv1.MergeBinding) { b.ActorAccountId, b.ActorSubject = c.account, c.subject }, c.ok}
	}
	for name, tt := range tests {
		b := mergeBinding()
		tt.change(b)
		enc, err := reviewindex.EncodeMergeBinding(b)
		if tt.ok != (err == nil) || err != nil && (enc != nil || !errors.Is(err, reviewindex.ErrBinding)) {
			t.Errorf("%s: EncodeMergeBinding = %q, %v", name, enc, err)
		}

		// proto.Marshal refuses a string that isn't UTF-8.
		raw, err := proto.Marshal(b)
		if err != nil {
			continue
		}
		got, err := reviewindex.DecodeMergeBinding(raw)
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, b) || err != nil && !errors.Is(err, reviewindex.ErrBinding) {
			t.Errorf("%s: DecodeMergeBinding = %v, %v", name, got, err)
		}
	}
}

func TestMergeBindingRefused(t *testing.T) {
	enc := marshal(t, mergeBinding())
	_, nilBinding := reviewindex.EncodeMergeBinding(nil)
	refused := map[string]error{"encode nil": nilBinding}
	for name, b := range map[string][]byte{
		"nothing":    nil,
		"truncated":  enc[:len(enc)-1],
		"broken end": append(enc[:len(enc):len(enc)], 0x0a),
		// Field 14 again, with one byte that isn't UTF-8.
		"subject isn't UTF-8": append(enc[:len(enc):len(enc)], 0x72, 0x01, 0xff),
	} {
		_, refused["decode "+name] = reviewindex.DecodeMergeBinding(b)
	}
	for name, err := range refused {
		if !errors.Is(err, reviewindex.ErrBinding) {
			t.Errorf("%s: %v, want ErrBinding", name, err)
		}
	}
}

// Whatever the decoder accepts, the writer accepts too and encodes to at most
// the largest size, and the result decodes to the same message.
func FuzzDecodeMergeBinding(f *testing.F) {
	unknown := mergeBinding()
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	enc := marshal(f, mergeBinding())
	for _, b := range [][]byte{
		nil,
		{0xff},
		enc, enc[:len(enc)-1], append(enc[:len(enc):len(enc)], enc...),
		marshal(f, largestMergeBinding()), marshal(f, unknown), make([]byte, bindingLimit+1),
	} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, enc []byte) {
		b, err := reviewindex.DecodeMergeBinding(enc)
		if err != nil {
			if b != nil || !errors.Is(err, reviewindex.ErrBinding) {
				t.Fatalf("DecodeMergeBinding = %v, %v, want ErrBinding", b, err)
			}
			return
		}
		if len(enc) > bindingLimit {
			t.Fatalf("DecodeMergeBinding takes %d bytes", len(enc))
		}
		out, err := reviewindex.EncodeMergeBinding(b)
		if err != nil || len(out) > largestBinding {
			t.Fatalf("EncodeMergeBinding of a decoded binding = %d bytes, %v", len(out), err)
		}
		if again, err := reviewindex.DecodeMergeBinding(out); err != nil || !proto.Equal(again, b) {
			t.Fatalf("second decoding = %v, %v, want %v", again, err, b)
		}
	})
}
