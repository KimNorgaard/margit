package gc_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// newAbandoned returns a repository without review state, the nodes that an
// enable left there, sorted, and the manifest that it failed to commit.
func newAbandoned(t *testing.T) (x *indexed, nodes []string, lost *margitv1.Manifest) {
	t.Helper()
	x, empty := newIndexed(t)
	nodes = append(x.tree(), empty)
	slices.Sort(nodes)
	lost = x.m
	x.m = &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, Seq: 5}
	return x, nodes, lost
}

// enable uploads an index of n refs, sets x.m to the manifest that would commit
// it, and returns its nodes.
func (x *indexed) enable(n int) []string {
	x.t.Helper()
	parts, err := reviewindex.NewRoot(x.id).Pack()
	if err != nil {
		x.t.Fatal(err)
	}
	root := x.put(x.node(), parts[0].Bytes)
	x.m = &margitv1.Manifest{SchemaVersion: manifest.ReviewSchemaVersion, Seq: 6, Review: &margitv1.ReviewState{Marker: obsMarker, ThroughSeq: 6, Root: root}}
	return append(x.commit(n), root.GetKey())
}

func (x *indexed) nodes() []string {
	var keys []string
	for k := range x.keys() {
		if strings.HasPrefix(k, "repos/"+x.id+"/review/") {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// TestAbandonedEnable checks both sides of the age limit, and that GC needs
// neither an observation nor an issue key.
func TestAbandonedEnable(t *testing.T) {
	for name, change := range map[string]func(x *indexed){
		"issue key":            func(*indexed) {},
		"no issue key":         func(x *indexed) { x.o.Seal = nil },
		"later initial marker": func(x *indexed) { x.o.Markers[x.id] = otherMarker },
	} {
		t.Run(name, func(t *testing.T) {
			x, nodes, _ := newAbandoned(t)
			change(x)
			unknown := x.put("repos/"+x.id+"/review/not-a-ulid", []byte("x")).GetKey()
			x.clock.add(time.Nanosecond)
			young := x.orphan()

			x.clock.add(gc.Retention - time.Nanosecond)
			x.wantDeleted()
			x.clock.add(time.Nanosecond)
			x.wantDeleted(nodes...)
			x.wantDeleted()
			x.clock.add(time.Nanosecond)
			x.wantDeleted(young)
			x.kept(unknown)
			for k := range x.keys() {
				if strings.HasPrefix(k, x.prefix()) {
					t.Errorf("GC wrote %s without review state", k)
				}
			}
		})
	}
}

// TestAbandonedEnableKept checks each condition that keeps the nodes, and that
// GC deletes them once it holds no more.
func TestAbandonedEnableKept(t *testing.T) {
	const restored = "restored-01JF000000000000000000000M"
	for name, tc := range map[string]struct {
		change func(x *indexed)
		fails  bool
	}{
		"restored marker":               {change: func(x *indexed) { x.o.Markers[x.id] = restored }},
		"no marker":                     {change: func(x *indexed) { delete(x.o.Markers, x.id) }},
		"malformed restored marker":     {change: func(x *indexed) { x.o.Markers[x.id] = "restored" }},
		"initial marker without a ULID": {change: func(x *indexed) { x.o.Markers[x.id] = "initial-" }},
		"malformed initial marker":      {change: func(x *indexed) { x.o.Markers[x.id] = "initial-invalid" }},
		"initial marker with a suffix":  {change: func(x *indexed) { x.o.Markers[x.id] = obsMarker + "-1" }},
		"review GC off":                 {change: func(x *indexed) { x.o = gc.Observations{} }},
		"unread manifest": {fails: true, change: func(x *indexed) {
			x.o.Read = func(context.Context, string) (manifest.Snapshot, error) {
				return manifest.Snapshot{}, errors.New("boom")
			}
		}},
		"manifest without a checksum": {fails: true, change: func(x *indexed) {
			x.m = &margitv1.Manifest{SchemaVersion: 1, Seq: 5}
		}},
		"unnamed repository": {change: func(x *indexed) {
			if err := x.s.Store.Delete(x.t.Context(), names.Key("acme", "observed")); err != nil {
				x.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			x, nodes, _ := newAbandoned(t)
			x.clock.add(3 * gc.Retention)
			o, m := x.o, x.m
			o.Markers = map[string]string{x.id: obsMarker}
			tc.change(x)
			if err := x.gc(io.Discard).Run(t.Context()); (err != nil) != tc.fails {
				t.Errorf("Run = %v, want an error: %t", err, tc.fails)
			}
			if got := x.nodes(); !slices.Equal(got, nodes) {
				t.Errorf("GC left %q, want %q", got, nodes)
			}
			if name == "unnamed repository" {
				return
			}
			x.o, x.m = o, m
			x.wantDeleted(nodes...)
		})
	}
}

// TestAbandonedEnableSigned checks with a real guard that the manifest and its
// signed head entry must both lack review state, and that damage to either keeps
// the nodes.
func TestAbandonedEnableSigned(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, e *env, id string, m *margitv1.Manifest)
		kept   bool

		// logged is whether GC logs the error and skips the repository.
		logged bool
	}{
		"neither": {change: func(*testing.T, *env, string, *margitv1.Manifest) {}},
		"signed review": {kept: true, change: func(t *testing.T, e *env, id string, m *margitv1.Manifest) {
			t.Helper()
			_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), id, m.GetEntries()[0])
			if err != nil {
				t.Fatal(err)
			}
			entry.ReviewSha384 = bytes.Repeat([]byte{8}, 48)
			b, err := wal.Encode(entry, signingtest.Signer())
			if err != nil {
				t.Fatal(err)
			}
			m.Entries[0] = e.put(fmt.Sprintf("repos/%s/wal/%020d-%s", id, m.GetSeq(), e.id()), b)
			if b, err = manifest.Encode(id, m); err != nil {
				t.Fatal(err)
			}
			e.overwrite(manifest.Key(id), b)
		}},
		"damaged entry": {kept: true, change: func(_ *testing.T, e *env, _ string, m *margitv1.Manifest) {
			e.overwrite(m.GetEntries()[0].GetKey(), []byte("x"))
		}},
		"damaged manifest": {kept: true, logged: true, change: func(_ *testing.T, e *env, id string, _ *margitv1.Manifest) {
			b := e.content(manifest.Key(id))
			b[len(b)-1] ^= 1
			e.overwrite(manifest.Key(id), b)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.id()
			guard := func() *wal.Guard {
				return wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now)))
			}
			w := wal.NewWriter(e.s, guard(), signingtest.Signer(), e.clock.now)
			snap, err := w.Create(t.Context(), wal.Actor{}, id, "acme", "app", []byte("refs/heads/main"))
			if err != nil {
				t.Fatal(err)
			}
			e.claim("app", id)
			node := e.put("repos/"+id+"/review/"+e.id(), []byte("x")).GetKey()
			tc.change(t, e, id, snap.Manifest)
			e.clock.add(gc.Retention + time.Second)

			g := gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).WithObservations(gc.Observations{
				Markers: map[string]string{id: obsMarker},
				Read:    guard().Read,
			})
			if err := g.Run(t.Context()); (err != nil) != (tc.kept && !tc.logged) {
				t.Errorf("Run = %v, want an error: %t", err, tc.kept && !tc.logged)
			}
			if got := e.keys()[node]; got != tc.kept {
				t.Errorf("GC kept the node: %t, want %t", got, tc.kept)
			}
		})
	}
}

