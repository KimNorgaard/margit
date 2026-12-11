// Package createorg creates organizations.
// See docs/adr/0013-orgs-and-repositories.md.
package createorg

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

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

// Create creates the organization name. It doesn't authorize the caller.
func Create(ctx context.Context, s store, name string) error {
	if err := names.CheckOrg(name); err != nil {
		return err
	}
	token := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(token)
	id := ulid.New(time.Now())
	b, err := org.Encode(&margitv1.Organization{SchemaVersion: org.SchemaVersion, WriterToken: token, Id: id})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, wal.CommitTimeout)
	defer cancel()
	err = createonly.Put(ctx, s, org.Key(name), b, func(stored []byte) (bool, error) {
		o, err := org.Decode(stored)
		return o.GetId() == id, err
	})
	switch {
	case errors.Is(err, createonly.ErrExists):
		return fmt.Errorf("%w: %s", ErrExists, name)
	case errors.Is(err, createonly.ErrUnknownOutcome):
		return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
	case err != nil:
		return fmt.Errorf("createorg: %s: %w", name, err)
	}
	return nil
}
