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
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/failpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrRepoID means the repository ID isn't a ULID, so it can't name a
	// directory.
	ErrRepoID = errors.New("cache: repository ID isn't a ULID")

	// ErrPackKey means the manifest names a pack outside the repository's
	// packs/ prefix, or one whose data and index keys don't match.
	ErrPackKey = errors.New("cache: invalid pack key")

	// ErrPackSize means the packs in the manifest add up to more than maxPacks,
	// or those that AddPacks would download to more than maxAdded.
	ErrPackSize = errors.New("cache: packs too large")

	// ErrAddPacks means AddPacks would have to replace a pack or exceed the
	// budget. The next reconcile can do both.
	ErrAddPacks = errors.New("cache: can't add packs")

	// ErrCorrupt means a downloaded pack file doesn't match the size or hash
	// the manifest records.
	ErrCorrupt = errors.New("cache: pack file doesn't match the manifest")

	// ErrTarget means Read got a snapshot without a manifest, which would
	// match any files on disk.
	ErrTarget = errors.New("cache: target snapshot has no manifest")
)

const config = `[core]
	repositoryformatversion = 0
	bare = true
[gc]
	auto = 0
[maintenance]
	auto = false
`

// maxPacks limits the bytes one manifest can name to 1 PiB, so that sums over
// many repositories fit in an int64. A negative sum would turn eviction off.
const maxPacks = 1 << 50

// maxAdded limits what one AddPacks call downloads, because the push holds the
// repository's lock meanwhile, and a cache without a budget has no other limit.
const maxAdded = 64 << 20

// The extensions of a pack's two files.
const (
	packExt = ".pack"
	idxExt  = ".idx"
)

// Options sets the cache's size budget and its metrics. See
// docs/adr/0037-cache-eviction.md.
type Options struct {
	// MaxBytes is the budget for the repositories on disk. 0 turns eviction
	// off.
	MaxBytes int64

	// OnEvict, when set, is called with the bytes of each evicted repository.
	OnEvict func(bytes int64)

	// OnCorrupt, when set, is called with each file that Check finds changed,
	// relative to the repository's directory.
	OnCorrupt func(repoID, file string)

	// LockWait records each wait for a repository's lock, with the labels mode and
	// result, and LockHold how long each lock was held, with the label mode.
	LockWait, LockHold *metrics.Histogram

	// ReconcileSeconds records each reconcile, with the label result: current,
	// updated, canceled or error.
	ReconcileSeconds *metrics.Histogram
}

// Cache holds the repositories under one directory.
type Cache struct {
	dir   string
	g     objectstore.Getter
	guard *wal.Guard
	o     Options

	mu      sync.Mutex
	repos   map[string]*repo
	total   int64
	uses    uint64
	evicted []int64
}

type repo struct {
	*rwLock

	// snap is the snapshot the files on disk match, or nil.
	snap *manifest.Snapshot

	// packs has the packs of the last reconcile, and those that AddPacks added
	// since, by local name. It outlives snap, because a pack file never changes
	// under its name. Replace the map to change it, because Check reads it
	// without the lock.
	packs map[string]*margitv1.Pack

	// bad names the packs that Check found changed. Reconcile doesn't trust
	// their files, in case Check couldn't delete them.
	bad map[string]bool

	// partial names the packs that reconciles tried to download since the
	// last one that succeeded.
	partial map[string]bool

	// Guarded by Cache.mu. size is the last walk plus any reservation for
	// downloads in progress, lastUse orders calls, and pins counts calls in
	// progress.
	size    int64
	lastUse uint64
	pins    int
}

// New returns a cache that keeps repositories under dir, reads manifests
// through guard and packs through g.
func New(dir string, g objectstore.Getter, guard *wal.Guard, o Options) *Cache {
	return &Cache{dir: dir, g: g, guard: guard, o: o, repos: map[string]*repo{}}
}

