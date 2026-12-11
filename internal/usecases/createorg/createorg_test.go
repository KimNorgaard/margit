package createorg_test

import (
	"errors"
	"testing"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
)

func TestCreate(t *testing.T) {
	s := fake.New(nil)
	if err := createorg.Create(t.Context(), s, "acme"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	o, err := org.Read(t.Context(), s, "acme")
	if err != nil {
		t.Fatalf("org.Read: %v", err)
	}
	if !ulid.Valid(o.GetId()) || len(o.GetWriterToken()) != 16 {
		t.Fatalf("organization = %v", o)
	}
}

func TestCreateInvalidName(t *testing.T) {
	s := fake.New(nil)
	if err := createorg.Create(t.Context(), s, "Acme"); !errors.Is(err, names.ErrName) {
		t.Fatalf("got %v, want names.ErrName", err)
	}
	if _, err := s.Get(t.Context(), org.Key("Acme"), ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Create wrote the organization: %v", err)
	}
}

func TestCreateExists(t *testing.T) {
	s := fake.New(nil)
	if err := createorg.Create(t.Context(), s, "acme"); err != nil {
		t.Fatal(err)
	}
	first, err := org.Read(t.Context(), s, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := createorg.Create(t.Context(), s, "acme"); !errors.Is(err, createorg.ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
	if again, err := org.Read(t.Context(), s, "acme"); err != nil || again.GetId() != first.GetId() {
		t.Fatalf("organization changed to %v (%v)", again, err)
	}
}

// The write landed but its reply was lost, so the read-back finds this
// create's own ID.
func TestCreateLostReply(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.DropResponse()})
	if err := createorg.Create(t.Context(), s, "acme"); err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateUnknownOutcome(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := createorg.Create(t.Context(), s, "acme"); !errors.Is(err, createorg.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}

// A stored organization this code can't decode can't be judged as this
// create's own, so the outcome is unknown.
func TestCreateUndecodable(t *testing.T) {
	s := fake.New(nil)
	if err := createorg.Create(t.Context(), s, "acme"); err != nil {
		t.Fatal(err)
	}
	s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Corrupt()})
	if err := createorg.Create(t.Context(), s, "acme"); !errors.Is(err, createorg.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}
