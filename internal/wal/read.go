package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrCorrupt means a WAL object doesn't match the size or hash its descriptor
// records.
var ErrCorrupt = errors.New("wal: object doesn't match its descriptor")

// Read reads the WAL entry that ref describes, checks its size and SHA-384
// hash, and decodes it.
func Read(ctx context.Context, g objectstore.Getter, ref *margitv1.ObjectRef) (*margitv1.SignedEntry, *margitv1.Entry, error) {
	o, err := g.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	defer func() { _ = o.Body.Close() }()

	// One byte past the size is enough to tell that the object is too long.
	b, err := io.ReadAll(io.LimitReader(o.Body, int64(ref.GetSize())+1)) //nolint:gosec // A size above MaxInt64 can't match anyway.
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	if uint64(len(b)) != ref.GetSize() {
		return nil, nil, fmt.Errorf("%w: %s has %d bytes, want %d", ErrCorrupt, ref.GetKey(), len(b), ref.GetSize())
	}
	if sum := sha512.Sum384(b); !bytes.Equal(sum[:], ref.GetSha384()) {
		return nil, nil, fmt.Errorf("%w: %s has the wrong SHA-384", ErrCorrupt, ref.GetKey())
	}

	se, e, err := Decode(b)
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	return se, e, nil
}