// Read runs fn under the repository's shared lock, once the files match
// target or a newer manifest, and that manifest's seq is at or above the
// guard's high-water seq. See docs/adr/0045-fetch-store-reads.md,
// docs/adr/0052-signed-state-hash.md and docs/adr/0123-queued-cache-reads.md.
//
// fn gets a context that cache.Waiting reads.
func (c *Cache) Read(ctx context.Context, repoID string, target manifest.Snapshot, fn func(ctx context.Context, gitDir string, snap manifest.Snapshot) error) error {
	if target.Manifest == nil {
		return ErrTarget
	}
	r, err := c.acquire(repoID)
	if err != nil {
		return err
	}
	defer c.release(r)
	for {
		if ok, err := r.readIfCurrent(ctx, target, c.guard.HighWater(repoID), c.gitDir(repoID), fn); ok {
			return err
		}
		if err := r.Lock(ctx); err != nil {
			return err
		}

		// Another request may have reconciled while this one waited, or raised
		// the high-water seq.
		if r.current(target, c.guard.HighWater(repoID)) {
			r.Unlock()
			continue
		}
		var err error
		target, err = c.reconcile(ctx, repoID, r)
		r.Unlock()
		if err != nil {
			return err
		}
	}
}

// current reports whether the files match target or a newer manifest, at or
// above highWater. The caller holds r shared or exclusive.
func (r *repo) current(target manifest.Snapshot, highWater uint64) bool {
	s := r.snap
	return s != nil && s.Manifest.GetSeq() >= highWater && (s.Version == target.Version || s.Manifest.GetSeq() > target.Manifest.GetSeq())
}

// readIfCurrent runs fn and returns true when the files are current. It also
// returns true with the context's error when ctx ends before it gets the lock.
func (r *repo) readIfCurrent(ctx context.Context, target manifest.Snapshot, highWater uint64, gitDir string, fn func(context.Context, string, manifest.Snapshot) error) (bool, error) {
	release, err := r.holdShared(ctx)
	if err != nil {
		return true, err
	}
	defer release()
	if !r.current(target, highWater) {
		return false, nil
	}
	return true, fn(context.WithValue(ctx, waitingKey{}, r.Waiting()), gitDir, *r.snap)
}

// Write reconciles the repository and runs fn under its exclusive lock. fn
// must not return before every git process it started has exited.
func (c *Cache) Write(ctx context.Context, repoID string, fn func(gitDir string, snap manifest.Snapshot) error) error {
	r, err := c.acquire(repoID)
	if err != nil {
		return err
	}
	defer c.release(r)
	if err := r.Lock(ctx); err != nil {
		return err
	}
	defer r.Unlock()
	snap, err := c.reconcile(ctx, repoID, r)
	if err != nil {
		return err
	}

	// receive-pack may have changed the files. Killed, it leaves its quarantine
	// in objects, which can be as large as the push. The next reconcile tries
	// again when the removal fails.
	defer func() {
		r.snap = nil
		_ = clearDir(filepath.Join(c.gitDir(repoID), "objects"), map[string]bool{"pack": true})
		c.measure(repoID, r)
	}()
	return fn(c.gitDir(repoID), snap)
}

