// Package gc deletes objects that no current state references once they are
// older than the retention window. See docs/adr/0029-compaction-and-gc.md
// and docs/adr/0072-gc-memory.md. Browser sessions follow
// docs/adr/0075-browser-sessions.md, and observations of review state
// docs/adr/0094-review-node-retention.md.
package gc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"path"
	"regexp"
	"slices"
	"strconv"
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

// retryFor bounds the read of one checkpoint, with its retries.
const retryFor = 5 * time.Minute

var probeKey = regexp.MustCompile(`^probe/[0-9a-f]{32}$`)

// errUnchecked means a flipped bit could have dropped a pack or an entry from
// the manifest without a trace.
var errUnchecked = errors.New("the manifest has no checksum")

type store interface {
	objectstore.Getter
	objectstore.Lister
	objectstore.Putter
	objectstore.Deleter
}

// GC deletes old unreferenced objects. It isn't safe for concurrent use.
type GC struct {
	s   store
	now func() time.Time
	log *slog.Logger

	// chains holds what GC keeps of each named repository's checkpoint chain,
	// by repository ID.
	chains map[string]*chain

	// cutoff is the newest LastModified that counts as older than the
	// window. Run sets it before it reads any claim or manifest, so an object
	// a writer commits later is never older than the window, however long
	// the run takes.
	cutoff time.Time

	// sessionExpiry is nil unless GC collects browser sessions.
	sessionExpiry func(id string, record []byte) (time.Time, error)

	// observations is the zero value unless GC records review state.
	observations Observations

	// reviewBatch is the constant of that name, except in tests.
	reviewBatch int

	// firstRange picks the range that a pass over n ranges of review nodes
	// starts at. It is random, except in tests.
	firstRange func(n int) int
}

// New returns a GC for s. now judges ages against the store's LastModified.
func New(s store, now func() time.Time, log *slog.Logger) *GC {
	return &GC{
		s: s, now: now, log: log, chains: map[string]*chain{},
		reviewBatch: reviewBatch,
		firstRange:  rand.IntN, // #nosec G404 -- Spreading work needs no secure randomness.
	}
}

// Run makes one pass over the bucket. It skips a repository it can't read
// whole, and returns every listing, deletion and observation error after
// finishing everything else, so a failed delete is retried on the next run. It stops
// when ctx ends.
func (g *GC) Run(ctx context.Context) error {
	g.cutoff = g.now().Add(-Retention)
	named, allNamed, err := g.named(ctx)
	if allNamed {
		maps.DeleteFunc(g.chains, func(id string, _ *chain) bool { return named[id] == "" })
	}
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
			errs = append(errs, g.observe(ctx, id), g.repo(ctx, id))
		} else if allNamed {
			errs = append(errs, g.unnamed(ctx, id))
		}
	}
	errs = append(errs, g.probes(ctx), g.sessions(ctx))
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
	seq  uint64 // of a WAL entry
	dir  byte   // the first letter of the key's directory
	ulid [26]byte
}

// link is one checkpoint of a chain.
type link struct {
	self              [26]byte
	entries, replaced []object
	previous          *margitv1.ObjectRef
}

// chain is what GC keeps of a named repository's checkpoint chain between
// runs. A checkpoint is immutable, so what it holds stands for a read that
// passed checkpoint.Read's checks.
type chain struct {
	// newest is the refKey of the first checkpoint of the last complete walk,
	// and ids are all checkpoints of that walk's chain, sorted. ids grows with
	// history, so it stays a packed slice.
	newest string
	ids    [][26]byte

	// links holds the chain's checkpoints that are younger than the window or
	// missing from the listing, by refKey.
	links map[string]link
}

func (c *chain) has(id [26]byte) bool {
	_, ok := slices.BinarySearchFunc(c.ids, id, compareIDs)
	return ok
}

func compareIDs(a, b [26]byte) int { return bytes.Compare(a[:], b[:]) }

func refKey(ref *margitv1.ObjectRef) string {
	return fmt.Sprintf("%s %d %x", ref.GetKey(), ref.GetSize(), ref.GetSha384())
}

// rivals are the old entries at one seq that the manifest doesn't name. They
// are garbage once the seq's committed entry is found, and it isn't one of
// them.
type rivals struct {
	entries []object
	found   bool
}

// candidates are the objects of one repository that GC might delete. See
// docs/adr/0072-gc-memory.md.
type candidates struct {
	packs   map[object]bool
	entries map[uint64]*rivals
	open    int // the rivals whose committed entry isn't found yet

	// checkpoints are the old ones the last walk didn't meet, sorted.
	checkpoints [][26]byte

	// fresh are the last walk's checkpoints that are younger than the window
	// or missing from the listing. The packs they replaced stay. unread are
	// those this run hasn't seen the content of.
	fresh, unread map[[26]byte]bool
}

