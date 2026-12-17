// Package objectstoretest is the contract test suite for object store
// implementations. Every implementation, the fake included, must pass Run.
package objectstoretest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

// Store is everything Run needs from an implementation.
type Store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
	objectstore.Deleter
}

// writers is how many goroutines race in the concurrency tests.
const writers = 32

// Run runs the contract against stores from newStore. Every subtest gets a new,
// empty store.
func Run(t *testing.T, newStore func(t *testing.T) Store) {
	t.Helper()
	tests := []struct {
		name string
		fn   func(t *testing.T, s Store)
	}{
		{"CreateOnly", testCreateOnly},
		{"IfMatch", testIfMatch},
		{"InvalidCondition", testInvalidCondition},
		{"ReadAfterWrite", testReadAfterWrite},
		{"ConditionalGet", testConditionalGet},
		{"ConcurrentIfMatch", testConcurrentIfMatch},
		{"ConcurrentCreateOnly", testConcurrentCreateOnly},
		{"List", testList},
		{"ListPaging", testListPaging},
		{"ListAfter", testListAfter},
		{"Delete", testDelete},
		{"Bodies", testBodies},
		{"ShortBody", testShortBody},
		{"LongBody", testLongBody},
		{"Keys", testKeys},
		{"ConcurrentReaders", testConcurrentReaders},
		{"ListEarlyStop", testListEarlyStop},
		{"ListVersions", testListVersions},
		{"History", testHistory},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.fn(t, newStore(t)) })
	}
}

func put(t *testing.T, s Store, key, body string, cond objectstore.Condition) (objectstore.Version, error) {
	t.Helper()
	return s.Put(t.Context(), key, bytes.NewReader([]byte(body)), int64(len(body)), cond)
}

func mustPut(t *testing.T, s Store, key, body string, cond objectstore.Condition) objectstore.Version {
	t.Helper()
	v, err := put(t, s, key, body, cond)
	if err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
	if v == "" {
		t.Fatalf("Put(%q) returned an empty version", key)
	}
	return v
}

func get(t *testing.T, s Store, key string) (string, objectstore.Version) {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatalf("read %q: %v", key, err)
	}
	if o.Size != int64(len(b)) {
		t.Errorf("Get(%q).Size = %d, body has %d bytes", key, o.Size, len(b))
	}
	return string(b), o.Version
}

func wantErr(t *testing.T, op string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: got error %v, want %v", op, err, want)
	}
}

func testCreateOnly(t *testing.T, s Store) {
	t.Helper()
	mustPut(t, s, "k", "first", objectstore.CreateOnly())
	_, err := put(t, s, "k", "second", objectstore.CreateOnly())
	wantErr(t, "CreateOnly on an existing key", err, objectstore.ErrPreconditionFailed)
	if body, _ := get(t, s, "k"); body != "first" {
		t.Errorf("body = %q after a failed CreateOnly, want %q", body, "first")
	}
}

func testIfMatch(t *testing.T, s Store) {
	t.Helper()
	v1 := mustPut(t, s, "k", "one", objectstore.CreateOnly())
	v2 := mustPut(t, s, "k", "two", objectstore.IfMatch(v1))
	if v2 == v1 {
		t.Errorf("version didn't change when the content changed: %q", v1)
	}
	_, err := put(t, s, "k", "three", objectstore.IfMatch(v1))
	wantErr(t, "IfMatch with a stale version", err, objectstore.ErrPreconditionFailed)
	if body, _ := get(t, s, "k"); body != "two" {
		t.Errorf("body = %q after a failed IfMatch, want %q", body, "two")
	}
	_, err = put(t, s, "missing", "x", objectstore.IfMatch(v2))
	wantErr(t, "IfMatch on a missing key", err, objectstore.ErrPreconditionFailed)
	if o, err := s.Get(t.Context(), "missing", ""); !errors.Is(err, objectstore.ErrNotFound) {
		if err == nil {
			_ = o.Body.Close()
		}
		t.Errorf("Get after a failed IfMatch on a missing key: got error %v, want %v", err, objectstore.ErrNotFound)
	}
}