// AddPacks downloads the packs that m adds to those the repository holds, up to
// maxAdded bytes. m must come from the guard. Only the fn of a Write of repoID may
// call it, because it relies on that Write's lock and pin.
//
// It returns ErrAddPacks before any download if m lacks or changes a pack that the
// repository holds, as after a compaction, or if the new ones don't fit the budget.
// It never evicts, and it leaves the refs and the packs from before alone, because
// receive-pack is still running. After an error it removes what it downloaded.
func (c *Cache) AddPacks(ctx context.Context, repoID string, m *margitv1.Manifest) (err error) {
	c.mu.Lock()
	r := c.repos[repoID]
	c.mu.Unlock()
	if r == nil {
		return fmt.Errorf("cache: no write of %q in progress", repoID)
	}
	packs, err := packNames(repoID, m.GetPacks())
	if err != nil {
		return err
	}

	// packs keeps only the last of two descriptors with the same key.
	for _, p := range m.GetPacks() {
		key := p.GetData().GetKey()
		if !proto.Equal(p, packs["pack-"+strings.TrimSuffix(path.Base(key), packExt)]) {
			return fmt.Errorf("%w: the manifest has two descriptors for %s", ErrAddPacks, key)
		}
	}
	for name, p := range r.packs {
		if !proto.Equal(p, packs[name]) {
			return fmt.Errorf("%w: the manifest replaced %s", ErrAddPacks, name)
		}
	}
	added := maps.Clone(packs)
	maps.DeleteFunc(added, func(name string, _ *margitv1.Pack) bool { return r.packs[name] != nil })
	if len(added) == 0 {
		return nil
	}
	var need uint64
	for _, p := range added {
		need += p.GetData().GetSize() + p.GetIndex().GetSize()
	}
	if need > maxAdded {
		return fmt.Errorf("%w: %d bytes are missing", ErrPackSize, need)
	}

	// The walk at the end of the Write replaces the reservation.
	if !c.reserveWithin(r, int64(need)) { // #nosec G115 -- need is at most maxAdded.
		return fmt.Errorf("%w: %d bytes don't fit the budget", ErrAddPacks, need)
	}
	packDir := filepath.Join(c.gitDir(repoID), "objects", "pack")
	defer func() {
		if err != nil {
			for name := range added {
				err = errors.Join(err, removePack(packDir, name))
			}
		}
	}()
	for name, p := range added {
		if err := downloadPack(ctx, c.g, packDir, name, p); err != nil {
			return err
		}
	}

	// A new map, because Check reads the old one without the lock.
	r.packs = packs
	return nil
}

