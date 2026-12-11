// Package org encodes and reads organization objects.
// See docs/adr/0013-orgs-and-repositories.md.
package org

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the only organization schema version this code reads and
// writes.
const SchemaVersion = 1

var (
	// ErrSchemaVersion means the organization has a schema version this code
	// doesn't know.
	ErrSchemaVersion = errors.New("org: unsupported schema version")

	// ErrID means the organization's ID isn't a ULID.
	ErrID = errors.New("org: invalid ID")
)

// Key returns the key of an organization's object.
func Key(org string) string {
	return "orgs/" + org + "/org"
}

// Encode validates o and encodes it. Unknown fields from Decode are kept.
func Encode(o *margitv1.Organization) ([]byte, error) {
	if err := validate(o); err != nil {
		return nil, err
	}
	b, err := proto.Marshal(o)
	if err != nil {
		return nil, fmt.Errorf("org: encode: %w", err)
	}
	return b, nil
}

// Decode decodes and validates an organization.
func Decode(b []byte) (*margitv1.Organization, error) {
	o := &margitv1.Organization{}
	if err := proto.Unmarshal(b, o); err != nil {
		return nil, fmt.Errorf("org: decode: %w", err)
	}
	if err := validate(o); err != nil {
		return nil, err
	}
	return o, nil
}

func validate(o *margitv1.Organization) error {
	if v := o.GetSchemaVersion(); v != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if !ulid.Valid(o.GetId()) {
		return fmt.Errorf("%w: %q", ErrID, o.GetId())
	}
	return nil
}

// Read reads and decodes an organization. It returns names.ErrName for an
// invalid name without a request, and a missing organization wraps
// objectstore.ErrNotFound.
func Read(ctx context.Context, g objectstore.Getter, org string) (*margitv1.Organization, error) {
	if err := names.CheckOrg(org); err != nil {
		return nil, err
	}
	obj, err := g.Get(ctx, Key(org), "")
	if err != nil {
		return nil, fmt.Errorf("org: read %s: %w", org, err)
	}
	defer func() { _ = obj.Body.Close() }()
	b, err := io.ReadAll(obj.Body)
	if err != nil {
		return nil, fmt.Errorf("org: read %s: %w", org, err)
	}
	o, err := Decode(b)
	if err != nil {
		return nil, fmt.Errorf("org: read %s: %w", org, err)
	}
	return o, nil
}
