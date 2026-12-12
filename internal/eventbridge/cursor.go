package eventbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// CursorSchemaVersion is the only cursor schema version this code reads and
// writes.
const CursorSchemaVersion = 1

// ErrCursorSchemaVersion means the cursor has a schema version this code
// doesn't know. Delivery for the repository stops.
var ErrCursorSchemaVersion = errors.New("eventbridge: unsupported cursor schema version")

type getPutter interface {
	objectstore.Getter
	objectstore.Putter
}

// CursorKey returns the key of the cursor of repository repoID.
func CursorKey(repoID string) string {
	return "events/cursors/" + repoID
}

// DecodeCursor decodes a cursor and checks its schema version.
func DecodeCursor(b []byte) (*margitv1.Cursor, error) {
	c := &margitv1.Cursor{}
	if err := proto.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("eventbridge: decode cursor: %w", err)
	}
	if v := c.GetSchemaVersion(); v != CursorSchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrCursorSchemaVersion, v)
	}
	return c, nil
}

// readCursor reads the cursor of repoID. A missing cursor wraps
// objectstore.ErrNotFound.
func readCursor(ctx context.Context, g objectstore.Getter, repoID string) (*margitv1.Cursor, objectstore.Version, error) {
	o, err := g.Get(ctx, CursorKey(repoID), "")
	if err != nil {
		return nil, "", fmt.Errorf("eventbridge: read cursor of %s: %w", repoID, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, "", fmt.Errorf("eventbridge: read cursor of %s: %w", repoID, err)
	}
	c, err := DecodeCursor(b)
	if err != nil {
		return nil, "", fmt.Errorf("eventbridge: read cursor of %s: %w", repoID, err)
	}
	return c, o.Version, nil
}

// advance raises the cursor values of repoID to at least those in to, and
// returns the cursor as written or read. It never lowers a value, so two pods
// that advance one cursor at once both keep their progress. After a 412 or an
// unknown outcome it reads again, which finds a write whose reply was lost.
// It retries until ctx ends.
func advance(ctx context.Context, s getPutter, repoID string, to map[string]uint64) (*margitv1.Cursor, error) {
	return writeCursor(ctx, s, repoID, to, func(have uint64, ok bool, seq uint64) bool { return !ok || seq > have })
}

// start records start values for the webhooks of to that the cursor of
// repoID doesn't hold yet, and leaves every other value alone. A start skips
// entries without delivering them, so it must never raise a value another pod
// has already recorded.
func start(ctx context.Context, s getPutter, repoID string, to map[string]uint64) (*margitv1.Cursor, error) {
	return writeCursor(ctx, s, repoID, to, func(_ uint64, ok bool, _ uint64) bool { return !ok })
}

// writeCursor rewrites the cursor of repoID, setting each value of to for which
// set returns true, until it lands or ctx ends.
func writeCursor(ctx context.Context, s getPutter, repoID string, to map[string]uint64, set func(have uint64, ok bool, seq uint64) bool) (*margitv1.Cursor, error) {
	backoff := 50 * time.Millisecond
	for {
		c, err := updateOnce(ctx, s, repoID, to, set)
		if err == nil || errors.Is(err, ErrCursorSchemaVersion) {
			return c, err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("eventbridge: advance cursor of %s: %w: %w", repoID, ctx.Err(), err)
		case <-t.C:
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

func updateOnce(ctx context.Context, s getPutter, repoID string, to map[string]uint64, set func(uint64, bool, uint64) bool) (*margitv1.Cursor, error) {
	c, version, err := readCursor(ctx, s, repoID)
	cond := objectstore.IfMatch(version)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		c = &margitv1.Cursor{SchemaVersion: CursorSchemaVersion}
		cond = objectstore.CreateOnly()
	case err != nil:
		return nil, err
	}

	// The clone keeps fields a newer release added.
	next, ok := proto.Clone(c).(*margitv1.Cursor)
	if !ok {
		return nil, errors.New("eventbridge: clone cursor")
	}
	if next.Delivered == nil {
		next.Delivered = map[string]uint64{}
	}
	changed := false
	for name, seq := range to {
		if have, ok := next.GetDelivered()[name]; set(have, ok, seq) {
			next.Delivered[name] = seq
			changed = true
		}
	}
	if !changed {
		return c, nil
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token)
	next.WriterToken = token
	b, err := proto.Marshal(next)
	if err != nil {
		return nil, fmt.Errorf("eventbridge: encode cursor: %w", err)
	}
	if _, err := s.Put(ctx, CursorKey(repoID), bytes.NewReader(b), int64(len(b)), cond); err != nil {
		return nil, fmt.Errorf("eventbridge: write cursor of %s: %w", repoID, err)
	}
	return next, nil
}
