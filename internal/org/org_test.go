package org_test

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/org"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func valid() *margitv1.Organization {
	return &margitv1.Organization{
		SchemaVersion: org.SchemaVersion,
		WriterToken:   bytes.Repeat([]byte{7}, 16),
		Id:            "01ARYZ6S41TSV4RRFFQ69G5FAV",
	}
}

func TestKey(t *testing.T) {
	if got := org.Key("acme"); got != "orgs/acme/org" {
		t.Fatalf("Key = %q", got)
	}
}

func TestRoundTrip(t *testing.T) {
	o := valid()
	b, err := org.Encode(o)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := org.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, o) {
		t.Fatalf("Decode(Encode(o)) = %v, want %v", got, o)
	}
}

func TestInvalid(t *testing.T) {
	// Spec 4 section 2.1 fixes the version writers set at 1.
	if org.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", org.SchemaVersion)
	}
	tests := map[string]struct {
		change func(*margitv1.Organization)
		want   error
	}{
		"schema version 0": {func(o *margitv1.Organization) { o.SchemaVersion = 0 }, org.ErrSchemaVersion},
		"newer schema":     {func(o *margitv1.Organization) { o.SchemaVersion = org.SchemaVersion + 1 }, org.ErrSchemaVersion},
		"empty ID":         {func(o *margitv1.Organization) { o.Id = "" }, org.ErrID},
		"ID not a ULID":    {func(o *margitv1.Organization) { o.Id = "acme" }, org.ErrID},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			o := valid()
			tt.change(o)
			if _, err := org.Encode(o); !errors.Is(err, tt.want) {
				t.Errorf("Encode: got %v, want %v", err, tt.want)
			}
			b, err := proto.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := org.Decode(b); !errors.Is(err, tt.want) {
				t.Errorf("Decode: got %v, want %v", err, tt.want)
			}
		})
	}
}

// unknownField is field 99, which no Organization version defines.
func unknownField() []byte {
	b := protowire.AppendTag(nil, 99, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from a newer release"))
}

func TestUnknownFieldKept(t *testing.T) {
	b, err := org.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	o, err := org.Decode(append(b, unknownField()...))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	o.WriterToken = bytes.Repeat([]byte{8}, 16)
	out, err := org.Encode(o)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("unknown field lost on rewrite")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, err := org.Decode([]byte{0xff}); err == nil {
		t.Fatal("Decode of garbage succeeded")
	}
}

func TestRead(t *testing.T) {
	s := fake.New(nil)
	if _, err := org.Read(t.Context(), s, "acme"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing organization: got %v, want ErrNotFound", err)
	}

	o := valid()
	b, err := org.Encode(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), org.Key("acme"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	got, err := org.Read(t.Context(), s, "acme")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !proto.Equal(got, o) {
		t.Errorf("Read = %v, want %v", got, o)
	}

	bad := valid()
	bad.SchemaVersion = org.SchemaVersion + 1
	b, err = proto.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), org.Key("newer"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := org.Read(t.Context(), s, "newer"); !errors.Is(err, org.ErrSchemaVersion) {
		t.Errorf("newer organization: got %v, want ErrSchemaVersion", err)
	}
}

func TestReadInvalidName(t *testing.T) {
	// A store that holds the key proves Read refuses before any request.
	s := fake.New(nil)
	b, err := org.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), org.Key("a/../b"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := org.Read(t.Context(), s, "a/../b"); !errors.Is(err, names.ErrName) {
		t.Errorf("got %v, want names.ErrName", err)
	}
}

func FuzzDecode(f *testing.F) {
	b, err := org.Encode(valid())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, unknownField()...))
	empty, err := proto.Marshal(&margitv1.Organization{SchemaVersion: org.SchemaVersion})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(empty)
	f.Fuzz(func(t *testing.T, b []byte) {
		o, err := org.Decode(b)
		if err != nil {
			return
		}
		out, err := org.Encode(o)
		if err != nil {
			t.Fatalf("Encode of a decoded organization: %v", err)
		}
		o2, err := org.Decode(out)
		if err != nil {
			t.Fatalf("Decode of a re-encoded organization: %v", err)
		}
		if !proto.Equal(o, o2) {
			t.Fatalf("re-encoded organization differs: %v, want %v", o2, o)
		}
	})
}
