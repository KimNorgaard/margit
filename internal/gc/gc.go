// Package gc deletes objects that no current state references once they are
// older than the retention window. See docs/adr/0029-compaction-and-gc.md.
package gc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Retention is how long an object no current state references stays in the
// bucket. It must stay well above wal.MaxCommitDelay, so no writer can still
// commit an object GC judged old.
const Retention = 7 * 24 * time.Hour

var probeKey = regexp.MustCompile(`^probe/[0-9a-f]{32}$`)

// errUnchecked means a flipped bit could have dropped a pack or an entry from
// the manifest without a trace.
var errUnchecked = errors.New("the manifest has no checksum")

type store interface {
	objectstore.Getter
	objectstore.Lister
	objectstore.Deleter
}

// GC deletes old unreferenced objects. It isn't safe for concurrent use.
type GC struct {
	s   store
	now func() time.Time
	log *slog.Logger

	// checkpoints caches what GC needs of the checkpoints read, by repository
	// and ObjectRef. Checkpoints are immutable, and a hit stands for a read
	// that passed checkpoint.Read's checks. Together they name every push ever
	// made, so a link must stay small.
	checkpoints map[string]link

	// cutoff is the newest LastModified that counts as older than the
	// window. Run sets it before it reads any claim or manifest, so an object
	// a writer commits later is never older than the window, however long
	// the run takes.
	cutoff time.Time
}

// New returns a GC for s. now judges ages against the store's LastModified.
func New(s store, now func() time.Time, log *slog.Logger) *GC {
	return &GC{s: s, now: now, log: log, checkpoints: map[string]link{}}
}

// Run makes one pass over the bucket. It skips a repository it can't read
// whole, and returns the first listing or deletion error after finishing
// everything else, so a failed delete is retried on the next run. It stops
// when ctx ends.
func (g *GC) Run(ctx context.Context) error {
	g.cutoff = g.now().Add(-Retention)
	named, allNamed, err := g.named(ctx)
	ids, lerr := g.repos(ctx)
	errs := []error{err, lerr}
	if lerr != nil || !g.allExist(ctx, named, ids) {
		allNamed = false
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if _, ok := named[id]; ok {
			errs = append(errs, g.repo(ctx, id))
		} else if allNamed {
			errs = append(errs, g.unnamed(ctx, id))
		}
	}
	errs = append(errs, g.probes(ctx))
	return errors.Join(errs...)
}

