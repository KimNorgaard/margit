package wal_test

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var errCrashed = fmt.Errorf("%w: writer crashed", objectstore.ErrUnknownOutcome)

// crashStore stops a writer at its nth Put. With applied set, that Put reaches
// the store and only its reply is lost. Every call after the crash fails, as
// it would for a process that is gone.
type crashStore struct {
	*fake.Store
	n       int
	applied bool
	// cancel, when set, ends the push at its first read after the crash, which
	// it would otherwise retry until its deadline.
	cancel context.CancelFunc

	mu      sync.Mutex
	puts    int
	crashed bool
	// key is the key of the crashing Put.
	key string
	// landed reports that the crashing Put reached the store.
	landed bool
}

func (c *crashStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	c.mu.Lock()
	c.puts++
	crash := c.crashed || c.puts == c.n
	first := !c.crashed && crash
	c.crashed = crash
	if first {
		c.key = key
	}
	c.mu.Unlock()
	if !crash {
		return c.Store.Put(ctx, key, body, size, cond)
	}
	if first && c.applied {
		if _, err := c.Store.Put(ctx, key, body, size, cond); err != nil {
			return "", err
		}
		c.mu.Lock()
		c.landed = true
		c.mu.Unlock()
	}
	return "", errCrashed
}

func (c *crashStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	c.mu.Lock()
	crashed := c.crashed
	c.mu.Unlock()
	if crashed {
		if c.cancel != nil {
			c.cancel()
		}
		return nil, errCrashed
	}
	return c.Store.Get(ctx, key, v)
}

// checkCrash checks that err comes from the crash, that it hit the Put of
// step, which was the writer's last, and that the Put landed only if applied.
func (c *crashStore) checkCrash(t *testing.T, step string, err error) {
	t.Helper()
	part := map[string]string{"pack data": ".pack", "pack index": ".idx", "entry": "/wal/", "manifest": "/manifest"}[step]
	c.mu.Lock()
	defer c.mu.Unlock()
	if !errors.Is(err, errCrashed) || !strings.Contains(c.key, part) || c.puts != c.n || c.landed != c.applied {
		t.Fatalf("Push: %v, crashed at %q with landed=%v after %d Puts, want a crash at the %s with landed=%v after %d", err, c.key, c.landed, c.puts, step, c.applied, c.n)
	}
}

// committed returns the entries of m, with those on the checkpoint chain, and
// checks that they have every seq from 1 to m's once, in order.
func committed(t *testing.T, s objectstore.Getter, m *margitv1.Manifest) []*margitv1.Entry {
	t.Helper()
	refs := m.GetEntries()
	for ref := m.GetCheckpoint(); ref != nil; {
		c, err := checkpoint.Read(t.Context(), s, repo, ref)
		if err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
		refs = append(slices.Clone(c.GetEntries()), refs...)
		ref = c.GetPrevious()
	}
	if uint64(len(refs)) != m.GetSeq() {
		t.Fatalf("the log has %d entries at seq %d", len(refs), m.GetSeq())
	}
	v := signingtest.Verifier(t, fake.New(time.Now))
	entries := make([]*margitv1.Entry, 0, len(refs))
	for i, ref := range refs {
		_, e, err := wal.Read(t.Context(), s, v, repo, ref)
		if err != nil {
			t.Fatalf("entry: %v", err)
		}
		if seq := uint64(i) + 1; e.GetSeq() != seq {
			t.Fatalf("entry %s has seq %d, want %d", ref.GetKey(), e.GetSeq(), seq)
		}
		entries = append(entries, e)
	}
	return entries
}

