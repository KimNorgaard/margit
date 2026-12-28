//go:build e2e

package wal_test

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/faultproxy"
)

// casRule applies f to n of an actor's CASes, after the first skip.
func casRule(f faultproxy.Fault, skip, n int) faultproxy.Rule {
	return faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch, Skip: skip, Times: n, Fault: f}
}

// before calls fn while the first request that r matches waits.
func before(r faultproxy.Rule, fn func()) faultproxy.Rule {
	r.Times, r.Fault, r.Held = 1, faultproxy.Delay(0), fn
	return r
}

var (
	slowDown = faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")
	firstCAS = casRule(faultproxy.Fault{}, 0, 1)

	// aReadBack is a push's second manifest GET.
	aReadBack = faultproxy.Rule{Op: faultproxy.OpGet, Key: "repos/*/manifest", Skip: 1}
	aList     = faultproxy.Rule{Op: faultproxy.OpList, Key: "repos/" + repo + "/"}
	aPackGet  = faultproxy.Rule{Op: faultproxy.OpGet, Key: "repos/*/packs/*.pack"}
)

func (h *conformance) want(got, want string) {
	h.Helper()
	if got != want {
		h.Errorf("an actor ended %s, want %s", got, want)
	}
}

// histories together reach every result the model has for a push that isn't cut
// off before its CAS, and every result of a compaction but an unknown one.
var histories = map[string]func(t *testing.T) *conformance{
	// The first CAS never arrives, and the reply to the second is lost.
	"resend": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1")
		h.want(h.pod("a").push("a1", "init", casRule(slowDown, 0, 1), casRule(faultproxy.DropResponse(), 0, 1)), resOK)
		return h
	},
	"resends run out": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1")
		h.want(h.pod("a").push("a1", "init", casRule(slowDown, 0, 4)), resUnknown)
		return h
	},
	"retry on a newer manifest": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1", "a2", "b1")
		a, b := h.pod("a"), h.pod("b")
		h.want(a.push("a1", "init", before(firstCAS, func() { h.want(b.push("b1", "init"), resOK) })), resOK)
		h.want(a.push("a2", "init"), resOK)
		return h
	},
	"one ref": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, true, 1, "a1", "a2", "a3", "b1")
		a, b := h.pod("a"), h.pod("b")
		h.want(a.push("a1", "init", before(firstCAS, func() { h.want(b.push("b1", "init"), resOK) })), resConflict)
		h.want(a.push("a2", "b1"), resOK)
		h.want(a.push("a3", "b1"), resStale)
		return h
	},

	// The compaction merges all packs and folds all entries. Its first CAS never
	// arrives, and the reply to the second is lost.
	"compaction": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, compact.RepackAt, "a1", "a2")
		a := h.pod("a")
		h.want(a.push("a1", "init"), resOK)
		a.read("r1")
		h.want(h.compact("c1", casRule(slowDown, 0, 1), casRule(faultproxy.DropResponse(), 0, 1)), resOK)
		a.read("r2")
		h.want(a.push("a2", "init"), resOK)
		h.want(h.compact("c2"), resOK)

		// Its cache is empty, and the head entry is two checkpoints away.
		h.pod("b").read("r3")
		return h
	},
	"compaction merges with a push": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, compact.RepackAt, "a1")
		h.want(h.compact("c1", before(firstCAS, func() { h.want(h.pod("a").push("a1", "init"), resOK) })), resOK)
		return h
	},
	"compactions conflict": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1")
		h.want(h.pod("a").push("a1", "init"), resOK)
		h.want(h.compact("c1", before(firstCAS, func() { h.want(h.compact("c2"), resOK) })), resConflict)
		return h
	},

	// The push lands, but a compaction folds its entry before the read-back.
	"folded before the read-back": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1")
		h.want(h.pod("a").push("a1", "init", casRule(faultproxy.DropResponse(), 0, 1),
			before(aReadBack, func() { h.want(h.compact("c1"), resOK) })), resUnknown)
		return h
	},

	// r2 waits while r1 fills the cache, and then uses the files.
	"reads wait for the cache": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1", "b1")
		a, b := h.pod("a"), h.pod("b")
		var wg sync.WaitGroup
		a.read("r1", before(aPackGet, func() {
			wg.Go(func() { a.read("r2") })
			time.Sleep(200 * time.Millisecond)
		}))
		wg.Wait()
		a.read("r3")
		h.want(b.push("b1", "init"), resOK)
		a.read("r4")
		h.want(a.push("a1", "init"), resOK)
		a.read("r5")
		return h
	},

	// r2 and r3 wait while r1 fills the cache with a manifest that is already
	// old. Only the first reader to get the lock after that reads the manifest
	// again, and the others use its files. That can be r1, because r2 and r3
	// raised the high-water seq above the snapshot r1 cached.
	"stale reads queue for the lock": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "b1")
		a, b := h.pod("a"), h.pod("b")
		var wg sync.WaitGroup
		a.read("r1", before(aPackGet, func() {
			h.want(b.push("b1", "init"), resOK)
			wg.Go(func() { a.read("r2") })
			wg.Go(func() { a.read("r3") })
			time.Sleep(500 * time.Millisecond)
		}))
		wg.Wait()
		gets := 0
		for _, r := range h.requests {
			if r.op == opGetManifest && r.actor != "b1" {
				gets++
			}
		}

		// Three targets, r1's first reconcile and the shared one.
		if gets != 5 {
			h.Errorf("the reads sent %d manifest GETs, want 5", gets)
		}
		return h
	},
	"a pod dies before its CAS lands": func(t *testing.T) *conformance {
		t.Helper()
		return crashed(t, faultproxy.Delay(time.Hour))
	},
	"a pod dies after its CAS landed": func(t *testing.T) *conformance {
		t.Helper()
		return crashed(t, faultproxy.DelayReply(time.Hour))
	},

	// a1 leaves an entry that lost its seq to b1, and a2 leaves a pack and an
	// entry that no manifest names.
	"gc deletes what failed pushes left": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, 1, "a1", "a2", "a3", "b1")
		a, b, g := h.pod("a"), h.pod("b"), h.newGC()
		h.want(a.push("a1", "init", before(firstCAS, func() { h.want(b.push("b1", "init"), resOK) })), resOK)
		h.want(a.push("a2", "init", casRule(slowDown, 0, 4)), resUnknown)
		h.want(a.push("a3", "init"), resOK)
		h.tick(3)
		g.run("g1", 0)
		h.tick(1)
		g.run("g2", 4)
		a.read("r1")
		return h
	},

	// The packs that c1 replaced are old before the checkpoint that replaced
	// them is. g2 has read that checkpoint before, and g3 is on another pod.
	"gc deletes replaced packs": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, compact.RepackAt, "a1", "a2")
		a, g := h.pod("a"), h.newGC()
		h.want(a.push("a1", "init"), resOK)
		h.tick(2)
		h.want(h.compact("c1"), resOK)
		h.tick(3)
		g.run("g1", 0)
		h.want(a.push("a2", "init"), resOK)
		h.tick(1)
		g.run("g2", 2*(compact.RepackAt+1))
		h.newGC().run("g3", 0)
		h.pod("b").read("r1")
		return h
	},

	// While GC waits for its listing, a push and a compaction land and the window
	// passes. Nothing they wrote is in the manifest that GC read.
	"gc runs for longer than the window": func(t *testing.T) *conformance {
		t.Helper()
		h := newConformance(t, false, compact.RepackAt, "a1", "a2", "a3")
		a := h.pod("a")
		h.want(a.push("a1", "init", casRule(slowDown, 0, 4)), resUnknown)
		h.tick(4)
		h.newGC().run("g1", 3, before(aList, func() {
			h.want(a.push("a2", "init"), resOK)
			h.want(h.compact("c1"), resOK)
			h.tick(4)
		}))
		h.want(a.push("a3", "init"), resOK)
		a.read("r1")
		return h
	},

	// Every pod runs pushes and reads at once, while compactions run.
	"concurrent": func(t *testing.T) *conformance {
		t.Helper()
		const pods, workers, rounds = 2, 2, 2
		name := func(kind string, p, w, i int) string { return fmt.Sprintf("%s%d%d%d", kind, p, w, i) }
		names := make([]string, 0, pods*workers*rounds)
		for p := range pods {
			for w := range workers {
				for i := range rounds {
					names = append(names, name("p", p, w, i))
				}
			}
		}
		h := newConformance(t, false, compact.RepackAt-4, names...)
		faults := []faultproxy.Fault{faultproxy.DropResponse(), slowDown, faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed")}
		var wg sync.WaitGroup
		for p := range pods {
			pod := h.pod(string(rune('a' + p)))
			for w := range workers {
				wg.Go(func() {
					for i := range rounds {
						pod.push(name("p", p, w, i), "init", casRule(faults[(p+w+i)%len(faults)], i, 1))
						if p == 0 && w == 0 {
							wg.Go(func() { h.compact(fmt.Sprintf("c%d", i)) })
						}
						pod.read(name("r", p, w, i))
					}
				})
			}
		}
		wg.Wait()
		return h
	},
}

