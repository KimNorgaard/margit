package wal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const reviewRepo = "01JF0000000000000000000000"

// slowStore holds each Put for the delay of its key, or for two seconds. It
// counts the Puts and lists the keys of those that succeeded, in order.
type slowStore struct {
	*fake.Store
	delay map[string]time.Duration

	mu           sync.Mutex
	active, peak int
	puts         map[string]int
	stored       []string
}

func (s *slowStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.mu.Lock()
	s.active++
	s.peak = max(s.peak, s.active)
	s.puts[key]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()

	d, ok := s.delay[key]
	if !ok {
		d = 2 * time.Second
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if err == nil {
		s.mu.Lock()
		s.stored = append(s.stored, key)
		s.mu.Unlock()
	}
	return v, err
}

// newReviewUpload returns 100 nodes and a store that takes the first of them
// after one second.
func newReviewUpload() (*slowStore, *Writer, []reviewindex.NewNode) {
	nodes := make([]reviewindex.NewNode, 100)
	for i := range nodes {
		nodes[i] = reviewindex.NewNode{
			Ref:   &margitv1.ObjectRef{Key: "repos/" + reviewRepo + "/review/" + ulid.New(time.Now())},
			Bytes: []byte{byte(i)},
		}
	}
	s := &slowStore{
		Store: fake.New(time.Now),
		delay: map[string]time.Duration{nodes[0].Ref.GetKey(): time.Second},
		puts:  map[string]int{},
	}
	return s, NewWriter(s, NewGuard(s, nil), nil, time.Now), nodes
}

func readObject(t *testing.T, s objectstore.Getter, key string) []byte {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestUploadReviewNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, nodes := newReviewUpload()
		if err := w.uploadReviewNodes(t.Context(), nodes); err != nil {
			t.Fatal(err)
		}
		if len(s.puts) != len(nodes) || s.peak != 32 || s.active != 0 {
			t.Errorf("%d nodes sent with a peak of %d and %d left, want 100, 32 and 0", len(s.puts), s.peak, s.active)
		}
		for i, n := range nodes {
			if got := readObject(t, s, n.Ref.GetKey()); !bytes.Equal(got, n.Bytes) {
				t.Errorf("node %d holds %x, want %x", i, got, n.Bytes)
			}
		}
	})
}

// The first node fails while 31 others are in progress. Nothing else may start,
// and nothing may be sent again, even if the failed node landed.
func TestUploadReviewNodesFailure(t *testing.T) {
	errStore := errors.New("store refused")
	for name, tc := range map[string]struct {
		fault  *fake.Fault // nil for a key that is taken
		want   error
		stored []byte // what the key holds afterwards, nil for nothing
	}{
		"key taken":     {nil, objectstore.ErrPreconditionFailed, []byte("other")},
		"not sent":      {new(fake.Fail(errStore)), errStore, nil},
		"unknown":       {new(fake.Fail(objectstore.ErrUnknownOutcome)), objectstore.ErrUnknownOutcome, nil},
		"reply is lost": {new(fake.FailAfter(objectstore.ErrUnknownOutcome)), objectstore.ErrUnknownOutcome, []byte{0}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, nodes := newReviewUpload()
				key := nodes[0].Ref.GetKey()
				if tc.fault != nil {
					s.Add(fake.Rule{Op: fake.OpPut, Key: key, Fault: *tc.fault})
				} else if _, err := s.Store.Put(t.Context(), key, bytes.NewReader(tc.stored), int64(len(tc.stored)), objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}

				if err := w.uploadReviewNodes(t.Context(), nodes); !errors.Is(err, tc.want) {
					t.Errorf("got %v, want %v", err, tc.want)
				}
				if len(s.puts) != 32 || s.puts[key] != 1 || s.active != 0 {
					t.Errorf("%d nodes sent, the failed one %d times, and %d left, want 32, 1 and 0", len(s.puts), s.puts[key], s.active)
				}
				if tc.stored == nil {
					if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrNotFound) {
						t.Errorf("failed node: %v, want ErrNotFound", err)
					}
				} else if got := readObject(t, s, key); !bytes.Equal(got, tc.stored) {
					t.Errorf("failed node holds %x, want %x", got, tc.stored)
				}
			})
		})
	}
}

// A hung request ends after requestTimeout, also when ctx has no deadline.
func TestUploadReviewNodesTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, nodes := newReviewUpload()
		s.delay[nodes[0].Ref.GetKey()] = time.Hour
		start := time.Now()
		err := w.uploadReviewNodes(t.Context(), nodes[:1])
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != requestTimeout {
			t.Errorf("got %v after %v, want a timeout after %v", err, time.Since(start), requestTimeout)
		}
	})
}

