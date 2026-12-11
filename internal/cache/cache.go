// Package cache keeps a bare git repository per repository on the pod's disk,
// reconciled from the manifest. See docs/adr/0016-local-cache.md.
package cache

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrRepoID means the repository ID isn't a ULID, so it can't name a
	// directory.
	ErrRepoID = errors.New("cache: repository ID isn't a ULID")

	// ErrPackKey means the manifest names a pack outside the repository's
	// packs/ prefix, or one whose data and index keys don't match.
	ErrPackKey = errors.New("cache: invalid pack key")

	// ErrCorrupt means a downloaded pack file doesn't match the size or hash
	// the manifest records.
	ErrCorrupt = errors.New("cache: pack file doesn't match the manifest")
)

const config = `[core]
	repositoryformatversion = 0
	bare = true
[gc]
	auto = 0
[maintenance]
	auto = false
`

// Cache holds the repositories under one directory.
type Cache struct {
	dir string
	g   objectstore.Getter

	mu    sync.Mutex
	repos map[string]*repo
}

type repo struct {
	sync.RWMutex

	// snap is the snapshot the files on disk match, or nil.
	snap *manifest.Snapshot
}

// New returns a cache that keeps repositories under dir and reads the bucket
// through g.
func New(dir string, g objectstore.Getter) *Cache {
	return &Cache{dir: dir, g: g, repos: map[string]*repo{}}
}

// Read runs fn under the repository's shared lock, once the files match a
// manifest at least as new as the one current when Read was called.
func (c *Cache) Read(ctx context.Context, repoID string, fn func(gitDir string, snap manifest.Snapshot) error) error {
	r, err := c.repo(repoID)
	if err != nil {
		return err
	}
	target, err := manifest.Read(ctx, c.g, repoID)
	if err != nil {
		return err
	}
	for {
		if ok, err := r.readIfCurrent(target, c.gitDir(repoID), fn); ok {
			return err
		}
		r.Lock()
		target, err = c.reconcile(ctx, repoID, r)
		r.Unlock()
		if err != nil {
			return err
		}
	}
}

// readIfCurrent runs fn and returns true when the files match target or a
// newer manifest.
func (r *repo) readIfCurrent(target manifest.Snapshot, gitDir string, fn func(string, manifest.Snapshot) error) (bool, error) {
	r.RLock()
	defer r.RUnlock()
	s := r.snap
	if s == nil || (s.Version != target.Version && s.Manifest.GetSeq() <= target.Manifest.GetSeq()) {
		return false, nil
	}
	return true, fn(gitDir, *s)
}

// Write reconciles the repository and runs fn under its exclusive lock. fn
// must not return before every git process it started has exited.
func (c *Cache) Write(ctx context.Context, repoID string, fn func(gitDir string, snap manifest.Snapshot) error) error {
	r, err := c.repo(repoID)
	if err != nil {
		return err
	}
	r.Lock()
	defer r.Unlock()
	snap, err := c.reconcile(ctx, repoID, r)
	if err != nil {
		return err
	}

	// receive-pack may have changed the files.
	defer func() { r.snap = nil }()
	return fn(c.gitDir(repoID), snap)
}