// TestAbandonedEnableCommits checks a run that finds no review state just before
// an enable commits, almost a day after its uploads. The run takes longer than
// the window, and still deletes only the nodes of an older attempt.
func TestAbandonedEnableCommits(t *testing.T) {
	x, nodes, lost := newAbandoned(t)
	first := []string{x.orphan(), x.orphan()}
	x.clock.add(gc.Retention)

	// The nodes of the attempt that commits are copies with a new upload time.
	for _, k := range nodes {
		b := x.content(k)
		if err := x.s.Store.Delete(t.Context(), k); err != nil {
			t.Fatal(err)
		}
		x.put(k, b)
	}
	x.clock.add(24*time.Hour - time.Second)
	read, n := x.o.Read, 0
	x.o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		snap, err := read(ctx, id)

		// The first read is for the observation.
		if n++; n == 2 {
			x.m = lost
			x.clock.add(3 * gc.Retention)
		}
		return snap, err
	}
	x.wantDeleted(first...)
	if n != 2 {
		t.Errorf("%d reads of the manifest, want 2", n)
	}
	x.runEvery(24*time.Hour, 21)
}

// TestAbandonedEnableListFails checks that a failed listing is reported and ends
// the pass before any delete in its batch, and that the next run finishes.
func TestAbandonedEnableListFails(t *testing.T) {
	// The first listing finds the ranges, and each batch has two.
	for list, deleted := range []int{0, 0, 0, 2, 2} {
		for name, fail := range map[string]func(x *indexed, prefix string){
			"after an entry":     func(x *indexed, prefix string) { x.s.cut = prefix },
			"after every entry":  func(x *indexed, prefix string) { x.s.cutEnd = prefix },
			"at an undated node": func(x *indexed, _ string) { x.s.undated[x.nodes()[len(x.nodes())-1]] = true },
		} {
			t.Run(fmt.Sprintf("listing %d %s", list, name), func(t *testing.T) {
				x, nodes, _ := newAbandoned(t)
				x.batch = 2
				x.clock.add(gc.Retention + time.Second)
				n := 0
				x.s.onList = func(prefix string) {
					if prefix != "repos/"+x.id+"/review/" {
						return
					}
					if n++; n == list+1 {
						fail(x, prefix)
					}
				}
				got, _, err := x.collect()
				if err == nil {
					t.Error("Run succeeded")
				}
				if !slices.Equal(got, nodes[:deleted]) {
					t.Errorf("deleted %q, want %q", got, nodes[:deleted])
				}
				x.s.onList, x.s.cut, x.s.cutEnd = nil, "", ""
				clear(x.s.undated)
				x.wantDeleted(nodes[deleted:]...)
			})
		}
	}
}

