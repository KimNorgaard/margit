package manifest_test

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

func TestKey(t *testing.T) {
	if got := manifest.Key("01JF"); got != "repos/01JF/manifest" {
		t.Fatalf("Key = %q", got)
	}
}

func TestRead(t *testing.T) {
	s := fake.New(nil)
	m := valid()
	b, err := manifest.Encode("r", m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Put(t.Context(), manifest.Key("r"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}

	snap, err := manifest.Read(t.Context(), s, "r")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if snap.Version != v {
		t.Errorf("Version = %q, want %q", snap.Version, v)
	}
	if !proto.Equal(snap.Manifest, m) {
		t.Errorf("Manifest = %v, want %v", snap.Manifest, m)
	}
}

func TestReadErrors(t *testing.T) {
	s := fake.New(nil)
	if _, err := manifest.Read(t.Context(), s, "missing"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing manifest: got %v, want ErrNotFound", err)
	}

	m := valid()
	m.SchemaVersion = manifest.RefPolicySchemaVersion + 1
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key("newer"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.Read(t.Context(), s, "newer"); !errors.Is(err, manifest.ErrSchemaVersion) {
		t.Errorf("newer schema: got %v, want ErrSchemaVersion", err)
	}

	errStore := errors.New("store down")
	s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errStore)})
	if _, err := manifest.Read(t.Context(), s, "newer"); !errors.Is(err, errStore) {
		t.Errorf("store error: got %v, want it wrapped", err)
	}
}
