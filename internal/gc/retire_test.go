package gc_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// observations returns the keys under the repository's observation prefix.
func (x *indexed) observations() []string {
	x.t.Helper()
	var keys []string
	for k := range x.keys() {
		if strings.HasPrefix(k, x.prefix()) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// newRetiring returns a repository where a pass has work in several batches and
// can delete the four observations in old. The last of them is the one that the
// pass judges by, the first is valid and the others aren't.
func newRetiring(t *testing.T) (x *indexed, old []string) {
	t.Helper()
	x, _, _, _ = newBatched(t)
	seen := x.observations()
	if len(seen) != 1 {
		t.Fatalf("observations %q, want one", seen)
	}

	at := ulid.Time(ulidOf(seen[0]))
	now := x.clock.now()
	x.clock.add(at.Sub(now))
	for i, h := range []time.Duration{3, 2, 1} {
		id := ulid.New(at.Add(-h * time.Hour))
		record := []byte("x")
		if i == 0 {
			var err error
			if record, err = token.SealObservation(x.key, x.id, id, obsMarker, x.before.GetReview()); err != nil {
				t.Fatal(err)
			}
		}
		x.put(x.prefix()+id, record)
	}
	x.clock.add(now.Sub(at))
	old = x.observations()
	if old[3] != seen[0] {
		t.Fatalf("observations %q, want %s last", old, seen[0])
	}
	return x, old
}

// onObservationList calls f at the start of the nth listing of the observations
// from now, from 0. A run lists them before it writes one, to find the one to
// judge by, and to delete.
func (x *indexed) onObservationList(n int, f func()) {
	x.s.onList = func(prefix string) {
		if prefix != x.prefix() {
			return
		}
		if n == 0 {
			f()
		}
		n--
	}
}

// TestObservationsRetired checks that a pass deletes the observation it judged by
// and the older ones, valid or not, in batches smaller than their number, and no
// other key.
func TestObservationsRetired(t *testing.T) {
	x, old := newRetiring(t)
	at := ulid.Time(ulidOf(old[3]))
	now := x.clock.now()

	// A write that landed late has an old ULID and a LastModified in the window,
	// here by the smallest margin.
	x.clock.add(-gc.Retention)
	late := x.put(x.prefix()+ulid.New(at.Add(-30*time.Minute)), []byte("x")).GetKey()
	x.clock.add(-time.Nanosecond)
	old = append(old, x.put(x.prefix()+ulid.New(at.Add(-40*time.Minute)), []byte("x")).GetKey())
	newer := x.put(x.prefix()+ulid.New(at.Add(time.Hour)), []byte("x")).GetKey()
	name := x.put(x.prefix()+"0-not-a-ulid", []byte("x")).GetKey()
	x.clock.add(now.Sub(x.clock.now()))

	before := x.observations()
	if _, batches, err := x.collect(); err != nil || len(batches) < 2 {
		t.Fatalf("batches %v, %v, want several", batches, err)
	}
	slices.Sort(old)
	if !slices.Equal(x.retired, old) {
		t.Errorf("deleted observations %q\nwant %q", x.retired, old)
	}
	after := x.observations()
	for _, k := range []string{late, newer, name} {
		if !slices.Contains(after, k) {
			t.Errorf("GC deleted %s", k)
		}
	}
	if n := len(except(after, before)); n != 1 {
		t.Errorf("GC left %d new observations, want 1", n)
	}
}

// TestObservationsRetiredLastBatch checks that GC doesn't list the observations
// again once it has deleted the one it judged by, also when that one fills a
// batch.
func TestObservationsRetiredLastBatch(t *testing.T) {
	x, old := newRetiring(t)
	if len(old)%x.batch != 0 {
		t.Fatalf("%d observations don't fill batches of %d", len(old), x.batch)
	}
	x.onObservationList(2+len(old)/x.batch, func() {
		x.s.Add(fake.Rule{Op: fake.OpList, Key: x.prefix(), Times: 1, Fault: fake.Fail(errors.New("listed again"))})
	})
	if _, _, err := x.collect(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !slices.Equal(x.retired, old) {
		t.Errorf("deleted observations %q, want %q", x.retired, old)
	}
}

// TestObservationsRetiredDelayed checks a valid observation that the store
// applied after a newer one. It outlives the newer one, and its tree names nodes
// that the pass by the newer one deleted. GC then refuses to judge by it, and
// recovers once an observation with a higher ULID is older than the window.
func TestObservationsRetiredDelayed(t *testing.T) {
	x, empty := newIndexed(t)
	x.clock.add(gc.Retention + time.Second)
	observed := x.tree()
	id := ulid.New(x.clock.now())
	record, err := token.SealObservation(x.key, x.id, id, obsMarker, x.m.GetReview())
	if err != nil {
		t.Fatal(err)
	}

	x.clock.add(time.Hour)
	x.commit(1)
	replaced := except(observed, x.tree())
	x.wantDeleted()
	newer := x.observations()
	orphan := x.orphan()
	x.clock.add(time.Hour)
	delayed := x.put(x.prefix()+id, record).GetKey()
	if len(newer) != 1 || delayed >= newer[0] {
		t.Fatalf("observations %q, want one with a higher ULID than %s", newer, delayed)
	}

	// Only the newer one is older than the window.
	x.clock.add(gc.Retention - time.Hour + time.Second)
	x.wantDeleted(append(replaced, empty)...)
	if !slices.Equal(x.retired, newer) {
		t.Fatalf("deleted observations %q, want %q without the delayed one", x.retired, newer)
	}
	fresh := except(x.observations(), []string{delayed})
	if len(fresh) != 1 {
		t.Fatalf("new observations %q, want one", fresh)
	}

	refused := func() {
		t.Helper()
		before := x.observations()
		nodes, batches, err := x.collect()
		if !errors.Is(err, objectstore.ErrNotFound) || len(nodes)+len(batches) != 0 {
			t.Errorf("deleted %q in batches %v, %v, want only a missing node", nodes, batches, err)
		}
		if lost := except(before, x.observations()); len(lost) != 0 {
			t.Errorf("GC deleted observations %q", lost)
		}
		x.tree()
	}
	x.clock.add(time.Hour)
	refused()
	x.clock.add(gc.Retention - time.Hour)
	refused()

	x.clock.add(time.Nanosecond)
	x.wantDeleted(orphan)
	if want := append([]string{delayed}, fresh...); !slices.Equal(x.retired, want) {
		t.Errorf("deleted observations %q, want %q", x.retired, want)
	}
	x.tree()
}

// TestObservationsRetiredNoCandidates checks both sides of the window for a pass
// in which no node is old enough to judge.
func TestObservationsRetiredNoCandidates(t *testing.T) {
	x, _ := newIndexed(t)
	x.wantDeleted()
	first := x.observations()
	x.clock.add(gc.Retention)
	x.wantDeleted()
	if len(first) != 1 || len(x.retired) != 0 {
		t.Fatalf("observations %q, deleted %q, want one that stays for the window", first, x.retired)
	}
	x.clock.add(time.Nanosecond)
	nodes, batches, err := x.collect()
	if err != nil || len(nodes)+len(batches) != 0 || !slices.Equal(x.retired, first) {
		t.Errorf("deleted %q and %q in batches %v, %v, want only %q", nodes, x.retired, batches, err, first)
	}
}

// TestObservationsRetireListFails checks that GC deletes no observation unless
// their listing ends without an error, and that the next run deletes them.
func TestObservationsRetireListFails(t *testing.T) {
	for name, fail := range map[string]func(x *indexed, newest string){
		"at the start": func(x *indexed, _ string) {
			x.s.Add(fake.Rule{Op: fake.OpList, Key: x.prefix(), Times: 1, Fault: fake.Fail(errors.New("boom"))})
		},
		"after an entry":     func(x *indexed, _ string) { x.s.cut = x.prefix() },
		"after every entry":  func(x *indexed, _ string) { x.s.cutEnd = x.prefix() },
		"undated newer one":  func(x *indexed, newest string) { x.s.undated[newest] = true },
		"undated judged one": func(x *indexed, _ string) { x.s.undated[x.observations()[3]] = true },
	} {
		t.Run(name, func(t *testing.T) {
			x, old := newRetiring(t)
			x.onObservationList(2, func() {
				all := x.observations()
				fail(x, all[len(all)-1])
			})
			if err := x.gc(io.Discard).Run(t.Context()); err == nil {
				t.Error("Run succeeded")
			}
			if lost := except(old, x.observations()); len(lost) != 0 {
				t.Errorf("GC deleted %q", lost)
			}
			x.s.onList, x.s.cut, x.s.cutEnd = nil, "", ""
			clear(x.s.undated)
			x.wantDeleted()
			if !slices.Equal(x.retired, old) {
				t.Errorf("the next run deleted %q, want %q", x.retired, old)
			}
		})
	}
}

// TestObservationsRetireDeleteFails checks that a failed delete is reported and
// that GC deletes no newer observation after it, so that the one it judged by
// outlives the older ones, and that the next run deletes the rest.
func TestObservationsRetireDeleteFails(t *testing.T) {
	for name, tc := range map[string]struct {
		fault   fake.Fault
		applied int
	}{
		"not applied": {fake.Fail(errors.New("boom")), 0},
		"lost reply":  {fake.DropResponse(), 1},
	} {
		for i := range 4 {
			t.Run(name, func(t *testing.T) {
				x, old := newRetiring(t)
				x.s.Add(fake.Rule{Op: fake.OpDelete, Key: old[i], Times: 1, Fault: tc.fault})
				if err := x.gc(io.Discard).Run(t.Context()); err == nil {
					t.Error("Run succeeded")
				}
				want := old[i+tc.applied:]
				if got := x.observations(); !slices.Equal(got[:len(got)-1], want) {
					t.Errorf("after a failed delete of observation %d %q are left, want %q and a new one", i, got, want)
				}
				x.wantDeleted()
				if !slices.Equal(x.retired, want) {
					t.Errorf("the next run deleted %q, want %q", x.retired, want)
				}
			})
		}
	}
}

type writerFunc func(p []byte)

func (f writerFunc) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

// TestObservationsRetireStopped checks that GC sends no delete of an observation
// once ctx has ended, and that a new pod finishes the work.
func TestObservationsRetireStopped(t *testing.T) {
	for name, deletes := range map[string]int{"before the listing": 0, "after a delete": 1} {
		t.Run(name, func(t *testing.T) {
			x, old := newRetiring(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			sent := 0
			x.onObservationList(2, func() {
				if deletes == 0 {
					cancel()
				}
				x.s.onDelete = func(string) { sent++ }
			})

			// GC logs a delete once the store has confirmed it.
			log := writerFunc(func(line []byte) {
				if sent > 0 && bytes.Contains(line, []byte("gc: deleted")) {
					cancel()
				}
			})
			if err := x.gc(log).Run(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("Run = %v, want context.Canceled", err)
			}
			if sent != deletes {
				t.Errorf("%d deletes, want %d", sent, deletes)
			}
			left := x.observations()
			if !slices.Contains(left, old[3]) {
				t.Error("GC deleted the observation it judged by")
			}
			x.s.onList, x.s.onDelete = nil, nil
			x.wantDeleted()
			if got := x.observations(); len(got) != 1 || slices.Contains(old, got[0]) {
				t.Errorf("observations %q are left, want only a new one", got)
			}
		})
	}
}

// TestObservationsRetireConcurrent checks a run that another one overtakes. The
// other judges by a newer observation and deletes both, and the first run deletes
// no observation that is newer than its own.
func TestObservationsRetireConcurrent(t *testing.T) {
	x, old := newRetiring(t)
	var later, left []string
	overtaken := false
	read := x.o.Read
	x.onBatch(0, func() error {
		x.o.Read = read
		later = except(x.observations(), old)
		x.clock.add(gc.Retention + time.Second)
		var out bytes.Buffer
		if err := x.gc(&out).Run(t.Context()); err != nil {
			t.Errorf("the other run: %v", err)
		}
		left = x.observations()
		overtaken = true
		return nil
	})

	// The first run then misses nodes that only its own observation names.
	if err := x.gc(io.Discard).Run(t.Context()); err == nil {
		t.Error("the overtaken run succeeded")
	}
	if !overtaken || len(later) != 1 || len(left) != 1 || slices.Contains(later, left[0]) {
		t.Fatalf("the other run left %q, want only its own after deleting %q", left, later)
	}
	if got := x.observations(); !slices.Equal(got, left) {
		t.Errorf("the overtaken run left %q, want %q", got, left)
	}
	x.tree()

	x.clock.add(gc.Retention + time.Second)
	x.wantDeleted()
	if !slices.Equal(x.retired, left) {
		t.Errorf("the next pass deleted %q, want %q", x.retired, left)
	}
}