// repos returns the IDs of the repositories in the bucket. After an error it
// returns those listed before it.
func (g *GC) repos(ctx context.Context) ([]string, error) {
	var ids []string
	for e, err := range g.s.List(ctx, "repos/", "/") {
		if err != nil {
			return ids, fmt.Errorf("gc: list repositories: %w", err)
		}
		if id := strings.TrimSuffix(strings.TrimPrefix(e.Key, "repos/"), "/"); e.IsPrefix && ulid.Valid(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// allExist reports whether every named repository is in ids. Creation writes
// the manifest before the claim, so a claim that names no repository is
// damaged, and the repository it named before looks unnamed.
func (g *GC) allExist(ctx context.Context, named map[string]string, ids []string) bool {
	exists := make(map[string]bool, len(ids))
	for _, id := range ids {
		exists[id] = true
	}
	all := true
	for id, key := range named {
		if !exists[id] {
			g.log.ErrorContext(ctx, "gc: name claim names no repository, deleting no unnamed repository", "key", key, "repo", id)
			all = false
		}
	}
	return all
}

// named returns the repository IDs that name claims point to, each with the
// key of its claim. all is false when the listing or any claim failed to read,
// or two claims name one repository, and then no repository counts as unnamed.
func (g *GC) named(ctx context.Context) (ids map[string]string, all bool, err error) {
	ids, all = map[string]string{}, true
	for e, err := range g.s.List(ctx, "names/", "") {
		if err != nil {
			return ids, false, fmt.Errorf("gc: list names: %w", err)
		}
		org, repo := path.Split(strings.TrimPrefix(e.Key, "names/"))
		c, err := names.Read(ctx, g.s, strings.TrimSuffix(org, "/"), repo)
		if ctx.Err() != nil {
			return ids, false, fmt.Errorf("gc: read names: %w", ctx.Err())
		}
		if err != nil {
			g.log.ErrorContext(ctx, "gc: read name claim, deleting no unnamed repository", "key", e.Key, "error", err)
			all = false
			continue
		}
		id := c.GetRepoId()
		if other, ok := ids[id]; ok {
			g.log.ErrorContext(ctx, "gc: two name claims name one repository, deleting no unnamed repository", "key", e.Key, "other_key", other, "repo", id)
			all = false
		}
		ids[id] = e.Key
	}
	return ids, all, nil
}

// object is a pack, WAL entry or checkpoint of one repository. A pack and its
// index share a ULID, so they are the same object.
type object struct {
	dir  byte // the first letter of the key's directory
	ulid [26]byte
}

// link is one checkpoint of a chain.
type link struct {
	entries, replaced []object
	previous          *margitv1.ObjectRef
}

// live is what a named repository's manifest and checkpoint chain reference.
type live struct {
	objects map[object]bool

	// replaced maps each pack that a chain checkpoint replaced to the newest
	// such checkpoint.
	replaced map[object]object
}

// repo deletes the old unreferenced objects of the named repository id. It
// reads the manifest and the whole chain before listing, so anything a newer
// manifest references was already live, or is younger than the listing.
func (g *GC) repo(ctx context.Context, id string) error {
	l, err := g.live(ctx, id)
	if errors.Is(err, errUnchecked) {
		g.log.InfoContext(ctx, "gc: skip repository until its next write", "repo", id, "reason", err)
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("gc: read repository %s: %w", id, ctx.Err())
	}
	if err != nil {
		g.log.ErrorContext(ctx, "gc: skip repository", "repo", id, "error", err)
		return nil
	}
	// List returns checkpoints/ before packs/, so a checkpoint's time is known
	// before any pack it replaced.
	modified := map[object]time.Time{}
	var dead []string
	for e, err := range g.s.List(ctx, "repos/"+id+"/", "") {
		if err != nil {
			return fmt.Errorf("gc: list %s: %w", id, err)
		}
		o, ok := g.kind(id, e.Key)
		if !ok {
			continue
		}
		if o.dir == 'c' {
			modified[o] = e.LastModified
		}
		if l.objects[o] {
			continue
		}
		if ck, ok := l.replaced[o]; ok {
			// A chain checkpoint missing from the listing counts as young. The
			// pack's own age counts too, because an operator may have just
			// restored it.
			if at, ok := modified[ck]; !ok || !g.old(at) {
				continue
			}
		}
		if g.old(e.LastModified) {
			dead = append(dead, e.Key)
		}
	}

	return g.deleteAll(ctx, dead)
}

// live reads id's manifest and walks its checkpoint chain.
func (g *GC) live(ctx context.Context, id string) (live, error) {
	snap, err := manifest.Read(ctx, g.s, id)
	if err != nil {
		return live{}, err
	}
	if !manifest.Checked(snap.Manifest) {
		return live{}, errUnchecked
	}
	l := live{objects: map[object]bool{}, replaced: map[object]object{}}
	for _, o := range g.packs(id, snap.Manifest.GetPacks()) {
		l.objects[o] = true
	}
	for _, o := range g.entries(id, snap.Manifest.GetEntries()) {
		l.objects[o] = true
	}
	for ref := snap.Manifest.GetCheckpoint(); ref != nil; {
		ck := fmt.Sprintf("%s %s %d %x", id, ref.GetKey(), ref.GetSize(), ref.GetSha384())
		c, ok := g.checkpoints[ck]
		if !ok {
			full, err := checkpoint.Read(ctx, g.s, id, ref)
			if err != nil {
				return live{}, err
			}
			c = link{g.entries(id, full.GetEntries()), g.packs(id, full.GetReplaced()), full.GetPrevious()}
			g.checkpoints[ck] = c
		}

		// checkpoint.Read refuses a key that kind doesn't recognize.
		self, _ := g.kind(id, ref.GetKey())
		l.objects[self] = true
		for _, o := range c.entries {
			l.objects[o] = true
		}
		for _, o := range c.replaced {
			if _, ok := l.replaced[o]; !ok {
				l.replaced[o] = self
			}
		}
		ref = c.previous
	}
	return l, nil
}

// packs returns the objects of ps. GC never deletes a key that kind doesn't
// recognize, so a reference to one is left out.
func (g *GC) packs(id string, ps []*margitv1.Pack) []object {
	objs := make([]object, 0, len(ps))
	for _, p := range ps {
		data, ok := g.kind(id, p.GetData().GetKey())
		if ok {
			objs = append(objs, data)
		}
		if index, ok := g.kind(id, p.GetIndex().GetKey()); ok && index != data {
			objs = append(objs, index)
		}
	}
	return objs
}

// entries is packs for WAL entries.
func (g *GC) entries(id string, refs []*margitv1.ObjectRef) []object {
	objs := make([]object, 0, len(refs))
	for _, r := range refs {
		if o, ok := g.kind(id, r.GetKey()); ok {
			objs = append(objs, o)
		}
	}
	return objs
}

// kind returns the pack, WAL entry or checkpoint of repository id that key
// belongs to. ok is false for a key not in the form Spec 3 gives, which GC
// leaves alone.
func (g *GC) kind(id, key string) (o object, ok bool) {
	rest, ok := strings.CutPrefix(key, "repos/"+id+"/")
	if !ok {
		return object{}, false
	}
	dir, name := path.Split(rest)
	switch dir {
	case "packs/":
		base, ok := strings.CutSuffix(name, ".pack")
		if !ok {
			base, ok = strings.CutSuffix(name, ".idx")
		}
		if !ok {
			return object{}, false
		}
		name = base
	case "wal/":
		seq, u, ok := strings.Cut(name, "-")
		if !ok || len(seq) != 20 || strings.Trim(seq, "0123456789") != "" {
			return object{}, false
		}
		name = u
	case "checkpoints/":
	default:
		return object{}, false
	}
	if !ulid.Valid(name) {
		return object{}, false
	}
	o.dir = dir[0]
	copy(o.ulid[:], name)
	return o, true
}

// unnamed deletes the recognized objects under repos/<id>/ once every object
// there is older than the window. No writer reaches an unnamed repository after
// wal.MaxCommitDelay, so its manifest is the one contended object GC deletes.
func (g *GC) unnamed(ctx context.Context, id string) error {
	var keys []string
	for e, err := range g.s.List(ctx, "repos/"+id+"/", "") {
		if err != nil {
			return fmt.Errorf("gc: list %s: %w", id, err)
		}
		if !g.old(e.LastModified) {
			return nil
		}
		if _, ok := g.kind(id, e.Key); ok || e.Key == manifest.Key(id) {
			keys = append(keys, e.Key)
		}
	}
	return g.deleteAll(ctx, keys)
}

// probes deletes old startup probe objects.
func (g *GC) probes(ctx context.Context) error {
	var errs []error
	for e, err := range g.s.List(ctx, "probe/", "") {
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("gc: list probes: %w", err))...)
		}
		if probeKey.MatchString(e.Key) && g.old(e.LastModified) {
			errs = append(errs, g.delete(ctx, e.Key))
		}
	}
	return errors.Join(errs...)
}

func (g *GC) old(at time.Time) bool {
	return at.Before(g.cutoff)
}

// deleteAll deletes keys until ctx ends, and returns every error.
func (g *GC) deleteAll(ctx context.Context, keys []string) error {
	var errs []error
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, fmt.Errorf("gc: delete: %w", err))...)
		}
		errs = append(errs, g.delete(ctx, k))
	}
	return errors.Join(errs...)
}

func (g *GC) delete(ctx context.Context, key string) error {
	if err := g.s.Delete(ctx, key); err != nil {
		return fmt.Errorf("gc: delete %s: %w", key, err)
	}
	g.log.InfoContext(ctx, "gc: deleted", "key", key)
	return nil
}