// repo deletes the old unreferenced objects of the named repository id. It
// reads the manifest before listing, so anything a newer manifest references
// was already live, or is younger than the listing. Review nodes go last, and
// like every other object only after the whole checkpoint chain was read.
func (g *GC) repo(ctx context.Context, id string) error {
	snap, err := manifest.Read(ctx, g.s, id)
	if err == nil && !manifest.Checked(snap.Manifest) {
		g.log.InfoContext(ctx, "gc: skip repository until its next write", "repo", id, "reason", errUnchecked)
		return nil
	}
	if err != nil {
		return g.skip(ctx, id, err)
	}
	last := g.chains[id]
	if last == nil {
		last = &chain{}
	}
	c, err := g.candidates(ctx, id, snap.Manifest, last)
	if err != nil {
		return err
	}
	next, err := g.walk(ctx, id, snap.Manifest.GetCheckpoint(), last, c)
	if err != nil {
		return g.skip(ctx, id, err)
	}
	g.chains[id] = next
	return errors.Join(g.deleteDead(ctx, id, next, c), g.reviewNodes(ctx, id))
}

// skip logs that GC leaves repository id alone because of err. It returns an
// error only when ctx ended.
func (g *GC) skip(ctx context.Context, id string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("gc: read repository %s: %w", id, ctx.Err())
	}
	g.log.ErrorContext(ctx, "gc: skip repository", "repo", id, "error", err)
	return nil
}

// candidates lists repository id. It relies on the order of the listing only
// to find candidates, so a wrong order keeps garbage and deletes nothing live.
func (g *GC) candidates(ctx context.Context, id string, m *margitv1.Manifest, last *chain) (*candidates, error) {
	c := &candidates{packs: map[object]bool{}, entries: map[uint64]*rivals{}, fresh: map[[26]byte]bool{}}
	live := map[object]bool{}
	for _, o := range g.packs(id, m.GetPacks()) {
		live[o] = true
	}
	committed := map[uint64]bool{}
	for _, o := range g.entries(id, m.GetEntries()) {
		live[o] = true
		committed[o.seq] = true
	}

	// same holds the old entries at the current seq that the manifest doesn't
	// name, and listed counts all of its entries.
	var same []object
	var seq uint64
	listed := 0
	flush := func() {
		if len(same) == 0 || listed < 2 && seq <= m.GetSeq() {
			return
		}
		r := &rivals{entries: slices.Clone(same), found: seq > m.GetSeq() || committed[seq]}
		c.entries[seq] = r
		if !r.found {
			c.open++
		}
	}

	known := last.ids
	for e, err := range g.s.List(ctx, "repos/"+id+"/", "") {
		if err != nil {
			return nil, fmt.Errorf("gc: list %s: %w", id, err)
		}
		o, ok := g.kind(id, e.Key)
		if !ok {
			continue
		}
		old := g.old(e.LastModified)
		switch o.dir {
		case 'c':
			known = c.checkpoint(known, o.ulid, old)
		case 'p':
			if old && !live[o] {
				c.packs[o] = true
			}
		case 'w':
			if o.seq != seq {
				flush()
				same, seq, listed = same[:0], o.seq, 0
			}
			listed++
			if old && !live[o] {
				same = append(same, o)
			}
		}
	}
	flush()
	for _, ck := range known {
		c.fresh[ck] = true
	}
	slices.SortFunc(c.checkpoints, compareIDs)
	c.unread = maps.Clone(c.fresh)
	return c, nil
}

// checkpoint records a listed checkpoint. known are the last walk's checkpoints
// that the listing hasn't reached yet, and it returns those after id.
func (c *candidates) checkpoint(known [][26]byte, id [26]byte, old bool) [][26]byte {
	for len(known) > 0 && compareIDs(known[0], id) < 0 {
		c.fresh[known[0]] = true
		known = known[1:]
	}
	if len(known) > 0 && known[0] == id {
		if !old {
			c.fresh[id] = true
		}
		return known[1:]
	}
	if old {
		c.checkpoints = append(c.checkpoints, id)
	}
	return known
}

