// Package checkpoint encodes, decodes and reads the checkpoints that
// compaction writes. See docs/adr/0029-compaction-and-gc.md.
package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion is the only checkpoint schema version this code reads and
// writes.
const SchemaVersion = 1

var (
	// ErrSchemaVersion means the checkpoint has a schema version this code
	// doesn't know.
	ErrSchemaVersion = errors.New("checkpoint: unsupported schema version")

	// ErrRepoID means the checkpoint's repository ID isn't a ULID.
	ErrRepoID = errors.New("checkpoint: invalid repository ID")

	// ErrCorrupt means a checkpoint doesn't match the reference that named
	// it: a key outside the repository's checkpoints, the wrong size or hash,
	// or another repository's ID.
	ErrCorrupt = errors.New("checkpoint: corrupt")
)

// Key returns the key of the checkpoint with the given ULID.
func Key(repoID, id string) string {
	return "repos/" + repoID + "/checkpoints/" + id
}

// Encode validates c and encodes it. Unknown fields from Decode are kept.
func Encode(c *margitv1.Checkpoint) ([]byte, error) {
	if err := validate(c); err != nil {
		return nil, err
	}
	b, err := proto.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: encode: %w", err)
	}
	return b, nil
}

// Decode decodes and validates a checkpoint.
func Decode(b []byte) (*margitv1.Checkpoint, error) {
	c := &margitv1.Checkpoint{}
	if err := proto.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%w: decode: %w", ErrCorrupt, err)
	}
	if err := validate(c); err != nil {
		return nil, err
	}
	return c, nil
}

func validate(c *margitv1.Checkpoint) error {
	if v := c.GetSchemaVersion(); v != SchemaVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if !ulid.Valid(c.GetRepoId()) {
		return fmt.Errorf("%w: %q", ErrRepoID, c.GetRepoId())
	}
	return nil
}

// Read reads the checkpoint that ref names in repository repoID. It refuses a
// key outside the repository's checkpoints before any request, because the
// manifest and earlier checkpoints that hold ref are unsigned.
func Read(ctx context.Context, g objectstore.Getter, repoID string, ref *margitv1.ObjectRef) (*margitv1.Checkpoint, error) {
	key := ref.GetKey()
	id, ok := strings.CutPrefix(key, Key(repoID, ""))
	if !ulid.Valid(repoID) || !ok || !ulid.Valid(id) {
		return nil, fmt.Errorf("%w: key %q isn't a checkpoint of repository %q", ErrCorrupt, key, repoID)
	}
	o, err := g.Get(ctx, key, "")
	if err != nil {
		return nil, fmt.Errorf("checkpoint: read %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()

	// One byte past the size is enough to tell that the object is too long.
	b, err := io.ReadAll(io.LimitReader(o.Body, int64(ref.GetSize())+1)) // #nosec G115 -- From MaxInt64 up, the limit is zero or negative, so nothing is read and the size check fails.
	if err != nil {
		return nil, fmt.Errorf("checkpoint: read %s: %w", key, err)
	}
	if uint64(len(b)) != ref.GetSize() {
		return nil, fmt.Errorf("%w: %s has %d bytes, want %d", ErrCorrupt, key, len(b), ref.GetSize())
	}
	if sum := sha512.Sum384(b); !bytes.Equal(sum[:], ref.GetSha384()) {
		return nil, fmt.Errorf("%w: %s has the wrong SHA-384", ErrCorrupt, key)
	}
	c, err := Decode(b)
	if err != nil {
		return nil, fmt.Errorf("checkpoint: read %s: %w", key, err)
	}
	if c.GetRepoId() != repoID {
		return nil, fmt.Errorf("%w: %s belongs to repository %q", ErrCorrupt, key, c.GetRepoId())
	}
	return c, nil
}
