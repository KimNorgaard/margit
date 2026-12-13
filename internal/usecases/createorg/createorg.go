// Package createorg creates organizations.
// See docs/adr/0013-orgs-and-repositories.md and docs/adr/0026-audit-log.md.
package createorg

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/org"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrExists means the organization already exists.
	ErrExists = errors.New("createorg: organization exists")

	// ErrUnknownOutcome means the organization's write was sent and its outcome
	// is unknown. Reading the organization tells the caller.
	ErrUnknownOutcome = errors.New("createorg: outcome unknown")
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Create creates the organization name, records a by aw first, and returns
// the organization's ID. It doesn't authorize the caller.
func Create(ctx context.Context, s store, aw *audit.Writer, a wal.Actor, name string) (string, error) {
	if err := names.CheckOrg(name); err != nil {
		return "", err
	}
	// The check keeps a request for an existing name from leaving an event. A
	// create that races it still writes one, for an organization another
	// writer made.
	switch o, err := s.Get(ctx, org.Key(name), ""); {
	case err == nil:
		_ = o.Body.Close()
		return "", fmt.Errorf("%w: %s", ErrExists, name)
	case !errors.Is(err, objectstore.ErrNotFound):
		return "", fmt.Errorf("createorg: %s: %w", name, err)
	}

	token := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(token)
	id := ulid.New(time.Now())
	b, err := org.Encode(&margitv1.Organization{SchemaVersion: org.SchemaVersion, WriterToken: token, Id: id})
	if err != nil {
		return "", err
	}

	if err := aw.Write(ctx, &margitv1.AuditEvent{
		Actor: a.Subject, ActorTokenId: a.TokenID, RequestId: a.RequestID,
		Body: &margitv1.AuditEvent_OrganizationCreated{OrganizationCreated: &margitv1.OrganizationCreated{OrgId: id, Name: name}},
	}); err != nil {
		return "", fmt.Errorf("createorg: %s: %w", name, err)
	}

	ctx, cancel := context.WithTimeout(ctx, wal.CommitTimeout)
	defer cancel()
	err = createonly.Put(ctx, s, org.Key(name), b, func(stored []byte) (bool, error) {
		o, err := org.Decode(stored)
		return o.GetId() == id, err
	})
	switch {
	case errors.Is(err, createonly.ErrExists):
		return "", fmt.Errorf("%w: %s", ErrExists, name)
	case errors.Is(err, createonly.ErrUnknownOutcome):
		return "", fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
	case err != nil:
		return "", fmt.Errorf("createorg: %s: %w", name, err)
	}
	return id, nil
}