// use drops the candidates that l, the chain's checkpoint self, keeps. It
// reports whether self is younger than the window or missing from the listing.
func (c *candidates) use(self [26]byte, l link, last *chain) bool {
	for _, o := range l.entries {
		r := c.entries[o.seq]
		if r == nil {
			continue
		}
		if !r.found {
			r.found = true
			c.open--
		}
		r.entries = slices.DeleteFunc(r.entries, func(x object) bool { return x == o })
	}
	delete(c.unread, self)
	_, old := slices.BinarySearchFunc(c.checkpoints, self, compareIDs)
	if old || last.has(self) && !c.fresh[self] {
		return false
	}
	for _, o := range l.replaced {
		delete(c.packs, o)
	}
	return true
}

// walk follows id's checkpoint chain from ref and drops the candidates that it
// keeps. It ends early once it reaches the last walk's chain and nothing below
// could keep another candidate. It returns what GC keeps for the next run.
func (g *GC) walk(ctx context.Context, id string, ref *margitv1.ObjectRef, last *chain, c *candidates) (*chain, error) {
	next := &chain{links: map[string]link{}}
	if ref != nil {
		next.newest = refKey(ref)
	}
	met := false
	for ref != nil {
		rk := refKey(ref)
		if !met && rk == last.newest {
			met = true
			next.ids = append(next.ids, last.ids...)
			for k, l := range last.links {
				if c.use(l.self, l, last) {
					next.links[k] = l
				}
			}
		}
		if met && c.open == 0 && len(c.unread) == 0 {
			break
		}
		l, ok := last.links[rk]
		if !ok {
			full, err := g.readCheckpoint(ctx, id, ref)
			if err != nil {
				return nil, err
			}
			// checkpoint.Read refuses a key that kind doesn't recognize.
			self, _ := g.kind(id, ref.GetKey())
			l = link{self.ulid, g.entries(id, full.GetEntries()), g.packs(id, full.GetReplaced()), full.GetPrevious()}
		}
		if !met {
			next.ids = append(next.ids, l.self)
		}
		if c.use(l.self, l, last) {
			next.links[rk] = l
		}
		ref = l.previous
	}
	slices.SortFunc(next.ids, compareIDs)
	next.ids = slices.Clip(next.ids)
	return next, nil
}

// readCheckpoint reads a checkpoint, and tries again for up to retryFor when
// the store fails, because a failed walk starts over in the next run.
func (g *GC) readCheckpoint(ctx context.Context, id string, ref *margitv1.ObjectRef) (*margitv1.Checkpoint, error) {
	ctx, cancel := context.WithTimeout(ctx, retryFor)
	defer cancel()
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		full, err := checkpoint.Read(ctx, g.s, id, ref)
		if err == nil {
			return full, nil
		}
		for _, final := range []error{objectstore.ErrNotFound, checkpoint.ErrCorrupt, checkpoint.ErrSchemaVersion, checkpoint.ErrRepoID} {
			if errors.Is(err, final) {
				return nil, err
			}
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

// deleteDead deletes the candidates that are left. It lists them again first,
// because an operator may have restored one during the walk.
func (g *GC) deleteDead(ctx context.Context, id string, ch *chain, c *candidates) error {
	prefix := "repos/" + id + "/"
	var errs []error
	if len(c.packs) > 0 {
		dead, err := g.stillOld(ctx, prefix+"packs/", func(key string) bool {
			o, ok := g.kind(id, key)
			return ok && c.packs[o]
		})
		errs = append(errs, err, g.deleteAll(ctx, dead))
	}
	var keys []string
	for _, r := range c.entries {
		if r.found {
			for _, o := range r.entries {
				keys = append(keys, fmt.Sprintf("%swal/%020d-%s", prefix, o.seq, o.ulid[:]))
			}
		}
	}
	for _, ck := range c.checkpoints {
		if !ch.has(ck) {
			keys = append(keys, checkpoint.Key(id, string(ck[:])))
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if ctx.Err() != nil {
			return errors.Join(append(errs, fmt.Errorf("gc: delete: %w", ctx.Err()))...)
		}
		dead, err := g.stillOld(ctx, k, func(key string) bool { return key == k })
		errs = append(errs, err, g.deleteAll(ctx, dead))
	}
	return errors.Join(errs...)
}

// stillOld lists prefix and returns the keys that match and are older than the
// window.
func (g *GC) stillOld(ctx context.Context, prefix string, match func(key string) bool) ([]string, error) {
	var keys []string
	for e, err := range g.s.List(ctx, prefix, "") {
		if err != nil {
			return keys, fmt.Errorf("gc: list %s: %w", prefix, err)
		}
		if match(e.Key) && g.old(e.LastModified) {
			keys = append(keys, e.Key)
		}
	}
	return keys, nil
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
		n, err := strconv.ParseUint(seq, 10, 64)
		if err != nil {
			return object{}, false
		}
		o.seq = n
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
