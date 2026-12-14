package createorg_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var alice = wal.Actor{Subject: "serviceaccount:alice", TokenID: "01JF0000000000000000000001", RequestID: "01JF0000000000000000000002"}

func create(t *testing.T, s *fake.Store, name string) error {
	t.Helper()
	_, err := createorg.Create(t.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), alice, name)
	return err
}

// events returns the audit events in s.
func events(t *testing.T, s *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	var out []*margitv1.AuditEvent
	for o, err := range s.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), s, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func TestCreate(t *testing.T) {
	s := fake.New(nil)
	id, err := createorg.Create(t.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), alice, "acme")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	o, err := org.Read(t.Context(), s, "acme")
	if err != nil {
		t.Fatalf("org.Read: %v", err)
	}
	if !ulid.Valid(o.GetId()) || len(o.GetWriterToken()) != 16 {
		t.Fatalf("organization = %v", o)
	}
	if id != o.GetId() {
		t.Errorf("Create returned %q, stored ID is %q", id, o.GetId())
	}
	es := events(t, s)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	e := es[0]
	if c := e.GetOrganizationCreated(); c.GetOrgId() != o.GetId() || c.GetName() != "acme" ||
		e.GetActor() != alice.Subject || e.GetActorTokenId() != alice.TokenID || e.GetRequestId() != alice.RequestID {
		t.Errorf("event = %v, want organization %s created by %+v", e, o.GetId(), alice)
	}
}

func TestCreateInvalidName(t *testing.T) {
	s := fake.New(nil)
	if err := create(t, s, "Acme"); !errors.Is(err, names.ErrName) {
		t.Fatalf("got %v, want names.ErrName", err)
	}
	if _, err := s.Get(t.Context(), org.Key("Acme"), ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Create wrote the organization: %v", err)
	}
	if es := events(t, s); len(es) != 0 {
		t.Errorf("events = %v, want none", es)
	}
}

func TestCreateExists(t *testing.T) {
	s := fake.New(nil)
	if err := create(t, s, "acme"); err != nil {
		t.Fatal(err)
	}
	first, err := org.Read(t.Context(), s, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := create(t, s, "acme"); !errors.Is(err, createorg.ErrExists) {
		t.Fatalf("got %v, want ErrExists", err)
	}
	if again, err := org.Read(t.Context(), s, "acme"); err != nil || again.GetId() != first.GetId() {
		t.Fatalf("organization changed to %v (%v)", again, err)
	}
	if es := events(t, s); len(es) != 1 {
		t.Errorf("%d events, want only the first create's", len(es))
	}
}

func TestCreateAuditFails(t *testing.T) {
	boom := errors.New("boom")
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)})
	if err := create(t, s, "acme"); !errors.Is(err, boom) {
		t.Fatalf("got %v, want %v", err, boom)
	}
	if _, err := s.Get(t.Context(), org.Key("acme"), ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Create wrote the organization without an event: %v", err)
	}
}

func TestCreateCheckFails(t *testing.T) {
	boom := errors.New("boom")
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpGet, Key: "orgs/*/org", Fault: fake.Fail(boom)})
	if err := create(t, s, "acme"); !errors.Is(err, boom) {
		t.Fatalf("got %v, want %v", err, boom)
	}
	if es := events(t, s); len(es) != 0 {
		t.Errorf("events = %v, want none", es)
	}
}

// The write landed but its reply was lost, so the read-back finds this
// create's own ID.
func TestCreateLostReply(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "orgs/*/org", Times: 1, Fault: fake.DropResponse()})
	if err := create(t, s, "acme"); err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateUnknownOutcome(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "orgs/*/org", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := create(t, s, "acme"); !errors.Is(err, createorg.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}

// TestCreateDeadline checks, on fake time, that the write and its read-backs
// give up one minute after they start, though the caller allows an hour.
func TestCreateDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "orgs/*/org", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		// Skip the existence check before the write.
		s.Add(fake.Rule{Op: fake.OpGet, Key: "orgs/*/org", Skip: 1, Fault: fake.Delay(time.Hour)})
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		start := time.Now()
		_, err := createorg.Create(ctx, s, audit.NewWriter(s, signingtest.Signer(), time.Now), alice, "acme")
		if !errors.Is(err, createorg.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		if d := time.Since(start); d != time.Minute {
			t.Fatalf("took %v, want 1m", d)
		}
	})
}

// The write landed but its reply was lost, and the read-back finds bytes this
// code can't decode, so it can't tell whether they are its own.
func TestCreateUndecodable(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "orgs/*/org", Times: 1, Fault: fake.DropResponse()})
	s.Add(fake.Rule{Op: fake.OpGet, Key: "orgs/*/org", Skip: 1, Fault: fake.Corrupt()})
	if err := create(t, s, "acme"); !errors.Is(err, createorg.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}