func testInvalidCondition(t *testing.T, s Store) {
	t.Helper()
	_, err := put(t, s, "k", "x", objectstore.Condition{})
	wantErr(t, "Put with the zero condition", err, objectstore.ErrInvalidCondition)
	_, err = put(t, s, "k", "x", objectstore.IfMatch(""))
	wantErr(t, "Put with an empty IfMatch version", err, objectstore.ErrInvalidCondition)
	_, err = s.Get(t.Context(), "k", "")
	wantErr(t, "Get after invalid puts", err, objectstore.ErrNotFound)
}

func testReadAfterWrite(t *testing.T, s Store) {
	t.Helper()
	v1 := mustPut(t, s, "k", "one", objectstore.CreateOnly())
	if body, v := get(t, s, "k"); body != "one" || v != v1 {
		t.Errorf("Get = %q, %q; want %q, %q", body, v, "one", v1)
	}
	v2 := mustPut(t, s, "k", "two", objectstore.IfMatch(v1))
	if body, v := get(t, s, "k"); body != "two" || v != v2 {
		t.Errorf("Get after overwrite = %q, %q; want %q, %q", body, v, "two", v2)
	}
}

func testConditionalGet(t *testing.T, s Store) {
	t.Helper()
	v1 := mustPut(t, s, "k", "one", objectstore.CreateOnly())
	_, err := s.Get(t.Context(), "k", v1)
	wantErr(t, "Get with the current version", err, objectstore.ErrNotModified)

	// The bodies differ in length, so a stale Size shows.
	v2 := mustPut(t, s, "k", "second", objectstore.IfMatch(v1))
	o, err := s.Get(t.Context(), "k", v1)
	if err != nil {
		t.Fatalf("Get with a stale version: %v", err)
	}
	b, err := io.ReadAll(o.Body)
	_ = o.Body.Close()
	if err != nil {
		t.Fatalf("read after Get with a stale version: %v", err)
	}
	if string(b) != "second" || o.Version != v2 || o.Size != int64(len("second")) {
		t.Errorf("Get with a stale version = %q size %d version %q, want %q size %d version %q", b, o.Size, o.Version, "second", len("second"), v2)
	}

	_, err = s.Get(t.Context(), "missing", "")
	wantErr(t, "Get on a missing key", err, objectstore.ErrNotFound)
	_, err = s.Get(t.Context(), "missing", v1)
	wantErr(t, "conditional Get on a missing key", err, objectstore.ErrNotFound)
}

// race runs writers concurrent puts of distinct bodies and checks that exactly
// one wins and the rest fail their precondition.
func race(t *testing.T, s Store, key string, cond objectstore.Condition) {
	t.Helper()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		winner []string
	)
	errs := make(chan error, writers)
	for i := range writers {
		wg.Go(func() {
			body := fmt.Sprintf("writer-%d", i)
			_, err := put(t, s, key, body, cond)
			if err == nil {
				mu.Lock()
				winner = append(winner, body)
				mu.Unlock()
				return
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	if len(winner) != 1 {
		t.Fatalf("%d of %d writers won, want 1", len(winner), writers)
	}
	for err := range errs {
		wantErr(t, "losing writer", err, objectstore.ErrPreconditionFailed)
	}
	if body, _ := get(t, s, key); body != winner[0] {
		t.Errorf("body = %q, want the winner's %q", body, winner[0])
	}
}

func testConcurrentIfMatch(t *testing.T, s Store) {
	t.Helper()
	v := mustPut(t, s, "k", "start", objectstore.CreateOnly())
	race(t, s, "k", objectstore.IfMatch(v))
}

func testConcurrentCreateOnly(t *testing.T, s Store) {
	t.Helper()
	race(t, s, "k", objectstore.CreateOnly())
}
