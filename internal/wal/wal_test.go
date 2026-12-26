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

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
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
	e.ReviewSha384 = bytes.Repeat([]byte{8}, 48)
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
	for _, e := range []*margitv1.Entry{push(), enableReview(marker)} {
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
		out, err := wal.Encode(e, signingtest.Signer())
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
