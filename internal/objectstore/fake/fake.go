// Package fake is an in-memory object store for tests. It guarantees no more
// than the weakest real backend: versions are content hashes, so they repeat
// when the content repeats, as S3 ETags do.
package fake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	rules   []*rule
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
	r := s.pick(OpGet, key, CondNone)
	if err := before(ctx, r); err != nil {
		return nil, err
	}
	s.mu.Lock()
	o, ok := s.objects[key]
	s.mu.Unlock()
	var err error
	switch {
	case !ok:
		err = objectstore.ErrNotFound
	case ifNoneMatch != "" && ifNoneMatch == o.version:
		err = objectstore.ErrNotModified
	}
	if ferr := s.after(ctx, r, err == nil); ferr != nil {
		return nil, ferr
	}
	if err != nil {
		return nil, err
	}
	data := s.mangle(r, o.data)
	return &objectstore.Object{
		Body:    io.NopCloser(bytes.NewReader(data)),
		Size:    int64(len(data)),
		Version: o.version,
	}, nil
}

// mangle applies Truncate and Corrupt to a Get body, and releases the rule when
// the body is too short for the fault.
func (s *Store) mangle(r *rule, data []byte) []byte {
	if r == nil {
		return data
	}
	switch r.Fault.kind {
	case truncate:
		if r.Fault.n < len(data) {
			return data[:r.Fault.n]
		}
		s.release(r)
	case corrupt:
		if len(data) > 0 {
			// data is shared with the stored object, so corrupt a copy.
			c := slices.Clone(data)
			c[len(c)/2] ^= 0xff
			return c
		}
		s.release(r)
	case pass, dropResponse, delayReply, failAfter, fail, delay:
	}
	return data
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
	c := CondIfMatch
	if cond.IsCreateOnly() {
		c = CondCreateOnly
	}
	r := s.pick(OpPut, key, c)
	if err := before(ctx, r); err != nil {
		return "", lost(key, err)
	}
	v, err := s.write(key, data, cond)
	if ferr := s.after(ctx, r, err == nil); ferr != nil {
		return "", lost(key, ferr)
	}
	return v, err
}

// lost turns a lost reply into ErrUnknownOutcome, as the S3 store reports it.
// Other injected errors are returned as given.
func lost(key string, err error) error {
	if errors.Is(err, errLost) {
		return fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
	}
	return err
}

func (s *Store) write(key string, data []byte, cond objectstore.Condition) (objectstore.Version, error) {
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
	return s.listFrom(ctx, prefix, delimiter, "")
}

// ListAfter implements objectstore.Lister, with List's snapshot.
func (s *Store) ListAfter(ctx context.Context, prefix, after string) iter.Seq2[objectstore.Entry, error] {
	return s.listFrom(ctx, prefix, "", after)
}

func (s *Store) listFrom(ctx context.Context, prefix, delimiter, after string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(objectstore.Entry{}, err)
			return
		}
		r := s.pick(OpList, prefix, CondNone)
		if err := before(ctx, r); err != nil {
			yield(objectstore.Entry{}, err)
			return
		}
		s.mu.Lock()
		keys := make([]string, 0, len(s.objects))
		for k := range s.objects {
			if strings.HasPrefix(k, prefix) && k > after {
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
		if err := s.after(ctx, r, true); err != nil {
			yield(objectstore.Entry{}, err)
			return
		}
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
	r := s.pick(OpDelete, key, CondNone)
	if err := before(ctx, r); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	return s.after(ctx, r, true)
}