// crashed kills a pod while its CAS is held by f, and restarts it.
func crashed(t *testing.T, f faultproxy.Fault) *conformance {
	t.Helper()
	h := newConformance(t, false, 1, "a1", "a2", "b1")
	a, b := h.pod("a"), h.pod("b")
	a.read("r1")
	r := casRule(f, 0, 1)
	r.Held = a.kill
	h.want(a.push("a1", "init", r), resCrashed)
	a.restart()
	a.read("r2")
	h.want(b.push("b1", "init"), resOK)
	h.want(a.push("a2", "init"), resOK)
	a.read("r3")
	return h
}

// TestConformance checks histories of pushes, compactions, GC runs and cache
// reads against the TLA+ model. MARGIT_TLC_JAR is the path of TLC, which
// `just conformance` sets.
func TestConformance(t *testing.T) {
	jar := tlcJar(t)
	for name, record := range histories {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := record(t)
			if t.Failed() {
				return
			}
			if !checkTrace(t, jar, h.module(h.actors, h.requests)) {
				t.Fatalf("the model rejects the history in %s, see model/README.md", t.ArtifactDir())
			}
		})
	}
}

func tlcJar(t *testing.T) string {
	t.Helper()
	jar := os.Getenv("MARGIT_TLC_JAR")
	if jar == "" {
		t.Skip("MARGIT_TLC_JAR isn't set, run just conformance")
	}
	return jar
}

