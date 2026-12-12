package wal_test

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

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

	mu      sync.Mutex
	puts    int
	crashed bool
}

func (c *crashStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	c.mu.Lock()
	c.puts++
	crash := c.crashed || c.puts == c.n
	first := !c.crashed && crash
	c.crashed = crash
	c.mu.Unlock()
	if !crash {
		return c.Store.Put(ctx, key, body, size, cond)
	}
	if first && c.applied {
		if _, err := c.Store.Put(ctx, key, body, size, cond); err != nil {
			return "", err
		}
	}
	return "", errCrashed
}

func (c *crashStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	c.mu.Lock()
	crashed := c.crashed
	c.mu.Unlock()
	if crashed {
		return nil, errCrashed
	}
	return c.Store.Get(ctx, key, v)
}

// verify checks that the manifest names only objects that exist and match
// their descriptors, and returns where refs/heads/main points.
func verify(t *testing.T, s objectstore.Getter) string {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	for _, ref := range snap.Manifest.GetEntries() {
		if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref); err != nil {
			t.Fatalf("entry: %v", err)
		}
	}
	for _, p := range snap.Manifest.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			o, err := s.Get(t.Context(), ref.GetKey(), "")
			if err != nil {
				t.Fatalf("pack: %v", err)
			}
			b, err := io.ReadAll(o.Body)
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

				ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				defer cancel()
				_, err := wal.NewWriter(cs, signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB),
					&wal.Pack{Data: strings.NewReader("pack data"), Index: strings.NewReader("pack index")})

				casSent := step == "manifest"
				if err == nil || errors.Is(err, wal.ErrUnknownOutcome) != casSent {
					t.Fatalf("Push: %v, want ErrUnknownOutcome only after the CAS was sent", err)
				}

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
				if _, err := wal.NewWriter(s, signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, after, move(want, oidC), nil); err != nil {
					t.Fatalf("push after the crash: %v", err)
				}
				if got := verify(t, s); got != oidC {
					t.Fatalf("after recovery main is at %s, want %s", got, oidC)
				}
			})
		}
	}
}
