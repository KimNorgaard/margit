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

	// checkpoints caches the checkpoints read, by repository and ObjectRef.
	// Checkpoints are immutable, and a hit stands for a read that passed
	// checkpoint.Read's checks.
	checkpoints map[string]*margitv1.Checkpoint

	// cutoff is the newest LastModified that counts as older than the
	// window. Run sets it before it reads any claim or manifest, so an object
	// a writer commits later is never older than the window, however long
	// the run takes.
	cutoff time.Time
}

// New returns a GC for s. now judges ages against the store's LastModified.
func New(s store, now func() time.Time, log *slog.Logger) *GC {
	return &GC{s: s, now: now, log: log, checkpoints: map[string]*margitv1.Checkpoint{}}
}

// Run makes one pass over the bucket. It skips a repository it can't read
// whole, and returns the first listing or deletion error after finishing
// everything else, so a failed delete is retried on the next run.
func (g *GC) Run(ctx context.Context) error {
	g.cutoff = g.now().Add(-Retention)
	named, allNamed, err := g.named(ctx)
	ids, lerr := g.repos(ctx)
	errs := []error{err, lerr}
	if lerr != nil || !g.allExist(ctx, named, ids) {
		allNamed = false
	}
	for _, id := range ids {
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

// live is what a named repository's manifest and checkpoint chain reference.
type live struct {
	keys map[string]bool

	// replaced maps each pack key that a chain checkpoint replaced to that
	// checkpoint's key.
	replaced map[string]string
}

// repo deletes the old unreferenced objects of the named repository id. It
// reads the manifest and the whole chain before listing, so anything a newer
// manifest references was already live, or is younger than the listing.
func (g *GC) repo(ctx context.Context, id string) error {
	l, err := g.live(ctx, id)
	if err != nil {
		g.log.ErrorContext(ctx, "gc: skip repository", "repo", id, "error", err)
		return nil
	}
	var objs []objectstore.Entry
	for e, err := range g.s.List(ctx, "repos/"+id+"/", "") {
		if err != nil {
			return fmt.Errorf("gc: list %s: %w", id, err)
		}
		objs = append(objs, e)
	}
	modified := make(map[string]time.Time, len(objs))
	for _, e := range objs {
		modified[e.Key] = e.LastModified
	}

	var errs []error
	for _, e := range objs {
		if l.keys[e.Key] || !g.kind(id, e.Key) {
			continue
		}
		at := e.LastModified
		if ck, ok := l.replaced[e.Key]; ok {
			// A chain checkpoint missing from the listing counts as young.
			if at, ok = modified[ck]; !ok {
				continue
			}
		}
		if g.old(at) {
			errs = append(errs, g.delete(ctx, e.Key))
		}
	}
	return errors.Join(errs...)
}

// live reads id's manifest and walks its checkpoint chain.
func (g *GC) live(ctx context.Context, id string) (live, error) {
	snap, err := manifest.Read(ctx, g.s, id)
	if err != nil {
		return live{}, err
	}
	l := live{keys: map[string]bool{}, replaced: map[string]string{}}
	addPacks(l.keys, snap.Manifest.GetPacks())
	addEntries(l.keys, snap.Manifest.GetEntries())
	for ref := snap.Manifest.GetCheckpoint(); ref != nil; {
		ck := fmt.Sprintf("%s %s %d %x", id, ref.GetKey(), ref.GetSize(), ref.GetSha384())
		c, ok := g.checkpoints[ck]
		if !ok {
			if c, err = checkpoint.Read(ctx, g.s, id, ref); err != nil {
				return live{}, err
			}
			g.checkpoints[ck] = c
		}
		l.keys[ref.GetKey()] = true
		addEntries(l.keys, c.GetEntries())
		for _, p := range c.GetReplaced() {
			for _, k := range []string{p.GetData().GetKey(), p.GetIndex().GetKey()} {
				if _, ok := l.replaced[k]; !ok {
					l.replaced[k] = ref.GetKey()
				}
			}
		}
		ref = c.GetPrevious()
	}
	return l, nil
}

func addPacks(keys map[string]bool, packs []*margitv1.Pack) {
	for _, p := range packs {
		keys[p.GetData().GetKey()] = true
		keys[p.GetIndex().GetKey()] = true
	}
}

func addEntries(keys map[string]bool, entries []*margitv1.ObjectRef) {
	for _, e := range entries {
		keys[e.GetKey()] = true
	}
}

// kind reports whether key is a pack, index, WAL entry or checkpoint of
// repository id, in the form Spec 3 gives. GC leaves every other key alone.
func (g *GC) kind(id, key string) bool {
	rest, ok := strings.CutPrefix(key, "repos/"+id+"/")
	if !ok {
		return false
	}
	dir, name := path.Split(rest)
	switch dir {
	case "packs/":
		base, ok := strings.CutSuffix(name, ".pack")
		if !ok {
			base, ok = strings.CutSuffix(name, ".idx")
		}
		return ok && ulid.Valid(base)
	case "wal/":
		seq, u, ok := strings.Cut(name, "-")
		return ok && len(seq) == 20 && strings.Trim(seq, "0123456789") == "" && ulid.Valid(u)
	case "checkpoints/":
		return ulid.Valid(name)
	}
	return false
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
		if e.Key == manifest.Key(id) || g.kind(id, e.Key) {
			keys = append(keys, e.Key)
		}
	}
	var errs []error
	for _, k := range keys {
		errs = append(errs, g.delete(ctx, k))
	}
	return errors.Join(errs...)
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

func (g *GC) delete(ctx context.Context, key string) error {
	if err := g.s.Delete(ctx, key); err != nil {
		return fmt.Errorf("gc: delete %s: %w", key, err)
	}
	g.log.InfoContext(ctx, "gc: deleted", "key", key)
	return nil
}