// nth returns the index of the nth request of actor with op, from 0. It returns
// -1 when there are fewer, and indexing with that fails the test.
func nth(rs []histRequest, actor, op string, n int) int {
	for i, r := range rs {
		if r.actor == actor && r.op == op {
			if n == 0 {
				return i
			}
			n--
		}
	}
	return -1
}

func without(rs []histRequest, i int) []histRequest { return slices.Delete(rs, i, i+1) }

// swap exchanges the times of two requests.
func swap(rs []histRequest, i, j int) []histRequest {
	a, b := &rs[i], &rs[j]
	a.start, a.end, b.start, b.end = b.start, b.end, a.start, a.end
	return rs
}

// editManifests edits a copy of every manifest that actor sends.
func editManifests(rs []histRequest, actor string, edit func(m *histManifest)) []histRequest {
	for i := range rs {
		if m := rs[i].manifest; m != nil && rs[i].actor == actor {
			c := *m
			c.refs, c.packs, c.entries = maps.Clone(m.refs), slices.Clone(m.packs), slices.Clone(m.entries)
			edit(&c)
			rs[i].manifest = &c
		}
	}
	return rs
}

func setResult(as []histActor, name, result string) {
	as[slices.IndexFunc(as, func(a histActor) bool { return a.name == name })].result = result
}