func (c *Cache) repo(id string) (*repo, error) {
	if !ulid.Valid(id) {
		return nil, fmt.Errorf("%w: %q", ErrRepoID, id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.repos[id]
	if !ok {
		r = &repo{}
		c.repos[id] = r
	}
	return r, nil
}

func (c *Cache) gitDir(id string) string {
	return filepath.Join(c.dir, id+".git")
}

// reconcile makes the files match the current manifest. The caller holds r
// exclusive.
func (c *Cache) reconcile(ctx context.Context, id string, r *repo) (manifest.Snapshot, error) {
	snap, err := manifest.Read(ctx, c.g, id)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	if r.snap != nil && r.snap.Version == snap.Version {
		return *r.snap, nil
	}

	// A failure below leaves the files matching no snapshot.
	r.snap = nil
	packs, err := packNames(id, snap.Manifest)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	dir := c.gitDir(id)
	packDir := filepath.Join(dir, "objects", "pack")
	for _, d := range []string{packDir, filepath.Join(dir, "refs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return manifest.Snapshot{}, fmt.Errorf("cache: %w", err)
		}
	}
	for name, p := range packs {
		if err := c.downloadPack(ctx, packDir, name, p); err != nil {
			return manifest.Snapshot{}, err
		}
	}
	if err := prune(dir, packs); err != nil {
		return manifest.Snapshot{}, err
	}

	var refs bytes.Buffer
	refs.WriteString("# pack-refs with: sorted \n")
	for _, ref := range snap.Manifest.GetRefs() {
		fmt.Fprintf(&refs, "%s %s\n", ref.GetOid(), ref.GetName())
	}
	for name, data := range map[string][]byte{
		"config":      []byte(config),
		"packed-refs": refs.Bytes(),
		"HEAD":        fmt.Appendf(nil, "ref: %s\n", snap.Manifest.GetDefaultBranch()),
	} {
		if err := writeFile(filepath.Join(dir, name), bytes.NewReader(data), nil); err != nil {
			return manifest.Snapshot{}, err
		}
	}
	r.snap = &snap
	return snap, nil
}

// packNames maps each pack's local name, pack-<ulid>, to the pack. A key
// outside repos/<id>/packs/ would let the manifest pick a file name.
func packNames(id string, m *margitv1.Manifest) (map[string]*margitv1.Pack, error) {
	prefix := "repos/" + id + "/packs/"
	out := make(map[string]*margitv1.Pack, len(m.GetPacks()))
	for _, p := range m.GetPacks() {
		data, index := p.GetData().GetKey(), p.GetIndex().GetKey()
		u, ok := strings.CutSuffix(strings.TrimPrefix(data, prefix), ".pack")
		if !ok || !ulid.Valid(u) || data != prefix+u+".pack" || index != prefix+u+".idx" {
			return nil, fmt.Errorf("%w: %q and %q", ErrPackKey, data, index)
		}
		out["pack-"+u] = p
	}
	return out, nil
}

// downloadPack downloads a pack unless both its files are on disk. The index
// lands last, because git ignores a pack without one.
func (c *Cache) downloadPack(ctx context.Context, packDir, name string, p *margitv1.Pack) error {
	pack, idx := filepath.Join(packDir, name+".pack"), filepath.Join(packDir, name+".idx")
	if exists(pack) && exists(idx) {
		return nil
	}
	if err := c.download(ctx, p.GetData(), pack); err != nil {
		return err
	}
	return c.download(ctx, p.GetIndex(), idx)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (c *Cache) download(ctx context.Context, ref *margitv1.ObjectRef, dst string) error {
	o, err := c.g.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return fmt.Errorf("cache: download %s: %w", ref.GetKey(), err)
	}
	defer func() { _ = o.Body.Close() }()
	// One byte past the size shows a body that is too long.
	return writeFile(dst, io.LimitReader(o.Body, int64(ref.GetSize())+1), ref) //nolint:gosec // sizes come from a decoded manifest and fit in int64
}

// writeFile writes src to a temporary file next to dst and renames it into
// place, so dst never holds a partial file. When want isn't nil, the content
// must match its size and SHA-384.
func writeFile(dst string, src io.Reader, want *margitv1.ObjectRef) error {
	f, err := os.CreateTemp(filepath.Dir(dst), "tmp-")
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	h := sha512.New384()
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("cache: write %s: %w", dst, err)
	}
	if want != nil && (uint64(n) != want.GetSize() || !bytes.Equal(h.Sum(nil), want.GetSha384())) { //nolint:gosec // n from io.Copy is never negative
		return fmt.Errorf("%w: %s", ErrCorrupt, want.GetKey())
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	return nil
}

// prune deletes everything in dir outside the layout: packs the manifest
// doesn't name, loose refs, and what a killed receive-pack leaves, such as
// packed-refs.lock and objects/incoming-* quarantine directories.
func prune(dir string, packs map[string]*margitv1.Pack) error {
	set := func(names ...string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[n] = true
		}
		return m
	}
	packFiles := map[string]bool{}
	for name := range packs {
		packFiles[name+".pack"], packFiles[name+".idx"] = true, true
	}
	for d, keep := range map[string]map[string]bool{
		dir:                                   set("config", "HEAD", "packed-refs", "refs", "objects"),
		filepath.Join(dir, "refs"):            set(),
		filepath.Join(dir, "objects"):         set("pack"),
		filepath.Join(dir, "objects", "pack"): packFiles,
	} {
		entries, err := os.ReadDir(d)
		if err != nil {
			return fmt.Errorf("cache: %w", err)
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				if err := os.RemoveAll(filepath.Join(d, e.Name())); err != nil {
					return fmt.Errorf("cache: %w", err)
				}
			}
		}
	}
	return nil
}

// Clean deletes every <ulid>.git entry in dir, creating dir if it is missing.
// A crash can leave a partial repository, and the cache is disposable. Other
// entries stay, so a mistyped directory doesn't lose unrelated files.
func Clean(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), ".git"); ok && ulid.Valid(id) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("cache: %w", err)
			}
		}
	}
	return nil
}