// verify checks that the manifest names only objects that exist and match
// their descriptors, that its entries, with those on the checkpoint chain,
// have every seq from 1 to the manifest's, that their pushes to main chain and
// end where main points, and that the packs are exactly those the entries add.
// It returns where refs/heads/main points.
func verify(t *testing.T, s objectstore.Getter) string {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	m := snap.Manifest
	main := ""
	var packs []string
	for _, e := range committed(t, s, m) {
		for _, u := range e.GetPush().GetUpdates() {
			if string(u.GetRef()) != "refs/heads/main" {
				continue
			}
			if main != "" && u.GetOldOid() != main {
				t.Fatalf("entry %d moves main from %s, but the entry before left it at %s", e.GetSeq(), u.GetOldOid(), main)
			}
			main = u.GetNewOid()
		}
		if p := e.GetPush().GetPack(); p != nil {
			packs = append(packs, p.GetData().GetKey())
		}
	}
	if got := refOf(m); main != "" && got != main {
		t.Fatalf("main is at %s, but the entries leave it at %s", got, main)
	}
	listed := make([]string, 0, len(m.GetPacks()))
	for _, p := range m.GetPacks() {
		listed = append(listed, p.GetData().GetKey())
	}
	if !slices.Equal(listed, packs) {
		t.Fatalf("manifest lists packs %v, entries add %v", listed, packs)
	}
	for _, p := range m.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			o, err := s.Get(t.Context(), ref.GetKey(), "")
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			b, err := io.ReadAll(o.Body)
			_ = o.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if sum := sha512.Sum384(b); uint64(len(b)) != ref.GetSize() || string(sum[:]) != string(ref.GetSha384()) {
				t.Fatalf("pack object %s doesn't match its descriptor", ref.GetKey())
			}
		}
	}
	return mainAt(t, s)
}

// TestCrash stops Push at each Put: pack data, pack index, entry and manifest.
// Afterwards the bucket must show the push applied whole or not at all, and a
// new writer must be able to push on top.
func TestCrash(t *testing.T) {
	steps := []string{"pack data", "pack index", "entry", "manifest"}
	for i, step := range steps {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s applied=%v", step, applied), func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				cs := &crashStore{Store: s, n: i + 1, applied: applied}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cs.cancel = cancel
				_, err := wal.NewWriter(cs, guard(t, cs), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB),
					fakePack(""), nil)

				casSent := step == "manifest"
				if err == nil || errors.Is(err, wal.ErrUnknownOutcome) != casSent {
					t.Fatalf("Push: %v, want ErrUnknownOutcome only after the CAS was sent", err)
				}
				cs.checkCrash(t, step, err)

				want := oidA
				if casSent && applied {
					want = oidB
				}
				if got := verify(t, s); got != want {
					t.Fatalf("after the crash main is at %s, want %s", got, want)
				}

				after, err := manifest.Read(t.Context(), s, repo)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, after, move(want, oidC), nil, nil); err != nil {
					t.Fatalf("push after the crash: %v", err)
				}
				if got := verify(t, s); got != oidC {
					t.Fatalf("after recovery main is at %s, want %s", got, oidC)
				}
			})
		}
	}
}

// TestCrashConcurrent stops one of several concurrent writers at each Put of
// its second push. The history must stay linearizable, with the crashed push
// applied whole or not at all, and a new writer must be able to push on top.
func TestCrashConcurrent(t *testing.T) {
	const putsPerPush = 4
	steps := []string{"pack data", "pack index", "entry", "manifest"}
	for i, step := range steps {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s applied=%v", step, applied), func(t *testing.T) {
				// A manifest CAS can lose the race to another writer, and then it
				// doesn't land. Run until the crashing Put lands when it should.
				var s *fake.Store
				var crashed *crashStore
				var counts map[string]int
				for range 50 {
					s = fake.New(nil)
					setup(t, s)
					crashed = &crashStore{Store: s, n: putsPerPush + i + 1, applied: applied}
					counts = runWriters(t, s, 4, 5, false, func(c int, s writerStore) writerStore {
						if c == 0 {
							return crashed
						}
						return s
					})
					if !crashed.crashed {
						t.Fatal("writer 0 never reached the crash point")
					}
					if crashed.landed == applied {
						break
					}
				}
				if crashed.landed != applied {
					t.Fatalf("the crashing Put landed=%v in every run, want %v", crashed.landed, applied)
				}
				want := map[bool]string{false: resFailed, true: resUnknown}[step == "manifest"]
				if counts[want] != 1 || counts[resFailed]+counts[resUnknown] != 1 {
					t.Fatalf("results %v, want one %s push", counts, want)
				}
				if counts[resConflict] == 0 {
					t.Fatalf("results %v, want conflicts, so the writers overlapped", counts)
				}

				after, err := manifest.Read(t.Context(), s, repo)
				if err != nil {
					t.Fatal(err)
				}
				cur := refOf(after.Manifest)
				if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, after, move(cur, oidC), nil, nil); err != nil {
					t.Fatalf("push after the crash: %v", err)
				}
				if got := verify(t, s); got != oidC {
					t.Fatalf("after recovery main is at %s, want %s", got, oidC)
				}
			})
		}
	}
}