// lost returns the index of the first CAS that the store refused.
func lost(rs []histRequest) int {
	return slices.IndexFunc(rs, func(r histRequest) bool { return r.op == opCAS && r.store == http.StatusPreconditionFailed })
}

// TestConformanceRejects alters one step of an accepted history and checks
// that the model rejects each result, which shows that the check can fail.
func TestConformanceRejects(t *testing.T) {
	jar := tlcJar(t)
	recorded := map[string]*conformance{}
	for _, name := range []string{"resend", "retry on a newer manifest", "compaction", "compaction merges with a push", "compactions conflict", "reads wait for the cache", "stale reads queue for the lock", "a pod dies after its CAS landed", "gc deletes replaced packs", "gc runs for longer than the window"} {
		recorded[name] = histories[name](t)
	}
	if t.Failed() {
		return
	}

	type alter func(as []histActor, rs []histRequest) []histRequest
	tests := map[string]map[string]alter{
		"resend": {
			"a read-back that misses the commit": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "a1", opGetManifest, 2)].version = rs[nth(rs, "a1", opGetManifest, 0)].version
				return rs
			},
			"a resend without a read-back": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "a1", opGetManifest, 1))
			},
			"a manifest accepted without its head entry": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "a1", opGetEntry, 1))
			},
			"a commit without its entry": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "a1", opPutEntry, 0))
			},
			"a CAS before the entry": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "a1", opPutEntry, 0), nth(rs, "a1", opCAS, 0))
			},
			"an index before its pack": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "a1", opPutPack, 0), nth(rs, "a1", opPutIndex, 0))
			},
			"a push reported as a conflict": func(as []histActor, rs []histRequest) []histRequest {
				setResult(as, "a1", resConflict)
				return rs
			},
			"a manifest without the new pack": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "a1", func(m *histManifest) { m.packs = m.packs[:len(m.packs)-1] })
			},
			"a manifest without an old entry": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "a1", func(m *histManifest) { m.entries = m.entries[1:] })
			},
			"a manifest without the ref's move": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "a1", func(m *histManifest) { m.refs["a1"] = "init" })
			},
			"a state the entry doesn't sign": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "a1", func(m *histManifest) { m.signed = false })
			},
		},
		"retry on a newer manifest": {
			"two winners of one CAS": func(_ []histActor, rs []histRequest) []histRequest {
				r := &rs[lost(rs)]
				r.store, r.version = http.StatusOK, "second winner"
				return rs
			},
			"a retry on the old manifest": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "a1", opCAS, 1)].ifMatch = rs[nth(rs, "a1", opCAS, 0)].ifMatch
				return rs
			},
		},
		"compaction": {
			"a checkpoint without a folded entry": func(_ []histActor, rs []histRequest) []histRequest {
				r := &rs[nth(rs, "c1", opPutCheckpoint, 0)]
				c := *r.checkpoint
				c.entries = c.entries[1:]
				r.checkpoint = &c
				return rs
			},
			"a checkpoint without the previous one": func(_ []histActor, rs []histRequest) []histRequest {
				r := &rs[nth(rs, "c2", opPutCheckpoint, 0)]
				c := *r.checkpoint
				c.previous = ""
				r.checkpoint = &c
				return rs
			},
			"a checkpoint after the CAS": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "c1", opPutCheckpoint, 0), nth(rs, "c1", opCAS, 0))
			},
			"a compaction that drops its pack": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "c1", func(m *histManifest) { m.packs = nil })
			},
			"a merge of a pack it didn't read": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "c1", opGetPack, 0))
			},
			"a merge of a pack without its index": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "c1", opGetIndex, 0))
			},
			"a reconcile without a pack": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "r2", opGetPack, 0))
			},
			"a head entry that isn't in its checkpoint": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "r3", opGetEntry, 0)].key = rs[nth(rs, "a1", opGetEntry, 0)].key
				return rs
			},
		},
		"compaction merges with a push": {
			"a merge that drops the push": func(_ []histActor, rs []histRequest) []histRequest {
				return editManifests(rs, "c1", func(m *histManifest) { m.entries = nil })
			},
		},
		"compactions conflict": {
			"a lost compaction reported as done": func(as []histActor, rs []histRequest) []histRequest {
				setResult(as, "c1", resOK)
				return rs
			},
		},
		"reads wait for the cache": {
			"a stale result": func(as []histActor, rs []histRequest) []histRequest {
				i := slices.IndexFunc(as, func(a histActor) bool { return a.name == "r5" })
				as[i].served = rs[nth(rs, "r1", opGetManifest, 0)].version
				return rs
			},
			"a reconcile that keeps the old manifest": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "r4", opGetManifest, 1)].version = rs[nth(rs, "r1", opGetManifest, 0)].version
				return rs
			},
			"a read from the cache without a manifest": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "r3", opGetManifest, 0))
			},
		},
		"stale reads queue for the lock": {
			"a queued read that reconciles a current cache": func(_ []histActor, rs []histRequest) []histRequest {
				reader := "r2"
				if nth(rs, reader, opGetManifest, 1) >= 0 {
					reader = "r3"
				}
				var end time.Duration
				for _, r := range rs {
					end = max(end, r.end)
				}
				again := rs[nth(rs, reader, opGetManifest, 0)]
				again.start, again.end = end+time.Millisecond, end+2*time.Millisecond
				return append(rs, again)
			},
		},
		"a pod dies after its CAS landed": {
			"a crash without a restart": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "a", opRestart, 0))
			},
			"a restarted pod that trusts its old check": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "r2", opGetEntry, 0))
			},
		},
		"gc deletes replaced packs": {
			"a delete within the window": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "clock", opTick, 5))
			},
			"a delete of a live pack": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "g2", opDelete, 0)].key = rs[nth(rs, "c1", opPutPack, 0)].key
				return rs
			},
			"a delete of a committed entry": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "g2", opDelete, 0)].key = rs[nth(rs, "a1", opPutEntry, 0)].key
				return rs
			},
			"a delete of a checkpoint on the chain": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "g2", opDelete, 0)].key = rs[nth(rs, "c1", opPutCheckpoint, 0)].key
				return rs
			},
			"a delete before the walk": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "g1", opGetCheckpoint, 0))
			},
			"a run that skips the repository": func(_ []histActor, rs []histRequest) []histRequest {
				return slices.DeleteFunc(rs, func(r histRequest) bool { return r.actor == "g3" && r.op != opReadClock })
			},
			"a run that doesn't read the chain": func(_ []histActor, rs []histRequest) []histRequest {
				return without(rs, nth(rs, "g3", opGetCheckpoint, 0))
			},
			"a delete before the listing": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "g2", opList, 0), nth(rs, "g2", opDelete, 0))
			},
		},
		"gc runs for longer than the window": {
			"a clock read after the manifest": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "g1", opReadClock, 0), nth(rs, "g1", opGetManifest, 0))
			},
			"a listing before the manifest": func(_ []histActor, rs []histRequest) []histRequest {
				return swap(rs, nth(rs, "g1", opGetManifest, 0), nth(rs, "g1", opList, 0))
			},
			"a delete of what landed during the run": func(_ []histActor, rs []histRequest) []histRequest {
				rs[nth(rs, "g1", opDelete, 0)].key = rs[nth(rs, "a2", opPutEntry, 0)].key
				return rs
			},
		},
	}
	for history, alters := range tests {
		h := recorded[history]
		original := h.module(h.actors, h.requests)
		for name, alter := range alters {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				as, rs := slices.Clone(h.actors), slices.Clone(h.requests)
				rs = alter(as, rs)
				module := h.module(as, rs)
				if module == original {
					t.Fatal("the history is unchanged")
				}
				if checkTrace(t, jar, module) {
					t.Fatal("the model accepts the altered history")
				}
			})
		}
	}
}
