// Package signing signs and verifies margit data with the hybrid key set.
// See docs/adr/0012-signing.md.
package signing

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// KeySetKey is the key of the key set in the bucket.
const KeySetKey = "auth/signing-keys"

// SchemaVersion is the only key set schema version this code reads and writes.
const SchemaVersion = 1

// ErrSchemaVersion means the key set has a schema version this code doesn't
// know.
var ErrSchemaVersion = errors.New("signing: unsupported key set schema version")

const maxBackoff = 2 * time.Second

// keySetTimeout bounds one read of the key set. A Verifier holds its lock
// during the read, so a hung one would block every other verification.
const keySetTimeout = 10 * time.Second

// Decode decodes a key set and checks its schema version. It keeps every key,
// including keys it can't parse.
func Decode(b []byte) (*margitv1.KeySet, error) {
	ks := &margitv1.KeySet{}
	if err := proto.Unmarshal(b, ks); err != nil {
		return nil, fmt.Errorf("signing: decode key set: %w", err)
	}
	if v := ks.GetSchemaVersion(); v != SchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	return ks, nil
}

type getPutter interface {
	objectstore.Getter
	objectstore.Putter
}

// Publish adds keys (PKIX DER) to the key set, creating it if it doesn't
// exist, and returns the keys its own write added. After a 412 or an unknown
// outcome it reads the set again, which finds a write whose reply was lost.
// It retries until ctx ends.
//
// A write whose reply was lost added its keys, but the retry finds them
// present and doesn't return them.
func Publish(ctx context.Context, s getPutter, keys [][]byte) (added [][]byte, err error) {
	backoff := 50 * time.Millisecond
	for {
		added, err := publishOnce(ctx, s, keys)
		if err == nil {
			return added, nil
		}
		if errors.Is(err, ErrSchemaVersion) || errors.Is(err, objectstore.ErrInvalidKey) {
			return nil, err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("signing: publish keys: %w: %w", ctx.Err(), err)
		case <-t.C:
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

func publishOnce(ctx context.Context, s getPutter, keys [][]byte) ([][]byte, error) {
	ks, version, err := readKeySet(ctx, s, "")
	cond := objectstore.IfMatch(version)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		ks = &margitv1.KeySet{SchemaVersion: SchemaVersion}
		cond = objectstore.CreateOnly()
	case err != nil:
		return nil, err
	}

	next, ok := proto.Clone(ks).(*margitv1.KeySet)
	if !ok {
		return nil, errors.New("signing: clone key set")
	}
	var added [][]byte
	for _, k := range keys {
		if !slices.ContainsFunc(next.GetKeys(), func(have []byte) bool { return bytes.Equal(have, k) }) {
			next.Keys = append(next.Keys, k)
			added = append(added, k)
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token)
	next.WriterToken = token

	// The clone keeps unknown fields and keys this code can't parse.
	b, err := proto.Marshal(next)
	if err != nil {
		return nil, fmt.Errorf("signing: encode key set: %w", err)
	}
	if _, err := s.Put(ctx, KeySetKey, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		return nil, fmt.Errorf("signing: write key set: %w", err)
	}
	return added, nil
}

// readKeySet reads and decodes the key set. With ifNoneMatch set to the
// current version, it returns objectstore.ErrNotModified.
func readKeySet(ctx context.Context, g objectstore.Getter, ifNoneMatch objectstore.Version) (*margitv1.KeySet, objectstore.Version, error) {
	ctx, cancel := context.WithTimeout(ctx, keySetTimeout)
	defer cancel()
	o, err := g.Get(ctx, KeySetKey, ifNoneMatch)
	if err != nil {
		return nil, "", fmt.Errorf("signing: read key set: %w", err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, "", fmt.Errorf("signing: read key set: %w", err)
	}
	ks, err := Decode(b)
	if err != nil {
		return nil, "", err
	}
	return ks, o.Version, nil
}
