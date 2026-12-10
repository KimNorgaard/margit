package objectstoretest

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

// longKey is objectstore.MaxKeyLen bytes in 100-byte segments, so stores that
// map keys to file paths stay under common file name limits.
func longKey() string {
	var b strings.Builder
	for b.Len()+100 <= objectstore.MaxKeyLen {
		b.WriteString(strings.Repeat("k", 99) + "/")
	}
	b.WriteString(strings.Repeat("k", objectstore.MaxKeyLen-b.Len()))
	return b.String()
}

func testKeys(t *testing.T, s Store) {
	t.Helper()
	k := longKey()
	mustPut(t, s, k, "x", objectstore.CreateOnly())
	if body, _ := get(t, s, k); body != "x" {
		t.Errorf("%d-byte key read back %q", len(k), body)
	}
	for _, bad := range []string{"", k + "k", "bad-\xff-utf8"} {
		_, err := put(t, s, bad, "x", objectstore.CreateOnly())
		wantErr(t, fmt.Sprintf("Put with a %d-byte invalid key", len(bad)), err, objectstore.ErrInvalidKey)
		_, err = s.Get(t.Context(), bad, "")
		wantErr(t, fmt.Sprintf("Get with a %d-byte invalid key", len(bad)), err, objectstore.ErrInvalidKey)
		err = s.Delete(t.Context(), bad)
		wantErr(t, fmt.Sprintf("Delete with a %d-byte invalid key", len(bad)), err, objectstore.ErrInvalidKey)
	}
}

// testConcurrentReaders reads and lists while one writer keeps replacing the
// object, so -race sees reads and writes overlap and torn reads show up. The
// writer starts only when every reader is running, and every reader reads at
// least once. Half the readers only Get and half only List, because a List
// that takes a lock would order a reader's Get before the next write and hide
// a race in Get.
func testConcurrentReaders(t *testing.T, s Store) {
	t.Helper()
	const updates, readers = 50, 4
	v := mustPut(t, s, "k", "w-0", objectstore.CreateOnly())
	done := make(chan struct{})
	var ready, wg sync.WaitGroup
	var reads atomic.Int64
	ready.Add(readers)
	for i := range readers {
		read := readGet
		if i%2 == 1 {
			read = readList
		}
		wg.Go(func() {
			ready.Done()
			for {
				read(t, s)
				reads.Add(1)
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	wg.Go(func() {
		defer close(done)
		ready.Wait()
		for i := 1; i <= updates; i++ {
			var err error
			if v, err = put(t, s, "k", fmt.Sprintf("w-%d", i), objectstore.IfMatch(v)); err != nil {
				t.Errorf("update %d: %v", i, err)
				return
			}
			// On one CPU the writer would otherwise finish before any reader runs.
			runtime.Gosched()
		}
	})
	wg.Wait()
	if reads.Load() < readers {
		t.Errorf("%d reads, want at least %d", reads.Load(), readers)
	}
	if body, _ := get(t, s, "k"); body != fmt.Sprintf("w-%d", updates) {
		t.Errorf("final body = %q, want w-%d", body, updates)
	}
}

// readGet and readList run from reader goroutines, so they report with
// Errorf only.
func readGet(t *testing.T, s Store) {
	t.Helper()
	o, err := s.Get(t.Context(), "k", "")
	if err != nil {
		t.Errorf("Get during writes: %v", err)
		return
	}
	b, err := io.ReadAll(o.Body)
	_ = o.Body.Close()
	if err != nil || !strings.HasPrefix(string(b), "w-") || int64(len(b)) != o.Size {
		t.Errorf("Get during writes returned %q (size %d), err %v", b, o.Size, err)
	}
}

func readList(t *testing.T, s Store) {
	t.Helper()
	n := 0
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Errorf("List during writes: %v", err)
			return
		}
		if e.Key != "k" {
			t.Errorf("List during writes returned %q", e.Key)
		}
		n++
	}
	if n != 1 {
		t.Errorf("List during writes returned %d entries, want 1", n)
	}
}

func testListEarlyStop(t *testing.T, s Store) {
	t.Helper()
	for _, k := range []string{"a", "b", "c"} {
		mustPut(t, s, k, k, objectstore.CreateOnly())
	}
	n := 0
	for _, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
		break
	}
	if n != 1 {
		t.Errorf("List yielded %d entries after break, want 1", n)
	}
}

func testListVersions(t *testing.T, s Store) {
	t.Helper()
	entry := func() objectstore.Entry {
		t.Helper()
		for e, err := range s.List(t.Context(), "k", "") {
			if err != nil {
				t.Fatal(err)
			}
			return e
		}
		t.Fatal("List returned nothing")
		return objectstore.Entry{}
	}
	v1 := mustPut(t, s, "k", "one", objectstore.CreateOnly())
	e1 := entry()
	if e1.Version != v1 {
		t.Errorf("List version = %q, Put returned %q", e1.Version, v1)
	}
	v2 := mustPut(t, s, "k", "two", objectstore.IfMatch(v1))
	e2 := entry()
	if e2.Version != v2 {
		t.Errorf("List version after overwrite = %q, Put returned %q", e2.Version, v2)
	}
	if e2.LastModified.Before(e1.LastModified) {
		t.Errorf("LastModified went back on overwrite: %v, then %v", e1.LastModified, e2.LastModified)
	}
}

func testLongBody(t *testing.T, s Store) {
	t.Helper()
	_, err := s.Put(t.Context(), "k", bytes.NewReader([]byte("abcdef")), 3, objectstore.CreateOnly())
	wantErr(t, "Put with a body longer than size", err, objectstore.ErrUnknownOutcome)
	_, err = s.Get(t.Context(), "k", "")
	wantErr(t, "Get after a long body", err, objectstore.ErrNotFound)
}