func TestUploadReviewNodesCanceled(t *testing.T) {
	for name, tc := range map[string]struct {
		after time.Duration
		want  int
	}{
		"before":   {0, 0},
		"half way": {500 * time.Millisecond, 32},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, nodes := newReviewUpload()
				ctx, cancel := context.WithTimeout(t.Context(), tc.after)
				defer cancel()
				if err := w.uploadReviewNodes(ctx, nodes); !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v, want context.DeadlineExceeded", err)
				}
				if len(s.puts) != tc.want || s.active != 0 {
					t.Errorf("%d nodes sent and %d left, want %d and 0", len(s.puts), s.active, tc.want)
				}
			})
		})
	}
}

// publishNodes commits an entry with 100 nodes on a new manifest. The entry
// takes one second and the manifest none, so either would land among the nodes
// if it didn't wait for them.
func publishNodes(t *testing.T, faults ...fake.Rule) (s *slowStore, nodes []reviewindex.NewNode, entryKey string, firstCAS time.Time, err error) {
	t.Helper()
	s, w, nodes := newReviewUpload()
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: writerToken(), Seq: 1, DefaultBranch: []byte("refs/heads/main")}
	b, err := manifest.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	next, err := nextManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	entryKey = entryPrefix(reviewRepo, 2) + ulid.New(time.Now())
	s.delay[entryKey], s.delay[manifest.Key(reviewRepo)] = time.Second, 0
	for _, r := range faults {
		s.Add(r)
	}

	snap := manifest.Snapshot{Manifest: m, Version: v}
	got, err := w.publish(t.Context(), reviewRepo, snap, next, entryKey, []byte("entry"), nodes, time.Now(), &firstCAS, true)
	stored, rerr := manifest.Read(t.Context(), s, reviewRepo)
	if rerr != nil {
		t.Fatal(rerr)
	}
	want := snap
	if err == nil {
		want = got
		if es := stored.Manifest.GetEntries(); len(es) != 1 || es[0].GetKey() != entryKey {
			t.Errorf("manifest lists entries %v, want only %s", es, entryKey)
		}
	}
	if stored.Version != want.Version {
		t.Errorf("manifest has version %s, want %s", stored.Version, want.Version)
	}
	return s, nodes, entryKey, firstCAS, err
}

func TestPublishNodesOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, nodes, entryKey, _, err := publishNodes(t)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.stored) != len(nodes)+2 {
			t.Fatalf("%d objects stored, want %d nodes, the entry and the manifest", len(s.stored), len(nodes))
		}
		for _, n := range nodes {
			if !slices.Contains(s.stored[:len(nodes)], n.Ref.GetKey()) {
				t.Errorf("node %s wasn't stored before the entry", n.Ref.GetKey())
			}
		}
		if got, want := s.stored[len(nodes):], []string{entryKey, manifest.Key(reviewRepo)}; !slices.Equal(got, want) {
			t.Errorf("stored %q after the nodes, want %q", got, want)
		}
	})
}

// A failed upload stops the commit before the next step, also when the object
// landed. It is a definite failure and no conflict, so Push doesn't retry it.
func TestPublishNodesUploadFails(t *testing.T) {
	for name, tc := range map[string]struct {
		key     string
		sent    int // nodes and entry
		entries int
	}{
		"node":  {"repos/*/review/*", 32, 0},
		"entry": {"repos/*/wal/*", 101, 1},
	} {
		for fault, f := range map[string]fake.Fault{
			"key taken":     fake.Fail(objectstore.ErrPreconditionFailed),
			"unknown":       fake.Fail(objectstore.ErrUnknownOutcome),
			"reply is lost": fake.FailAfter(objectstore.ErrUnknownOutcome),
		} {
			t.Run(name+" "+fault, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, _, entryKey, firstCAS, err := publishNodes(t, fake.Rule{Op: fake.OpPut, Key: tc.key, Times: 1, Fault: f})
					if err == nil || errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrConflict) {
						t.Errorf("got %v, want a definite error", err)
					}
					if len(s.puts) != tc.sent || s.puts[entryKey] != tc.entries {
						t.Errorf("%d objects sent and the entry %d times, want %d and %d", len(s.puts), s.puts[entryKey], tc.sent, tc.entries)
					}
					if n := s.puts[manifest.Key(reviewRepo)]; n != 0 || !firstCAS.IsZero() {
						t.Errorf("%d manifest CASes sent, the first at %v, want none", n, firstCAS)
					}
				})
			})
		}
	}
}
