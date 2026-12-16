package cache

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Check pauses for checkPause after each checkChunk bytes it hashes, which
// limits it to 50 MiB per second.
const (
	checkChunk = 1 << 20
	checkPause = 20 * time.Millisecond
)

// errReplaced means a file was deleted or replaced while it was hashed.
var errReplaced = errors.New("cache: file replaced")

// Check compares every cached file with the manifest its repository was
// reconciled to, and drops what differs, so the next request fetches it
// again. It returns early when ctx ends. See docs/adr/0061-cache-checks.md.
func (c *Cache) Check(ctx context.Context) {
	c.mu.Lock()
	repos := maps.Clone(c.repos)
	c.mu.Unlock()
	p := &pacer{ctx: ctx, buf: make([]byte, checkChunk)}
	for id, r := range repos {
		if ctx.Err() != nil {
			return
		}
		c.checkMeta(id, r)
		r.RLock()
		packs := r.packs
		r.RUnlock()
		for name, pack := range packs {
			c.checkPack(p, id, r, name, pack)
		}
	}
}

// checkMeta compares the files next to the packs. Without a snapshot,
// receive-pack may have changed them, and the next reconcile rewrites them.
func (c *Cache) checkMeta(id string, r *repo) {
	r.RLock()
	snap := r.snap
	var bad []string
	if snap != nil {
		for _, f := range metaFiles(snap.Manifest) {
			if b, err := os.ReadFile(filepath.Join(c.gitDir(id), f.name)); err != nil || !bytes.Equal(b, f.data) {
				bad = append(bad, f.name)
			}
		}
	}
	r.RUnlock()
	if len(bad) == 0 {
		return
	}
	r.Lock()
	if r.snap == snap {
		r.snap = nil
	}
	r.Unlock()
	for _, name := range bad {
		c.corrupt(id, name)
	}
}

// checkPack compares a pack's two files and drops both if one differs.
func (c *Cache) checkPack(p *pacer, id string, r *repo, name string, pack *margitv1.Pack) {
	for _, half := range []struct {
		ext string
		ref *margitv1.ObjectRef
	}{{packExt, pack.GetData()}, {idxExt, pack.GetIndex()}} {
		ref, file := half.ref, filepath.Join("objects", "pack", name+half.ext)
		path := filepath.Join(c.gitDir(id), file)

		// The lock isn't held while hashing, so a large pack delays no push.
		r.RLock()
		f, err := os.Open(path)
		cached := r.snap != nil && r.packs[name] != nil
		r.RUnlock()
		if errors.Is(err, fs.ErrNotExist) && !cached {
			continue
		}
		if err == nil {
			err = p.compare(f, path, ref)
		}
		dropped := false
		if err != nil && !errors.Is(err, errReplaced) && p.ctx.Err() == nil {
			dropped = c.drop(id, r, name, path, f)
		}
		if f != nil {
			_ = f.Close()
		}
		if dropped {
			c.corrupt(id, file)
			return
		}
	}
}

// drop deletes the pack's files and forgets the snapshot, unless the file at
// path isn't the one that was checked anymore. f is nil if it didn't open.
func (c *Cache) drop(id string, r *repo, name, path string, f *os.File) bool {
	r.Lock()
	defer r.Unlock()
	if f != nil {
		if !sameFile(path, f) {
			return false
		}
	} else if g, err := os.Open(path); err == nil {
		_ = g.Close()
		return false
	} else if errors.Is(err, fs.ErrNotExist) && (r.snap == nil || r.packs[name] == nil) {
		return false
	}
	r.snap = nil
	if err := removePack(filepath.Dir(path), name); err != nil {
		// The next reconcile tries again, and refuses the request if it fails.
		if r.bad == nil {
			r.bad = map[string]bool{}
		}
		r.bad[name] = true
	}
	c.measure(id, r)
	return true
}

// corrupt reports a changed file. The caller holds no lock.
func (c *Cache) corrupt(id, file string) {
	if c.o.OnCorrupt != nil {
		c.o.OnCorrupt(id, file)
	}
}

// sameFile reports whether path still names the open file f.
func sameFile(path string, f *os.File) bool {
	open, err := f.Stat()
	if err != nil {
		return false
	}
	now, err := os.Stat(path)
	return err == nil && os.SameFile(open, now)
}

// pacer hashes files at a limited rate. unpaced counts the bytes read since
// its last pause, across files.
type pacer struct {
	ctx     context.Context //nolint:containedctx // It lives for one Check.
	buf     []byte
	unpaced int
}

// compare returns nil if f matches ref, errReplaced once path no longer names
// f, the context's error once it ended, and any other error for a mismatch.
func (p *pacer) compare(f *os.File, path string, ref *margitv1.ObjectRef) error {
	h := sha512.New384()
	var size uint64
	for {
		if err := p.ctx.Err(); err != nil {
			return err
		}

		// A deleted file that stays open takes disk space the budget doesn't
		// count.
		if !sameFile(path, f) {
			return errReplaced
		}
		n, err := io.ReadFull(f, p.buf)
		_, _ = h.Write(p.buf[:n])
		size += uint64(n) //nolint:gosec // n is never negative.
		if p.unpaced += n; p.unpaced >= checkChunk {
			p.unpaced = 0
			select {
			case <-time.After(checkPause):
			case <-p.ctx.Done():
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if size != ref.GetSize() || !bytes.Equal(h.Sum(nil), ref.GetSha384()) {
		return ErrCorrupt
	}
	return nil
}
