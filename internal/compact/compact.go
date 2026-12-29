// Package compact repacks a repository's packs and folds old WAL entries into
// a checkpoint. See docs/adr/0029-compaction-and-gc.md.
package compact

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
)

// RepackAt is the number of live packs at which Compact merges the packs that
// Rollup picks.
const RepackAt = 16

// MaxRollup bounds the data that one repack merges, so the merged pack stays
// below the 5 GiB that S3 takes in one PutObject. See
// docs/adr/0066-compaction-failures-and-gc-timing.md.
const MaxRollup = 4 << 30

const (
	// requestTimeout bounds each checkpoint upload and manifest request, as
	// in ADR 0010.
	requestTimeout = 10 * time.Second

	// merges is how often Compact rebuilds on a newer manifest and sends the
	// CAS again.
	merges = 3

	maxBackoff = 2 * time.Second
)

var (
	// ErrConflict means a write that compaction can't merge with changed the
	// manifest first. Compaction didn't commit and never will.
	ErrConflict = errors.New("compact: manifest changed by another write")

	// ErrUnknownOutcome means a CAS was sent and Compact couldn't find out
	// whether it landed.
	ErrUnknownOutcome = errors.New("compact: outcome unknown")

	// ErrRepack wraps the error of a repack that failed. The fold may still
	// have landed.
	ErrRepack = errors.New("compact: repack failed")

	// ErrMissingObjects means the new pack lacks an object of the old packs.
	// Compact stops before any upload.
	ErrMissingObjects = errors.New("compact: new pack lacks objects")
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Compactor compacts repositories.
type Compactor struct {
	s      store
	git    *gitexec.Runner
	runDir string
	now    func() time.Time
	cas    *metrics.Counter
}

// New returns a Compactor that builds packs with git in temporary
// repositories under runDir. now times the commit point against
// wal.MaxCommitDelay and sets ULIDs.
func New(s store, git *gitexec.Runner, runDir string, now func() time.Time) *Compactor {
	return &Compactor{s: s, git: git, runDir: runDir, now: now}
}

// casOperation is the label value of a compaction's manifest CAS.
const casOperation = "compaction"

// WithMetrics returns a copy of c that counts each manifest CAS in cas, the counter of
// wal.Writer.WithMetrics.
func (c *Compactor) WithMetrics(cas *metrics.Counter) *Compactor {
	n := *c
	n.cas = cas
	wal.InitCAS(cas, casOperation)
	return &n
}

// plan is one compaction, built against one manifest.
type plan struct {
	repoID string
	start  time.Time

	// pack replaces replaced, the rollup, when the compaction repacked.
	pack     *margitv1.Pack
	replaced []*margitv1.Pack

	folded   []*margitv1.ObjectRef
	previous *margitv1.ObjectRef
	ref      *margitv1.ObjectRef
}

// Compact merges the packs that Rollup picks when repack is set and the
// manifest lists RepackAt packs or more, and folds the entries with seq up to
// foldTo into a new checkpoint. It returns the snapshot that holds the
// compaction, or the current one when there was nothing to do. The caller must
// pass a foldTo whose entries are old enough for every writer's read-back
// (ADR 0010).
//
// A failed repack, which wraps ErrRepack, doesn't stop the fold. Compact then
// returns the snapshot that holds the fold with the repack error, or both
// errors joined when the fold fails too. See
// docs/adr/0066-compaction-failures-and-gc-timing.md.
func (c *Compactor) Compact(ctx context.Context, repoID string, foldTo uint64, repack bool) (manifest.Snapshot, error) {
	snap, err := manifest.Read(ctx, c.s, repoID)
	if err != nil {
		return manifest.Snapshot{}, fmt.Errorf("compact: %w", err)
	}
	folded, err := leading(repoID, snap.Manifest.GetEntries(), foldTo)
	if err != nil {
		return manifest.Snapshot{}, err
	}
	var rollup []*margitv1.Pack
	if repack && len(snap.Manifest.GetPacks()) >= RepackAt {
		rollup = Rollup(snap.Manifest.GetPacks())
	}
	if len(folded) == 0 && rollup == nil {
		return snap, nil
	}

	p := &plan{repoID: repoID, start: c.now(), folded: folded, previous: snap.Manifest.GetCheckpoint()}
	var repackErr error
	if rollup != nil {
		pack, err := c.repack(ctx, repoID, rollup)
		switch {
		case err == nil:
			p.pack, p.replaced = pack, rollup
		case len(folded) == 0:
			return manifest.Snapshot{}, repackError{err}
		default:
			repackErr = repackError{err}
		}
	}

	// GC counts a replaced pack's age from the checkpoint's LastModified, so
	// the checkpoint must land close to the CAS that retires the pack.
	ctx, cancel := context.WithTimeout(ctx, wal.CommitTimeout)
	defer cancel()
	if err := c.putCheckpoint(ctx, p); err != nil {
		return manifest.Snapshot{}, errors.Join(repackErr, err)
	}
	got, err := c.commit(ctx, p, snap)
	if err != nil {
		return manifest.Snapshot{}, errors.Join(repackErr, err)
	}
	return got, repackErr
}

// repackError is ErrRepack and wraps the cause. It wraps one error, so that
// only errors.Join's result holds both a repack error and a fold error.
type repackError struct{ err error }

func (e repackError) Error() string        { return "compact: repack failed: " + e.err.Error() }
func (e repackError) Unwrap() error        { return e.err }
func (e repackError) Is(target error) bool { return target == ErrRepack }

// leading returns the entries at the head of entries with seq up to foldTo.
func leading(repoID string, entries []*margitv1.ObjectRef, foldTo uint64) ([]*margitv1.ObjectRef, error) {
	prefix := "repos/" + repoID + "/wal/"
	n := 0
	for _, e := range entries {
		digits, _, ok := strings.Cut(strings.TrimPrefix(e.GetKey(), prefix), "-")
		seq, err := strconv.ParseUint(digits, 10, 64)
		if !ok || !strings.HasPrefix(e.GetKey(), prefix) || err != nil {
			return nil, fmt.Errorf("compact: entry key %q has no sequence number", e.GetKey())
		}
		if seq > foldTo {
			break
		}
		n++
	}
	return entries[:n], nil
}

// Rollup returns the packs that a geometric repack with factor 2 merges,
// ranked by data size, as git repack --geometric=2 picks them. The packs it
// leaves form a progression in which each is at least twice the next smaller
// one and twice the merged pack. It returns nil when fewer than 2 packs would
// merge. Packs over half of MaxRollup never merge, and the rollup holds at
// most MaxRollup. See docs/adr/0042-geometric-repacking.md and
// docs/adr/0066-compaction-failures-and-gc-timing.md.
func Rollup(packs []*margitv1.Pack) []*margitv1.Pack {
	// Packs between half and all of MaxRollup never form a progression, so
	// without this a large repository would merge one of them with each push.
	p := slices.DeleteFunc(slices.Clone(packs), func(x *margitv1.Pack) bool { return x.GetData().GetSize() > MaxRollup/2 })
	slices.SortFunc(p, func(a, b *margitv1.Pack) int {
		return cmp.Or(cmp.Compare(a.GetData().GetSize(), b.GetData().GetSize()), strings.Compare(a.GetData().GetKey(), b.GetData().GetKey()))
	})
	split := len(p) - 1
	for split > 0 && 2*p[split-1].GetData().GetSize() <= p[split].GetData().GetSize() {
		split--
	}
	var total uint64
	for _, x := range p[:max(split, 0)] {
		total += x.GetData().GetSize()
	}
	for split > 0 && split < len(p) && 2*total > p[split].GetData().GetSize() {
		total += p[split].GetData().GetSize()
		split++
	}
	for split > 0 && total > MaxRollup {
		split--
		total -= p[split].GetData().GetSize()
	}
	if split < 2 {
		return nil
	}
	return p[:split]
}

// repack downloads the rollup, merges it into one pack and uploads it.
func (c *Compactor) repack(ctx context.Context, repoID string, rollup []*margitv1.Pack) (*margitv1.Pack, error) {
	dir := filepath.Join(c.runDir, "compact-"+ulid.New(c.now()))
	defer os.RemoveAll(dir) //nolint:errcheck // A leftover is removed with the run directory.

	gitDir := filepath.Join(dir, "repo.git")
	if err := cache.Fetch(ctx, c.s, repoID, gitDir, rollup); err != nil {
		return nil, fmt.Errorf("compact: repack %s: %w", repoID, err)
	}
	data, index, err := pack(ctx, c.git, gitDir, dir, len(rollup))
	if err != nil {
		return nil, fmt.Errorf("compact: repack %s: %w", repoID, err)
	}

	id := ulid.New(c.now())
	prefix := "repos/" + repoID + "/packs/" + id
	d, err := gitexec.Open(filepath.Dir(data), filepath.Base(data))
	if err != nil {
		return nil, err
	}
	defer d.Close() //nolint:errcheck // Read only.
	i, err := gitexec.Open(filepath.Dir(index), filepath.Base(index))
	if err != nil {
		return nil, err
	}
	defer i.Close() //nolint:errcheck // Read only.

	// Packs can be large, so the uploads run under the caller's context.
	p, err := (&wal.Pack{Data: d, Index: i}).Upload(ctx, c.s, prefix)
	if err != nil {
		return nil, fmt.Errorf("compact: %w", err)
	}
	return p, nil
}

// pack merges the n packs in gitDir with pack-objects --stdin-packs, writing
// under out, and checks that the new index holds every object of the old ones.
// --stdin-packs writes every object of the listed packs, reachable or not, and
// needs no refs and no other pack. It returns the paths of the new pack and
// index.
func pack(ctx context.Context, git *gitexec.Runner, gitDir, out string, n int) (data, index string, err error) {
	packDir := filepath.Join(gitDir, "objects", "pack")
	files, err := os.ReadDir(packDir)
	if err != nil {
		return "", "", err
	}
	var stdin strings.Builder
	var old []*ids
	defer func() {
		for _, x := range old {
			_ = x.f.Close()
		}
	}()
	for _, f := range files {
		switch filepath.Ext(f.Name()) {
		case ".pack":
			stdin.WriteString(f.Name() + "\n")
		case ".idx":
			x, err := openIDs(filepath.Join(packDir, f.Name()))
			if err != nil {
				return "", "", err
			}
			old = append(old, x)
		}
	}

	// The old indexes decide what the new pack must hold, so a missing index
	// would hide lost objects.
	if len(old) != n {
		return "", "", fmt.Errorf("compact: %d pack indexes in %s, want %d", len(old), packDir, n)
	}

	base := filepath.Join(out, "new")
	cmd := git.Command(ctx, out, gitexec.Write, []string{"GIT_DIR=" + gitDir}, "pack-objects", "--stdin-packs", "--quiet", base)
	cmd.Stdin = strings.NewReader(stdin.String())
	// pack-objects prints the pack's hash.
	stdout := gitexec.NewBuffer(1 << 10)
	cmd.Stdout = stdout
	if err := gitexec.Run(cmd); err != nil {
		return "", "", err
	}
	hash := strings.TrimSpace(string(stdout.Bytes()))
	if hash == "" || strings.Trim(hash, "0123456789abcdef") != "" {
		return "", "", fmt.Errorf("compact: pack-objects printed hash %q", hash)
	}
	data, index = base+"-"+hash+".pack", base+"-"+hash+".idx"

	x, err := openIDs(index)
	if err != nil {
		return "", "", err
	}
	defer x.f.Close() //nolint:errcheck // Read only.
	if oid, err := missing(old, x); err != nil {
		return "", "", err
	} else if oid != nil {
		return "", "", fmt.Errorf("%w: %x", ErrMissingObjects, oid)
	}
	return data, index, nil
}

func (c *Compactor) putCheckpoint(ctx context.Context, p *plan) error {
	b, err := checkpoint.Encode(&margitv1.Checkpoint{
		SchemaVersion: checkpoint.SchemaVersion,
		RepoId:        p.repoID,
		Entries:       p.folded,
		Replaced:      p.replaced,
		Previous:      p.previous,
	})
	if err != nil {
		return err
	}
	key := checkpoint.Key(p.repoID, ulid.New(c.now()))
	rctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if _, err := c.s.Put(rctx, key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		return fmt.Errorf("compact: upload %s: %w", key, err)
	}
	sum := sha512.Sum384(b)
	p.ref = &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
	return nil
}

// commit sends the manifest CAS on top of base. When another write won first,
// it rebuilds on the newer manifest if the plan still applies, up to merges
// times.
func (c *Compactor) commit(ctx context.Context, p *plan, base manifest.Snapshot) (manifest.Snapshot, error) {
	sent := false
	for attempt := 0; ; attempt++ {
		next, err := p.apply(base.Manifest)
		if err != nil {
			return manifest.Snapshot{}, err
		}
		mb, err := manifest.Encode(p.repoID, next)
		if err != nil {
			return manifest.Snapshot{}, err
		}

		// The commit point is the CAS, and GC may have judged the uploads
		// old orphans after MaxCommitDelay.
		if wal.Elapsed(p.start, c.now()) >= wal.MaxCommitDelay {
			if sent {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, wal.ErrCommitDelay)
			}
			return manifest.Snapshot{}, fmt.Errorf("compact: %s: %w", p.repoID, wal.ErrCommitDelay)
		}
		if err := ctx.Err(); err != nil {
			if sent {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
			return manifest.Snapshot{}, fmt.Errorf("compact: %s: %w", p.repoID, err)
		}
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		v, err := c.s.Put(rctx, manifest.Key(p.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(base.Version))
		cancel()
		wal.CountCAS(c.cas, casOperation, err)
		if err == nil {
			return manifest.Snapshot{Manifest: next, Version: v}, nil
		}
		if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
			if sent {
				return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
			return manifest.Snapshot{}, fmt.Errorf("compact: commit %s: %w", p.repoID, err)
		}
		sent = true

		back, err := c.readBack(ctx, p.repoID)
		if err != nil {
			return manifest.Snapshot{}, err
		}
		landed, err := p.landed(ctx, c.s, back.Manifest)
		if err != nil {
			return manifest.Snapshot{}, err
		}
		switch {
		case landed:
			return back, nil
		case attempt == merges:
			// The last CAS was sent on back's version if it is unchanged,
			// and may still land.
			if back.Version == base.Version {
				return manifest.Snapshot{}, fmt.Errorf("%w: manifest unchanged after %d resends", ErrUnknownOutcome, merges)
			}
			return manifest.Snapshot{}, fmt.Errorf("%w: %s after %d merges", ErrConflict, p.repoID, merges)
		}

		if back.Version != base.Version {
			// A CAS on an older version can never land, because writer tokens
			// make versions unique.
			sent = false
		} else if err := wal.WaitResend(ctx, attempt); err != nil {
			return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		base = back
	}
}

// applies reports whether the plan can still be applied to m: m's checkpoint
// is still the plan's previous, the replaced packs are live, and the folded
// entries lead m's entries.
func (p *plan) applies(m *margitv1.Manifest) bool {
	if m.GetCheckpoint().GetKey() != p.previous.GetKey() || len(m.GetEntries()) < len(p.folded) {
		return false
	}
	for i, e := range p.folded {
		if m.GetEntries()[i].GetKey() != e.GetKey() {
			return false
		}
	}
	for _, r := range p.replaced {
		if !slices.ContainsFunc(m.GetPacks(), func(l *margitv1.Pack) bool { return l.GetData().GetKey() == r.GetData().GetKey() }) {
			return false
		}
	}
	return true
}

// apply returns m with the plan applied, at m's seq with a new writer token.
// The clone keeps m's unknown fields.
func (p *plan) apply(m *margitv1.Manifest) (*margitv1.Manifest, error) {
	if !p.applies(m) {
		return nil, fmt.Errorf("%w: %s", ErrConflict, p.repoID)
	}
	next := proto.CloneOf(m)
	token := make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(token)
	next.WriterToken = token
	next.Entries = next.GetEntries()[len(p.folded):]
	next.Checkpoint = p.ref
	if p.pack != nil {
		next.Packs = slices.DeleteFunc(next.GetPacks(), func(l *margitv1.Pack) bool {
			return slices.ContainsFunc(p.replaced, func(r *margitv1.Pack) bool { return r.GetData().GetKey() == l.GetData().GetKey() })
		})
		next.Packs = append(next.Packs, p.pack)
	}
	return next, nil
}

// landed reports whether m holds the plan's checkpoint, as its latest or on
// the chain back to the plan's previous.
func (p *plan) landed(ctx context.Context, g objectstore.Getter, m *margitv1.Manifest) (bool, error) {
	ref := m.GetCheckpoint()
	for ref != nil && ref.GetKey() != p.previous.GetKey() {
		if ref.GetKey() == p.ref.GetKey() {
			return true, nil
		}
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		c, err := checkpoint.Read(rctx, g, p.repoID, ref)
		cancel()
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		ref = c.GetPrevious()
	}
	return false, nil
}

// readBack reads the manifest after a CAS, retrying failed reads with backoff
// until ctx ends. Every error it returns wraps ErrUnknownOutcome.
func (c *Compactor) readBack(ctx context.Context, repoID string) (manifest.Snapshot, error) {
	backoff := 50 * time.Millisecond
	for {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		snap, err := manifest.Read(rctx, c.s, repoID)
		cancel()
		if err == nil {
			return snap, nil
		}
		if errors.Is(err, manifest.ErrSchemaVersion) || errors.Is(err, manifest.ErrCorrupt) {
			return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return manifest.Snapshot{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		case <-t.C:
		}
		backoff = min(2*backoff, maxBackoff)
	}
}