// acquire pins the repository, so eviction skips it until release, including
// the gap in Read between its reconcile and its shared lock.
func (c *Cache) acquire(id string) (*repo, error) {
	if !ulid.Valid(id) {
		return nil, fmt.Errorf("%w: %q", ErrRepoID, id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.repos[id]
	if !ok {
		r = &repo{rwLock: newRWLock()}
		r.wait, r.hold = c.o.LockWait, c.o.LockHold
		c.repos[id] = r
	}
	r.pins++
	c.uses++
	r.lastUse = c.uses
	return r, nil
}

func (c *Cache) release(r *repo) {
	c.mu.Lock()
	r.pins--
	c.mu.Unlock()
	c.evict()

	// An eviction inside a reconcile ran under that repository's lock, so
	// every eviction is reported here, with no lock held.
	c.mu.Lock()
	evicted := c.evicted
	c.evicted = nil
	c.mu.Unlock()
	if c.o.OnEvict != nil {
		for _, n := range evicted {
			c.o.OnEvict(n)
		}
	}
}

// measure walks the repository and stores its size, replacing any
// reservation. The caller holds r exclusive.
func (c *Cache) measure(id string, r *repo) {
	n := dirSize(c.gitDir(id))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total += n - r.size
	r.size = n
}

// reserve adds n bytes about to be downloaded to the repository's size, so
// concurrent reconciles count each other's downloads. The caller holds r
// exclusive.
func (c *Cache) reserve(r *repo, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.size += n
	c.total += n
}

// reserveWithin is reserve for a caller that must not evict. It reserves nothing
// and returns false if the total would exceed the budget.
func (c *Cache) reserveWithin(r *repo, n int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.o.MaxBytes > 0 && c.total+n > c.o.MaxBytes {
		return false
	}
	r.size += n
	c.total += n
	return true
}

// evict removes unpinned repositories until the total fits the budget, or no
// candidate is left. It tries each repository once, so a removal that keeps
// failing can't make it loop.
func (c *Cache) evict() {
	if c.o.MaxBytes <= 0 {
		return
	}
	tried := map[*repo]bool{}
	for {
		id, r, n := c.pick(tried)
		if r == nil {
			return
		}
		r.snap = nil
		if err := os.RemoveAll(c.gitDir(id)); err != nil {
			c.reserve(r, dirSize(c.gitDir(id)))
		} else {
			c.mu.Lock()
			c.evicted = append(c.evicted, n)
			c.mu.Unlock()
		}
		r.Unlock()
	}
}

// pick returns the next repository to evict, locked exclusive and already
// subtracted from the total, or nil.
func (c *Cache) pick(tried map[*repo]bool) (string, *repo, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.total > c.o.MaxBytes {
		var id string
		var best *repo
		for k, r := range c.repos {
			if r.pins == 0 && r.size > 0 && !tried[r] && (best == nil || c.before(r, best)) {
				id, best = k, r
			}
		}
		if best == nil {
			return "", nil, 0
		}
		tried[best] = true
		if !best.TryLock() {
			continue
		}
		n := best.size
		c.total -= n
		best.size = 0
		return id, best, n
	}
	return "", nil, 0
}

// before orders eviction candidates: a repository larger than the budget
// first, then the least recently used.
func (c *Cache) before(a, b *repo) bool {
	if aBig, bBig := a.size > c.o.MaxBytes, b.size > c.o.MaxBytes; aBig != bBig {
		return aBig
	}
	return a.lastUse < b.lastUse
}

// dirSize sums the regular files under dir, ignoring files that vanish during
// the walk.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func (c *Cache) gitDir(id string) string {
	return filepath.Join(c.dir, id+".git")
}

// reconciled records a reconcile that began at start and ended with err. current tells
// that it found nothing to change.
func (c *Cache) reconciled(ctx context.Context, start time.Time, current bool, err error) {
	result := "updated"
	switch {
	case err != nil && ctx.Err() != nil:
		result = "canceled"
	case err != nil:
		result = "error"
	case current:
		result = "current"
	}
	c.o.ReconcileSeconds.Observe(time.Since(start).Seconds(), result)
}

// reconcile makes the files match the current manifest. The caller holds r
// exclusive.
func (c *Cache) reconcile(ctx context.Context, id string, r *repo) (_ manifest.Snapshot, err error) {
	defer func(start time.Time, before *manifest.Snapshot) {
		c.reconciled(ctx, start, r.snap == before, err)
	}(time.Now(), r.snap)
	defer tracing.FromContext(ctx).Step("reconcile").End()
	snap, err := c.guard.Read(ctx, id)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	if r.snap != nil && r.snap.Version == snap.Version {
		return *r.snap, nil
	}

	// A failure below leaves the files matching no snapshot.
	r.snap = nil
	packs, err := packNames(id, snap.Manifest.GetPacks())
	if err != nil {
		return manifest.Snapshot{}, err
	}
	r.packs = packs
	dir := c.gitDir(id)
	packDir := filepath.Join(dir, "objects", "pack")

	// The walk counts what a failed reconcile leaves on disk too.
	defer c.measure(id, r)
	for _, d := range []string{packDir, filepath.Join(dir, "refs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return manifest.Snapshot{}, fmt.Errorf("cache: %w", err)
		}
	}

	// Pruning first means a repository never holds the packs a compaction
	// replaced next to their replacement.
	if err := prune(dir, packs); err != nil {
		return manifest.Snapshot{}, err
	}
	for name := range r.bad {
		if err := removePack(packDir, name); err != nil {
			return manifest.Snapshot{}, err
		}
	}
	r.bad = nil
	failpoint.Hit("cache-pruned")
	c.measure(id, r)
	var need int64
	for name, p := range packs {
		if !onDisk(packDir, name) {
			if r.partial == nil {
				r.partial = map[string]bool{}
			}
			r.partial[name] = true
			need += int64(p.GetData().GetSize() + p.GetIndex().GetSize()) // #nosec G115 -- packNames refuses packs whose sizes add up to more than maxPacks, 1 PiB.
		}
	}
	c.reserve(r, need)
	c.evict()

	// Packs of a repository that doesn't fit would keep the disk full for
	// every other one. After any other error they stay for the next try.
	defer func() {
		if !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EDQUOT) {
			return
		}
		for name := range r.partial {
			err = errors.Join(err, removePack(packDir, name))
		}
	}()
	// The lock and pin keep packs found above in place through eviction.
	for name, p := range packs {
		if !r.partial[name] {
			continue
		}
		if err := downloadPack(ctx, c.g, packDir, name, p); err != nil {
			return manifest.Snapshot{}, err
		}
	}

	for _, f := range metaFiles(snap.Manifest) {
		if err := writeFile(filepath.Join(dir, f.name), bytes.NewReader(f.data), f.point); err != nil {
			return manifest.Snapshot{}, err
		}
	}
	failpoint.Hit("cache-written")
	r.snap = &snap
	r.partial = nil
	return snap, nil
}