// TestAbandonedEnableRestored checks that GC keeps a node that was overwritten
// after it was listed.
func TestAbandonedEnableRestored(t *testing.T) {
	x, nodes, _ := newAbandoned(t)
	x.clock.add(gc.Retention + time.Second)
	n := 0
	x.s.onList = func(prefix string) {
		if prefix != "repos/"+x.id+"/review/" {
			return
		}
		if n++; n == 3 {
			x.overwrite(nodes[0], []byte("restored"))
		}
	}
	x.wantDeleted(nodes[1:]...)
}

// TestAbandonedEnableDeleteFails checks that a failed delete is reported, that
// the others go, and that the next run deletes what is left.
func TestAbandonedEnableDeleteFails(t *testing.T) {
	for name, tc := range map[string]struct {
		fault fake.Fault
		left  int
	}{
		"not applied": {fake.Fail(errors.New("boom")), 1},
		"lost reply":  {fake.DropResponse(), 0},
	} {
		t.Run(name, func(t *testing.T) {
			x, nodes, _ := newAbandoned(t)
			x.clock.add(gc.Retention + time.Second)
			x.s.Add(fake.Rule{Op: fake.OpDelete, Key: nodes[0], Times: 1, Fault: tc.fault})
			got, _, err := x.collect()
			if want := nodes[tc.left:]; err == nil || !slices.Equal(got, want) {
				t.Errorf("deleted %q, %v, want %q and an error", got, err, want)
			}
			x.wantDeleted(nodes[:tc.left]...)
		})
	}
}

// TestAbandonedEnableConcurrent races enables with two GC runs. Every attempt
// but the last fails, and the last commits almost a day after its uploads. GC
// deletes no node within the window, and keeps the committed tree.
func TestAbandonedEnableConcurrent(t *testing.T) {
	t.Parallel()
	x, _, _ := newAbandoned(t)
	x.batch, x.start = 3, -1
	var mu sync.Mutex
	current := x.m
	x.o.Read = func(context.Context, string) (manifest.Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return manifest.Snapshot{Manifest: current}, nil
	}

	// The clock can move between a delete and the check that finds it, so the
	// age of a node counts to its first delete.
	deletedAt := map[string]time.Time{}
	x.s.onDelete = func(key string) {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := deletedAt[key]; !ok {
			deletedAt[key] = x.clock.now()
		}
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		g := x.gc(io.Discard)
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if err := g.Run(t.Context()); err != nil && !errors.Is(err, objectstore.ErrNotFound) {
					t.Errorf("Run: %v", err)
					return
				}
			}
		})
	}

	uploaded := map[string]time.Time{}
	deleted := 0
	check := func() {
		t.Helper()
		keys := x.keys()
		mu.Lock()
		defer mu.Unlock()
		for k, at := range uploaded {
			if keys[k] {
				continue
			}
			deleted++
			delete(uploaded, k)
			if age := deletedAt[k].Sub(at); age <= gc.Retention {
				t.Errorf("GC deleted %s %v after its upload", k, age)
			}
		}
	}
	const attempts = 60
	for i := range attempts {
		at := x.clock.now()
		for _, k := range x.enable(1 + i*20) {
			uploaded[k] = at
		}
		if i < attempts-1 {
			x.clock.add(12 * time.Hour)
			time.Sleep(time.Millisecond)
			check()
			continue
		}
		x.clock.add(24*time.Hour - time.Second)
		time.Sleep(time.Millisecond)
		mu.Lock()
		current = x.m
		mu.Unlock()
	}
	if deleted == 0 {
		t.Error("GC deleted no node of an abandoned enable")
	}
	for range 30 {
		x.clock.add(24 * time.Hour)
		time.Sleep(time.Millisecond)
		x.tree()
	}
	close(done)
	wg.Wait()
	check()
	x.tree()
}
