// Package fake is an in-memory object store for tests. It guarantees no more
// than the weakest real backend: versions are content hashes, so they repeat
// when the content repeats, as S3 ETags do.
package fake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

type object struct {
	data     []byte
	version  objectstore.Version
	modified time.Time
}

// Store is an in-memory object store. The zero value is not usable, use New.
type Store struct {
	mu      sync.Mutex
	now     func() time.Time
	objects map[string]object
}

// New returns an empty store. now sets the clock for LastModified, and nil
// means time.Now.
func New(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{now: now, objects: map[string]object{}}
}

// Get implements objectstore.Getter.
func (s *Store) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if err := objectstore.ValidateKey(key); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	o, ok := s.objects[key]
	s.mu.Unlock()
	switch {
	case !ok:
		return nil, objectstore.ErrNotFound
	case ifNoneMatch != "" && ifNoneMatch == o.version:
		return nil, objectstore.ErrNotModified
	}
	return &objectstore.Object{
		Body:    io.NopCloser(bytes.NewReader(o.data)),
		Size:    int64(len(o.data)),
		Version: o.version,
	}, nil
}

// Put implements objectstore.Putter.
func (s *Store) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if err := objectstore.ValidateKey(key); err != nil {
		return "", err
	}
	if err := cond.Validate(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", objectstore.ErrUnknownOutcome, err)
	}
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return "", fmt.Errorf("%w: read body: %w", objectstore.ErrUnknownOutcome, err)
	}
	if int64(len(data)) != size {
		// A real store never sees a matching request, so the outcome reported is
		// the same as for a broken upload.
		return "", fmt.Errorf("%w: body has %d bytes, size is %d", objectstore.ErrUnknownOutcome, len(data), size)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cur, exists := s.objects[key]
	if cond.IsCreateOnly() && exists {
		return "", objectstore.ErrPreconditionFailed
	}
	if v := cond.MatchVersion(); v != "" && (!exists || cur.version != v) {
		return "", objectstore.ErrPreconditionFailed
	}
	sum := sha256.Sum256(data)
	o := object{data: data, version: objectstore.Version(hex.EncodeToString(sum[:])), modified: s.now()}
	s.objects[key] = o
	return o.version, nil
}

// List implements objectstore.Lister. It takes a snapshot when iteration
// starts, which is more than S3 promises, so callers must not rely on it.
func (s *Store) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(objectstore.Entry{}, err)
			return
		}
		s.mu.Lock()
		keys := make([]string, 0, len(s.objects))
		for k := range s.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		entries := make([]objectstore.Entry, 0, len(keys))
		lastPrefix := ""
		for _, k := range keys {
			if delimiter != "" {
				if i := strings.Index(k[len(prefix):], delimiter); i >= 0 {
					// Keys sharing a common prefix sort next to each other, so the
					// prefix is emitted once, where its first key would be.
					p := k[:len(prefix)+i+len(delimiter)]
					if p != lastPrefix {
						entries = append(entries, objectstore.Entry{Key: p, IsPrefix: true})
						lastPrefix = p
					}
					continue
				}
			}
			o := s.objects[k]
			entries = append(entries, objectstore.Entry{Key: k, Size: int64(len(o.data)), Version: o.version, LastModified: o.modified})
		}
		s.mu.Unlock()
		for _, e := range entries {
			if !yield(e, nil) {
				return
			}
		}
	}
}

// Delete implements objectstore.Deleter.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := objectstore.ValidateKey(key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return nil
}