type metaFile struct {
	name, point string
	data        []byte
}

// metaFiles returns the files next to the packs, in the order reconcile
// writes them.
func metaFiles(m *margitv1.Manifest) []metaFile {
	var refs bytes.Buffer
	refs.WriteString("# pack-refs with: sorted \n")
	for _, ref := range m.GetRefs() {
		fmt.Fprintf(&refs, "%s %s\n", ref.GetOid(), ref.GetName())
	}
	return []metaFile{
		{"config", "cache-rename-config", []byte(config)},
		{"packed-refs", "cache-rename-packed-refs", refs.Bytes()},
		{"HEAD", "cache-rename-HEAD", fmt.Appendf(nil, "ref: %s\n", m.GetDefaultBranch())},
	}
}

// WriteMeta writes the files next to the packs, for m, into the bare repository
// at gitDir.
func WriteMeta(gitDir string, m *margitv1.Manifest) error {
	if err := os.MkdirAll(filepath.Join(gitDir, "refs"), 0o750); err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	for _, f := range metaFiles(m) {
		if err := writeFile(filepath.Join(gitDir, f.name), bytes.NewReader(f.data), ""); err != nil {
			return err
		}
	}
	return nil
}

// Fetch writes a bare repository at gitDir that holds only the given packs of
// repository id and no refs. Each file must match the size and SHA-384 its
// ObjectRef records.
func Fetch(ctx context.Context, g objectstore.Getter, id, gitDir string, packs []*margitv1.Pack) error {
	names, err := packNames(id, packs)
	if err != nil {
		return err
	}
	packDir := filepath.Join(gitDir, "objects", "pack")
	for _, d := range []string{packDir, filepath.Join(gitDir, "refs")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("cache: %w", err)
		}
	}
	for name, data := range map[string][]byte{"config": []byte(config), "HEAD": []byte("ref: refs/heads/main\n")} {
		if err := writeFile(filepath.Join(gitDir, name), bytes.NewReader(data), ""); err != nil {
			return err
		}
	}
	for name, p := range names {
		if err := downloadPack(ctx, g, packDir, name, p); err != nil {
			return err
		}
	}
	return nil
}

// packNames maps each pack's local name, pack-<ulid>, to the pack. A key
// outside repos/<id>/packs/ would let the manifest pick a file name. The sizes
// add up to at most maxPacks.
func packNames(id string, packs []*margitv1.Pack) (map[string]*margitv1.Pack, error) {
	prefix := "repos/" + id + "/packs/"
	out := make(map[string]*margitv1.Pack, len(packs))
	left := uint64(maxPacks)
	for _, p := range packs {
		data, index := p.GetData().GetKey(), p.GetIndex().GetKey()
		u, ok := strings.CutSuffix(strings.TrimPrefix(data, prefix), ".pack")
		if !ok || !ulid.Valid(u) || data != prefix+u+".pack" || index != prefix+u+".idx" {
			return nil, fmt.Errorf("%w: %q and %q", ErrPackKey, data, index)
		}
		for _, size := range []uint64{p.GetData().GetSize(), p.GetIndex().GetSize()} {
			if size > left {
				return nil, fmt.Errorf("%w: %q", ErrPackSize, data)
			}
			left -= size
		}
		out["pack-"+u] = p
	}
	return out, nil
}

