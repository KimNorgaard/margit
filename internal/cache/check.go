package cache

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"syscall"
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
// again. It returns early when ctx ends. It ends the pass with an error when
// the process runs out of file descriptors or memory, because such an error
// says nothing about the file. See docs/adr/0061-cache-checks.md and
// docs/adr/0065-cache-lock-waits.md.
func (c *Cache) Check(ctx context.Context) error {
	c.mu.Lock()
	repos := maps.Clone(c.repos)
	c.mu.Unlock()
	p := &pacer{ctx: ctx, buf: make([]byte, checkChunk)}
	for id, r := range repos {
		if err := c.checkMeta(ctx, id, r); err != nil {
			return ignoreEnd(ctx, err)
		}
		release, err := r.holdShared(ctx)
		if err != nil {
			return ignoreEnd(ctx, err)
		}
		packs := r.packs
		release()
		for name, pack := range packs {
			if err := c.checkPack(p, id, r, name, pack); err != nil {
				return ignoreEnd(ctx, err)
			}
		}
	}
	return nil
}

// ignoreEnd returns nil once ctx has ended, which is how a pass stops.
func ignoreEnd(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	return nil
}

// exhausted reports whether err says only that the process ran out of a
// resource.
func exhausted(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

// checkMeta compares the files next to the packs. Without a snapshot,
// receive-pack may have changed them, and the next reconcile rewrites them.
func (c *Cache) checkMeta(ctx context.Context, id string, r *repo) error {
	release, err := r.holdShared(ctx)
	if err != nil {
		return err
	}
	snap := r.snap
	var bad []string
	if snap != nil {
		for _, f := range metaFiles(snap.Manifest) {
			b, err := os.ReadFile(filepath.Join(c.gitDir(id), f.name))
			if exhausted(err) {
				release()
				return fmt.Errorf("cache: check %s: %w", f.name, err)
			}
			if err != nil || !bytes.Equal(b, f.data) {
				bad = append(bad, f.name)
			}
		}
	}
	release()
	if len(bad) == 0 {
		return nil
	}
	if err := r.Lock(ctx); err != nil {
		return err
	}
	if r.snap == snap {
		r.snap = nil
	}
	r.Unlock()
	for _, name := range bad {
		c.corrupt(id, name)
	}
	return nil
}

// checkPack compares a pack's two files and drops both if one differs.
func (c *Cache) checkPack(p *pacer, id string, r *repo, name string, pack *margitv1.Pack) error {
	for _, half := range []struct {
		ext string
		ref *margitv1.ObjectRef
	}{{packExt, pack.GetData()}, {idxExt, pack.GetIndex()}} {
		ref, file := half.ref, filepath.Join("objects", "pack", name+half.ext)
		path := filepath.Join(c.gitDir(id), file)

		// The lock isn't held while hashing, so a large pack delays no push.
		release, err := r.holdShared(p.ctx)
		if err != nil {
			return err
		}
		f, err := os.Open(path) // #nosec G304 -- acquire and packNames allow only ULIDs in the path, and the bytes are only hashed.
		cached := r.snap != nil && r.packs[name] != nil
		release()
		if errors.Is(err, fs.ErrNotExist) && !cached {
			continue
		}
		if err == nil {
			err = p.compare(f, path, ref)
		}
		dropped := false
		if exhausted(err) {
			// Kept for the next pass.
		} else if err != nil && !errors.Is(err, errReplaced) && p.ctx.Err() == nil {
			if lerr := r.Lock(p.ctx); lerr == nil {
				dropped, err = c.drop(id, r, name, path, f)
				r.Unlock()
			}
		}
		if f != nil {
			_ = f.Close()
		}
		if exhausted(err) {
			return fmt.Errorf("cache: check %s: %w", file, err)
		}
		if dropped {
			c.corrupt(id, file)
			return nil
		}
	}
	return nil
}

// drop deletes the pack's files and forgets the snapshot, unless the file at
// path isn't the one that was checked anymore. f is nil if it didn't open. It
// returns the error of an open that ran out of resources, and drops nothing
// then. The caller holds r exclusive.
func (c *Cache) drop(id string, r *repo, name, path string, f *os.File) (bool, error) {
	if f != nil {
		if !sameFile(path, f) {
			return false, nil
		}
	} else if g, err := os.Open(path); /* #nosec G304 -- checkPack built the path from ULIDs, and nothing is read. */ err == nil {
		_ = g.Close()
		return false, nil
	} else if exhausted(err) {
		return false, err
	} else if errors.Is(err, fs.ErrNotExist) && (r.snap == nil || r.packs[name] == nil) {
		return false, nil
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
	return true, nil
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
		size += uint64(n) // #nosec G115 -- n is a byte count from io.ReadFull and never negative.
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
