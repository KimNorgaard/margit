package token

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// RevocationsKey is the key of the revocations object.
	RevocationsKey = "auth/revocations"
	// RevocationsSchemaVersion is the only revocations schema version.
	RevocationsSchemaVersion = 1

	// MaxStale is how old a pod's copy of the revocations may get before a
	// request revalidates it.
	MaxStale = 10 * time.Second

	// refreshTimeout bounds a revalidation. At MaxStale, a copy is never older
	// than that when a waiting request uses it.
	refreshTimeout = MaxStale

	// A revocation older than this covers only expired tokens. The extra day
	// absorbs clock differences between writers.
	pruneAge   = MaxLifetime + 24*time.Hour
	maxBackoff = 2 * time.Second
)

// ErrSchemaVersion means the revocations object has a schema version this
// code doesn't know.
var ErrSchemaVersion = errors.New("token: unsupported revocations schema version")

// DecodeRevocations decodes the revocations object and checks its schema
// version.
func DecodeRevocations(b []byte) (*margitv1.Revocations, error) {
	r := &margitv1.Revocations{}
	if err := proto.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("token: decode revocations: %w", err)
	}
	if v := r.GetSchemaVersion(); v != RevocationsSchemaVersion {
		return nil, fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	return r, nil
}

type getPutter interface {
	objectstore.Getter
	objectstore.Putter
}

// EnsureRevocations creates an empty revocations object if none exists.
func EnsureRevocations(ctx context.Context, s getPutter, now time.Time) error {
	return update(ctx, s, now, func(*margitv1.Revocations) bool { return false })
}

// RevokeID revokes the token with ID id, a canonical ULID. An ID older than
// every live token writes nothing.
func RevokeID(ctx context.Context, s getPutter, id string, now time.Time) error {
	if !ulid.Valid(id) {
		return fmt.Errorf("%w: %q isn't a canonical ULID", ErrInvalid, id)
	}
	if now.Sub(ulid.Time(id)) > pruneAge {
		return nil
	}
	return update(ctx, s, now, func(r *margitv1.Revocations) bool {
		if slices.Contains(r.GetTokenIds(), id) {
			return false
		}
		r.TokenIds = append(r.TokenIds, id)
		return true
	})
}

// RevokeSubject revokes every token of subject issued before before. A
// stored time for the subject only moves forward. A time older than every
// live token writes nothing.
func RevokeSubject(ctx context.Context, s getPutter, subject string, before, now time.Time) error {
	if subject == "" {
		return fmt.Errorf("%w: no subject", ErrInvalid)
	}
	if now.Sub(before) > pruneAge {
		return nil
	}
	return update(ctx, s, now, func(r *margitv1.Revocations) bool {
		for _, sr := range r.GetSubjects() {
			if sr.GetSubject() != subject {
				continue
			}
			if !sr.GetBefore().AsTime().Before(before) {
				return false
			}
			sr.Before = timestamppb.New(before)
			return true
		}
		r.Subjects = append(r.Subjects, &margitv1.SubjectRevocation{Subject: subject, Before: timestamppb.New(before)})
		return true
	})
}