// downloadPack downloads a pack unless both its files are on disk. It fetches
// the two at once and renames neither until both match the manifest. The index
// lands last, because git ignores a pack without one.
func downloadPack(ctx context.Context, g objectstore.Getter, packDir, name string, p *margitv1.Pack) error {
	if onDisk(packDir, name) {
		return nil
	}
	data, index := filepath.Join(packDir, name+packExt), filepath.Join(packDir, name+idxExt)
	var dataTmp, indexTmp string
	var dataErr, indexErr error
	eg, egCtx := errgroup.WithContext(ctx)
	eg.Go(func() error {
		dataTmp, dataErr = download(egCtx, g, p.GetData(), data)
		return dataErr
	})
	eg.Go(func() error {
		indexTmp, indexErr = download(egCtx, g, p.GetIndex(), index)
		return indexErr
	})
	err := eg.Wait()
	defer func() {
		_ = os.Remove(dataTmp)
		_ = os.Remove(indexTmp)
	}()
	if err != nil {
		// Wait returns only the first error, but reconcile must see a full disk
		// even when the other download failed first. A cancellation next to
		// another error is only its effect.
		switch {
		case indexErr != nil && errors.Is(dataErr, context.Canceled):
			dataErr = nil
		case dataErr != nil && errors.Is(indexErr, context.Canceled):
			indexErr = nil
		}
		return errors.Join(dataErr, indexErr)
	}
	if err := rename(dataTmp, data, "cache-rename-pack"); err != nil {
		return err
	}
	return rename(indexTmp, index, "cache-rename-idx")
}

// removePack deletes both files of a pack, if they exist.
func removePack(packDir, name string) error {
	for _, ext := range []string{packExt, idxExt} {
		if err := os.Remove(filepath.Join(packDir, name+ext)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cache: %w", err)
		}
	}
	return nil
}

// onDisk reports whether both files of a pack exist.
func onDisk(packDir, name string) bool {
	for _, ext := range []string{packExt, idxExt} {
		if _, err := os.Stat(filepath.Join(packDir, name+ext)); err != nil {
			return false
		}
	}
	return true
}

// download writes the object to a temporary file next to dst and returns its name.
func download(ctx context.Context, g objectstore.Getter, ref *margitv1.ObjectRef, dst string) (string, error) {
	o, err := g.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return "", fmt.Errorf("cache: download %s: %w", ref.GetKey(), err)
	}
	defer func() { _ = o.Body.Close() }()
	// One byte past the size shows a body that is too long.
	return writeTemp(dst, io.LimitReader(o.Body, int64(ref.GetSize())+1), ref) // #nosec G115 -- packNames refuses a size above maxPacks, 1 PiB.
}

// writeFile writes src to a temporary file next to dst and renames it into
// place, so dst never holds a partial file. point names the failpoint before
// the rename.
func writeFile(dst string, src io.Reader, point string) error {
	tmp, err := writeTemp(dst, src, nil)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	return rename(tmp, dst, point)
}

// writeTemp writes src to a temporary file next to dst and returns its name.
// When want isn't nil, the content must match its size and SHA-384. After an
// error no file is left.
func writeTemp(dst string, src io.Reader, want *margitv1.ObjectRef) (_ string, err error) {
	f, err := os.CreateTemp(filepath.Dir(dst), "tmp-")
	if err != nil {
		return "", fmt.Errorf("cache: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	h := sha512.New384()
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("cache: write %s: %w", dst, err)
	}
	if want != nil && (uint64(n) /* #nosec G115 -- n is a byte count from io.Copy and never negative. */ != want.GetSize() || !bytes.Equal(h.Sum(nil), want.GetSha384())) {
		return "", fmt.Errorf("%w: %s", ErrCorrupt, want.GetKey())
	}
	return f.Name(), nil
}

// rename moves tmp to dst. point names the failpoint before it.
func rename(tmp, dst, point string) error {
	failpoint.Hit(point)
	if err := os.Rename(tmp, dst); err != nil {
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
		packFiles[name+packExt], packFiles[name+idxExt] = true, true
	}
	for d, keep := range map[string]map[string]bool{
		dir:                                   set("config", "HEAD", "packed-refs", "refs", "objects"),
		filepath.Join(dir, "refs"):            set(),
		filepath.Join(dir, "objects"):         set("pack"),
		filepath.Join(dir, "objects", "pack"): packFiles,
	} {
		if err := clearDir(d, keep); err != nil {
			return err
		}
	}
	return nil
}

// clearDir deletes every entry of dir that keep doesn't name.
func clearDir(dir string, keep map[string]bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cache: %w", err)
	}
	for _, e := range entries {
		if !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return fmt.Errorf("cache: %w", err)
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
