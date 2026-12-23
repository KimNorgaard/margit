package wal_test

import (
	"bytes"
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
	b, err := wal.Encode(push(), signingtest.Signer())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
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
