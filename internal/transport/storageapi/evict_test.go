package storageapi_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
)

// With a budget of one byte, every read that releases the repository evicts
// it, so reads race eviction, new manifests and writes to the cache.
func TestEvictionRace(t *testing.T) {
	b := newBrowseEnv(t)
	c := cache.New(t.TempDir(), b.s, wal.NewGuard(b.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{MaxBytes: 1})
	srv := httptest.NewServer(storageapi.New(storageapi.Config{
		Store: b.s, Guard: wal.NewGuard(b.s, signingtest.Verifier(t, fake.New(time.Now))), Names: names.NewCache(b.s), Cache: c, Git: gitexectest.Runner(), WAL: b.w, Audit: audit.NewWriter(b.s, signingtest.Signer(), time.Now),
		Authn: principals, Authz: builtin.New(), Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 16),
	}))
	t.Cleanup(srv.Close)

	var done atomic.Bool
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for _, path := range []string{"/tree", "/tree/docs", "/blob/README.md"} {
		wg.Go(func() {
			for !done.Load() {
				req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/-/api/v1/repos/acme/app"+path, nil)
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Authorization", "Bearer appreader")
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					errs <- err
					return
				}
				body, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if err != nil || res.StatusCode != http.StatusOK {
					errs <- fmt.Errorf("%s: status %d, %w: %s", path, res.StatusCode, err, body)
					return
				}
			}
		})
	}

	head := b.main
	for i := range 5 {
		blob := b.src.blob(fmt.Sprint(i))
		tree := b.src.tree(
			"100644 blob "+b.readme+"\tREADME.md",
			"040000 tree "+b.docs+"\tdocs",
			"100644 blob "+blob+"\tn",
		)
		head = b.src.commit(tree, head)
		b.src.push("refs/heads/main", head)

		// What receive-pack writes, under the exclusive lock.
		err := c.Write(t.Context(), b.src.id, func(gitDir string, _ manifest.Snapshot) error {
			return os.WriteFile(filepath.Join(gitDir, "objects", "pack", "pushed"), []byte("x"), 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	done.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