// update applies change to the revocations and writes them, creating the
// object if it is missing. change reports whether it changed anything. After
// a 412 or an unknown outcome it reads again, which finds a write whose reply
// was lost, so change must be idempotent. It retries until ctx ends.
func update(ctx context.Context, s getPutter, now time.Time, change func(*margitv1.Revocations) bool) error {
	backoff := 50 * time.Millisecond
	for {
		err := updateOnce(ctx, s, now, change)
		if err == nil || errors.Is(err, ErrSchemaVersion) {
			return err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("token: write revocations: %w: %w", ctx.Err(), err)
		case <-t.C:
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

func updateOnce(ctx context.Context, s getPutter, now time.Time, change func(*margitv1.Revocations) bool) error {
	r, version, err := readRevocations(ctx, s, "")
	cond := objectstore.IfMatch(version)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		r = &margitv1.Revocations{SchemaVersion: RevocationsSchemaVersion}
		cond = objectstore.CreateOnly()
	case err != nil:
		return err
	}

	// The clone keeps unknown fields.
	next, ok := proto.Clone(r).(*margitv1.Revocations)
	if !ok {
		return errors.New("token: clone revocations")
	}
	if !change(next) && cond.MatchVersion() != "" {
		return nil
	}
	prune(next, now)
	writer := make([]byte, 16)
	_, _ = rand.Read(writer)
	next.WriterToken = writer
	b, err := proto.Marshal(next)
	if err != nil {
		return fmt.Errorf("token: encode revocations: %w", err)
	}
	if _, err := s.Put(ctx, RevocationsKey, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		return fmt.Errorf("token: write revocations: %w", err)
	}
	return nil
}

// prune drops revocations whose tokens have all expired. It keeps an ID it
// can't read the time of.
func prune(r *margitv1.Revocations, now time.Time) {
	r.TokenIds = slices.DeleteFunc(r.GetTokenIds(), func(id string) bool {
		return ulid.Valid(id) && now.Sub(ulid.Time(id)) > pruneAge
	})
	r.Subjects = slices.DeleteFunc(r.GetSubjects(), func(sr *margitv1.SubjectRevocation) bool {
		return now.Sub(sr.GetBefore().AsTime()) > pruneAge
	})
}

func readRevocations(ctx context.Context, g objectstore.Getter, ifNoneMatch objectstore.Version) (*margitv1.Revocations, objectstore.Version, error) {
	o, err := g.Get(ctx, RevocationsKey, ifNoneMatch)
	if err != nil {
		return nil, "", fmt.Errorf("token: read revocations: %w", err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, "", fmt.Errorf("token: read revocations: %w", err)
	}
	r, err := DecodeRevocations(b)
	if err != nil {
		return nil, "", err
	}
	return r, o.Version, nil
}

// RevocationCache is a pod's copy of the revocations, revalidated with a
// conditional GET once it is MaxStale old.
type RevocationCache struct {
	g   objectstore.Getter
	now func() time.Time

	mu       sync.Mutex
	inflight *refresh
	version  objectstore.Version
	fetched  time.Time
	ids      map[string]bool
	subjects map[string]time.Time
}

// NewRevocationCache returns a cache that reads the revocations from g.
func NewRevocationCache(g objectstore.Getter, now func() time.Time) *RevocationCache {
	return &RevocationCache{g: g, now: now}
}

// refresh is one revalidation. Requests that need it wait for done, and err is
// set before done closes.
type refresh struct {
	done chan struct{}
	err  error
}

// Revoked reports whether t is revoked. It fails when the copy is stale and
// can't be revalidated, so a revoked token never outlives a store outage.
func (c *RevocationCache) Revoked(ctx context.Context, t *margitv1.AccessToken) (bool, error) {
	if err := c.fresh(ctx); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	before, ok := c.subjects[t.GetSubject()]
	return c.ids[t.GetId()] || ok && ulid.Time(t.GetId()).Before(before), nil
}

// SubjectBefore returns the time before which subject's tokens are revoked,
// and whether there is one. It fails as Revoked does.
func (c *RevocationCache) SubjectBefore(ctx context.Context, subject string) (time.Time, bool, error) {
	if err := c.fresh(ctx); err != nil {
		return time.Time{}, false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	before, ok := c.subjects[subject]
	return before, ok, nil
}

// fresh returns once the copy is less than MaxStale old or was revalidated
// while it waited. Requests share one revalidation and its result. It has a
// deadline of its own, so it neither hangs nor ends with the request that
// started it.
func (c *RevocationCache) fresh(ctx context.Context) error {
	c.mu.Lock()
	now := c.now()
	if c.ids != nil && now.Sub(c.fetched) < MaxStale {
		c.mu.Unlock()
		return nil
	}
	f := c.inflight
	if f == nil {
		f = &refresh{done: make(chan struct{})}
		c.inflight = f
		go c.revalidate(context.WithoutCancel(ctx), f, now, c.version)
	}
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return fmt.Errorf("token: wait for revocations: %w", ctx.Err())
	}
}

// revalidate reads the revocations if they changed since version, and ends f.
func (c *RevocationCache) revalidate(ctx context.Context, f *refresh, now time.Time, version objectstore.Version) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	r, version, err := readRevocations(ctx, c.g, version)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case errors.Is(err, objectstore.ErrNotModified):
		c.fetched = now
	case err != nil:
		f.err = err
	default:
		c.load(r, version)
		c.fetched = now
	}
	c.inflight = nil
	close(f.done)
}

// load replaces the copy. c.mu must be held.
func (c *RevocationCache) load(r *margitv1.Revocations, version objectstore.Version) {
	c.version = version
	c.ids = make(map[string]bool, len(r.GetTokenIds()))
	for _, id := range r.GetTokenIds() {
		c.ids[id] = true
	}
	c.subjects = make(map[string]time.Time, len(r.GetSubjects()))
	for _, sr := range r.GetSubjects() {
		if b := sr.GetBefore().AsTime(); b.After(c.subjects[sr.GetSubject()]) {
			c.subjects[sr.GetSubject()] = b
		}
	}
}
