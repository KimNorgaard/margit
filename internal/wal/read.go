package wal

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrCorrupt means a WAL object doesn't match the size or hash its descriptor
// records, doesn't decode, or holds an entry of another repository or
// sequence number.
var ErrCorrupt = errors.New("wal: object doesn't match its descriptor")

// Read reads the WAL entry of repoID that ref describes. It checks the size
// and SHA-384 hash, verifies the signatures with v, and only then decodes the
// entry. The entry's repository ID and sequence number must match repoID and
// ref's key, because the manifest that names the key isn't signed.
func Read(ctx context.Context, g objectstore.Getter, v Verifier, repoID string, ref *margitv1.ObjectRef) (*margitv1.SignedEntry, *margitv1.Entry, error) {
	o, err := g.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	defer func() { _ = o.Body.Close() }()

	// One byte past the size is enough to tell that the object is too long.
	b, err := io.ReadAll(io.LimitReader(o.Body, int64(ref.GetSize())+1)) // #nosec G115 -- From MaxInt64 up, the limit is zero or negative, so nothing is read and the size check fails.
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	if uint64(len(b)) != ref.GetSize() {
		return nil, nil, fmt.Errorf("%w: %s has %d bytes, want %d", ErrCorrupt, ref.GetKey(), len(b), ref.GetSize())
	}
	if sum := sha512.Sum384(b); !bytes.Equal(sum[:], ref.GetSha384()) {
		return nil, nil, fmt.Errorf("%w: %s has the wrong SHA-384", ErrCorrupt, ref.GetKey())
	}

	se, err := decodeSigned(b)
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	if err := v.Verify(ctx, repoID, Message(se.GetEntry()), se.GetSignatures()); err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	e, err := decodeEntry(se)
	if err != nil {
		return nil, nil, fmt.Errorf("wal: read %s: %w", ref.GetKey(), err)
	}
	if e.GetRepoId() != repoID || !strings.HasPrefix(ref.GetKey(), entryPrefix(repoID, e.GetSeq())) {
		return nil, nil, fmt.Errorf("%w: %s holds seq %d of repository %q", ErrCorrupt, ref.GetKey(), e.GetSeq(), e.GetRepoId())
	}
	return se, e, nil
}
