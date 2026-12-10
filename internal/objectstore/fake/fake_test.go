package fake_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/objectstore/objectstoretest"
)

func TestContract(t *testing.T) {
	objectstoretest.Run(t, func(*testing.T) objectstoretest.Store { return fake.New(nil) })
}

func TestClock(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s := fake.New(func() time.Time { return at })
	if _, err := s.Put(t.Context(), "k", strings.NewReader(""), 0, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		if !e.LastModified.Equal(at) {
			t.Errorf("LastModified = %v, want %v", e.LastModified, at)
		}
	}
}

func TestVersionRepeatsWithContent(t *testing.T) {
	s := fake.New(nil)
	ctx := t.Context()
	v1, err := s.Put(ctx, "a", strings.NewReader("same"), 4, objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	v2, err := s.Put(ctx, "b", strings.NewReader("same"), 4, objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	if v1 != v2 {
		t.Errorf("versions differ for the same content: %q, %q", v1, v2)
	}
}

func TestCanceledContext(t *testing.T) {
	s := fake.New(nil)
	if _, err := s.Put(t.Context(), "existing", strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Put(ctx, "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
	if !errors.Is(err, objectstore.ErrUnknownOutcome) || !errors.Is(err, context.Canceled) {
		t.Errorf("Put with a canceled context: got %v, want ErrUnknownOutcome and context.Canceled", err)
	}
	if _, err := s.Get(ctx, "k", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("Get with a canceled context: got %v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete with a canceled context: got %v", err)
	}
	var listErr error
	for _, err := range s.List(ctx, "", "") {
		listErr = err
	}
	if !errors.Is(listErr, context.Canceled) {
		t.Errorf("List with a canceled context: got %v", listErr)
	}
}
