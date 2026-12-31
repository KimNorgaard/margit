package wal_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// rival commits another write on s before each of the writer's first times
// manifest Puts, so the writer's CAS loses. It counts the writer's manifest
// Puts.
type rival struct {
	writerStore
	s     *fake.Store
	t     *testing.T
	times int
	write func(t *testing.T, s *fake.Store)

	mu  sync.Mutex
	cas int
}

func (r *rival) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == manifest.Key(repo) {
		r.mu.Lock()
		r.cas++
		fire := r.cas <= r.times
		r.mu.Unlock()
		if fire {
			r.write(r.t, r.s)
		}
	}
	return r.writerStore.Put(ctx, key, body, size, cond)
}

// read returns the stored manifest.
func read(t *testing.T, s objectstore.Getter) manifest.Snapshot {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// pushRef moves ref from old to oidC on s, as another pod would.
func pushRef(ref, old string) func(*testing.T, *fake.Store) {
	return func(t *testing.T, s *fake.Store) {
		t.Helper()
		u := []*margitv1.RefUpdate{{Ref: []byte(ref), OldOid: old, NewOid: oidC}}
		if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, read(t, s), u, nil, nil); err != nil {
			t.Fatalf("rival push: %v", err)
		}
	}
}

// rewrite rewrites the manifest at the same seq, as a compaction does.
func rewrite(t *testing.T, s *fake.Store) {
	t.Helper()
	snap := read(t, s)
	m := proto.CloneOf(snap.Manifest)
	m.WriterToken = []byte(rand.Text())
	put(t, s, m, objectstore.IfMatch(snap.Version))
}

func refsOf(m *margitv1.Manifest) map[string]string {
	refs := map[string]string{}
	for _, r := range m.GetRefs() {
		refs[string(r.GetName())] = r.GetOid()
	}
	return refs
}

func noRecheck(context.Context, *margitv1.Manifest, *margitv1.Manifest) error { return nil }

func TestPushRetry(t *testing.T) {
	const account = "01JF0000000000000000000004"
	errRecheck := errors.New("recheck refused")
	for name, tc := range map[string]struct {
		write   func(*testing.T, *fake.Store)
		updates []*margitv1.RefUpdate
		recheck wal.Recheck
		// want is the refs after the push, nil when it conflicts.
		want map[string]string
		seq  uint64
	}{
		"other ref": {
			write: pushRef("refs/heads/dev", ""), recheck: noRecheck,
			want: map[string]string{"refs/heads/main": oidB, "refs/heads/dev": oidC}, seq: 3,
		},
		"compaction": {
			write: rewrite, recheck: noRecheck,
			want: map[string]string{"refs/heads/main": oidB}, seq: 2,
		},
		"default branch": {
			write: func(t *testing.T, s *fake.Store) {
				t.Helper()
				pushRef("refs/heads/dev", "")(t, s)
				if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).SetDefaultBranch(t.Context(), wal.Actor{}, repo, read(t, s), []byte("refs/heads/dev")); err != nil {
					t.Fatal(err)
				}
			},
			recheck: noRecheck,
			want:    map[string]string{"refs/heads/main": oidB, "refs/heads/dev": oidC}, seq: 4,
		},
		"same ref": {write: pushRef("refs/heads/main", oidA), recheck: noRecheck},
		"recheck refuses": {
			write: rewrite, recheck: func(context.Context, *margitv1.Manifest, *margitv1.Manifest) error { return errRecheck },
		},
		"no recheck": {write: rewrite},
		"directory/file": {
			write:   pushRef("refs/heads/dev", ""),
			updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev/x"), NewOid: oidB}},
			recheck: noRecheck,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			r := &rival{writerStore: s, s: s, t: t, times: 1, write: tc.write}
			pack := fakePack("")
			updates := tc.updates
			if updates == nil {
				updates = move(oidA, oidB)
			}
			got, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{AccountID: account}, repo, snap, updates, pack, tc.recheck)
			if tc.want == nil {
				if !errors.Is(err, wal.ErrConflict) || errors.Is(err, wal.ErrStale) || errors.Is(err, errRecheck) {
					t.Fatalf("got %v, want ErrConflict alone", err)
				}
				if name == "recheck refuses" && !strings.Contains(err.Error(), errRecheck.Error()) {
					t.Fatalf("got %v, want the recheck's text", err)
				}
				if refs := refsOf(read(t, s).Manifest); refs["refs/heads/main"] == oidB || refs["refs/heads/dev/x"] != "" {
					t.Fatalf("the push landed: %v", refs)
				}
				return
			}
			if err != nil {
				t.Fatalf("Push: %v", err)
			}
			stored := read(t, s)
			if got.Version != stored.Version || !proto.Equal(got.Manifest, stored.Manifest) {
				t.Fatalf("returned %v, store has %v", got.Manifest, stored.Manifest)
			}
			if refs := refsOf(stored.Manifest); !maps.Equal(refs, tc.want) || stored.Manifest.GetSeq() != tc.seq {
				t.Fatalf("refs %v at seq %d, want %v at seq %d", refs, stored.Manifest.GetSeq(), tc.want, tc.seq)
			}
			verify(t, s)
			state := stateHash(t, stored.Manifest)
			_, e := entryAt(t, s)
			if !bytes.Equal(e.GetStateSha384(), state) {
				t.Fatalf("entry signs state %x, manifest has %x", e.GetStateSha384(), state)
			}
			if e.GetActorAccountId() != account {
				t.Fatalf("retried entry signs account %q, want %q", e.GetActorAccountId(), account)
			}

			// The pack was uploaded once, and the first attempt's entry is an
			// orphan under its own key.
			var packs, entries int
			for _, k := range keys(t, s) {
				switch {
				case strings.HasSuffix(k, ".pack"):
					packs++
				case strings.Contains(k, "/wal/"):
					entries++
				}
			}
			// Each case leaves one entry per seq, setup's included, and the
			// orphan.
			if packs != 1 || entries != int(tc.seq)+1 {
				t.Fatalf("%d packs and %d entries in the bucket, want 1 and %d", packs, entries, tc.seq+1)
			}
		})
	}
}

// TestPushRetryBounds checks that Push gives up after five retries, and
// starts no retry once ten seconds have passed since its first entry upload.
// The clock steps once each for the upload, the CAS and the two checks.
func TestPushRetryBounds(t *testing.T) {
	for name, tc := range map[string]struct {
		clock func() time.Time
		cas   int
	}{
		"retries":     {clock: clock, cas: 6},
		"ten seconds": {clock: stepClock(5 * time.Second), cas: 1},
		"just inside": {clock: stepClock(10 * time.Second / 3), cas: 2},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			r := &rival{writerStore: s, s: s, t: t, times: math.MaxInt, write: rewrite}
			_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), tc.clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, noRecheck)
			if !errors.Is(err, wal.ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			if r.cas != tc.cas {
				t.Fatalf("%d CAS requests, want %d", r.cas, tc.cas)
			}
		})
	}
}

// TestPushRetrySlowRecheck checks that a recheck which uses up the ten seconds
// since the first entry upload, or the caller's deadline, ends the push as a conflict
// before it signs another entry.
func TestPushRetrySlowRecheck(t *testing.T) {
	for name, tc := range map[string]struct {
		recheck, deadline time.Duration
		cas               int
	}{
		"just inside": {recheck: 10*time.Second - time.Nanosecond, deadline: time.Hour, cas: 2},
		"ten seconds": {recheck: 10 * time.Second, deadline: time.Hour, cas: 1},
		"deadline":    {recheck: 5 * time.Second, deadline: 5 * time.Second, cas: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				r := &rival{writerStore: s, s: s, t: t, times: math.MaxInt, write: rewrite}
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				want := time.Now().Add(min(tc.deadline, 10*time.Second))
				slow := func(rctx context.Context, _, _ *margitv1.Manifest) error {
					if got, ok := rctx.Deadline(); !ok || !got.Equal(want) {
						t.Errorf("recheck deadline = %v, want %v", got, want)
					}
					time.Sleep(tc.recheck)
					synctest.Wait()
					return nil
				}
				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), time.Now).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, slow)
				if !errors.Is(err, wal.ErrConflict) {
					t.Errorf("got %v, want ErrConflict", err)
				}

				// One entry is setup's.
				entries := -1
				for _, k := range keys(t, s) {
					if strings.Contains(k, "/wal/") {
						entries++
					}
				}
				if r.cas != tc.cas || entries != tc.cas {
					t.Errorf("%d CAS requests and %d entries, want %d of each", r.cas, entries, tc.cas)
				}
			})
		})
	}
}

// TestPushRetrySlowUpload checks that the ten seconds include the first entry
// upload, and not only the time since the first CAS.
func TestPushRetrySlowUpload(t *testing.T) {
	for name, tc := range map[string]struct {
		cas  time.Duration
		want int
	}{
		"just inside": {cas: 2*time.Second - time.Nanosecond, want: 2},
		"ten seconds": {cas: 2 * time.Second, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				r := &rival{writerStore: s, s: s, t: t, times: 1, write: func(t *testing.T, s *fake.Store) {
					t.Helper()
					rewrite(t, s)
					s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Delay(tc.cas)})
				}}
				s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/wal/*", Times: 1, Fault: fake.Delay(8 * time.Second)})
				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), time.Now).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, noRecheck)
				if conflict := errors.Is(err, wal.ErrConflict); conflict != (tc.want == 1) || !conflict && err != nil {
					t.Errorf("Push = %v after %d CASes", err, r.cas)
				}
				if r.cas != tc.want {
					t.Errorf("%d CAS requests, want %d", r.cas, tc.want)
				}
			})
		})
	}
}

// TestPushRetryForged checks that a CAS retry onto a forged manifest is
// refused before it signs an entry, and that the refusal isn't read again.
func TestPushRetryForged(t *testing.T) {
	for name, tc := range map[string]struct {
		forged func(t *testing.T, s *fake.Store)
		// entries counts setup's, the first attempt's and the forger's.
		entries int
	}{
		"changed ref": {entries: 2, forged: func(t *testing.T, s *fake.Store) {
			t.Helper()
			forge(t, s, func(m *margitv1.Manifest) { m.Seq = 2; m.Refs[0].Oid = oidC })
		}},
		"review state removed": {entries: 3, forged: forgeEntry(signReview)},
		"ref policy removed":   {entries: 3, forged: forgeEntry(signRefPolicy)},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			r := &rival{writerStore: s, s: s, t: t, times: 1, write: tc.forged}
			var gets atomic.Int32
			g := guard(t, getterFunc(func(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
				if key == manifest.Key(repo) {
					gets.Add(1)
				}
				return s.Get(ctx, key, v)
			}))
			_, err := wal.NewWriter(r, g, signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, noRecheck)
			if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, wal.ErrStateRefused) {
				t.Fatalf("got %v, want ErrUnknownOutcome and ErrStateRefused", err)
			}
			if gets.Load() != 1 {
				t.Fatalf("%d manifest reads, want one", gets.Load())
			}
			var entries int
			for _, k := range keys(t, s) {
				if strings.Contains(k, "/wal/") {
					entries++
				}
			}
			if entries != tc.entries {
				t.Fatalf("%d entries in the bucket, want %d", entries, tc.entries)
			}
		})
	}
}

// forgeEntry commits a signed entry with sign's hash on a manifest that lacks what
// the hash covers.
func forgeEntry(sign func(e *margitv1.Entry)) func(t *testing.T, s *fake.Store) {
	return func(t *testing.T, s *fake.Store) {
		t.Helper()
		forge(t, s, func(m *margitv1.Manifest) {
			m.Seq = 2
			e := &margitv1.Entry{Seq: 2, RepoId: repo, StateSha384: stateHash(t, m)}
			sign(e)
			b, err := wal.Encode(e, signingtest.Signer())
			if err != nil {
				t.Fatal(err)
			}
			m.Entries = append(m.GetEntries(), putEntry(t, s, 2, b))
		})
	}
}

// TestPushRetryUnknownOutcome checks that an unknown outcome is never retried.
func TestPushRetryUnknownOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		called := false
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil,
			func(context.Context, *margitv1.Manifest, *margitv1.Manifest) error { called = true; return nil })
		if !errors.Is(err, wal.ErrUnknownOutcome) || called {
			t.Fatalf("got %v, recheck called %v, want ErrUnknownOutcome without a recheck", err, called)
		}
	})
}

// TestCrashRetry stops a push at each Put of its retry: the entry and the
// manifest. Afterwards the bucket must show the push applied whole or not at
// all, next to the rival's push, and a new writer must be able to push on top.
func TestCrashRetry(t *testing.T) {
	// Pack data, pack index, entry and the CAS that loses come first.
	const putsBefore = 4
	steps := []string{"entry", "manifest"}
	for i, step := range steps {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s applied=%v", step, applied), func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				cs := &crashStore{Store: s, n: putsBefore + i + 1, applied: applied}
				r := &rival{writerStore: cs, s: s, t: t, times: 1, write: pushRef("refs/heads/dev", "")}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cs.cancel = cancel
				_, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB),
					fakePack(""), noRecheck)

				casSent := step == "manifest"
				if err == nil || errors.Is(err, wal.ErrUnknownOutcome) != casSent {
					t.Fatalf("Push: %v, want ErrUnknownOutcome only after the retry's CAS was sent", err)
				}
				cs.checkCrash(t, step, err)
				want := oidA
				if casSent && applied {
					want = oidB
				}
				if got := verify(t, s); got != want {
					t.Fatalf("after the crash main is at %s, want %s", got, want)
				}
				if dev := refsOf(read(t, s).Manifest)["refs/heads/dev"]; dev != oidC {
					t.Fatalf("dev at %q, want the rival's %s", dev, oidC)
				}

				if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, read(t, s), move(want, oidC), nil, nil); err != nil {
					t.Fatalf("push after the crash: %v", err)
				}
				if got := verify(t, s); got != oidC {
					t.Fatalf("after recovery main is at %s, want %s", got, oidC)
				}
			})
		}
	}
}

// multiIn is a read of every ref, or a push that moves ref from old to new.
type multiIn struct {
	read          bool
	ref, old, new string
}

// multiOut is the refs a read saw, or the result of a push.
type multiOut struct {
	refs   string
	result string
}

// encodeRefs writes refs as a comparable model state.
func encodeRefs(refs map[string]string) string {
	names := make([]string, 0, len(refs))
	for n := range refs {
		names = append(names, n)
	}
	slices.Sort(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n + "=" + refs[n] + ";")
	}
	return b.String()
}

func decodeRefs(s string) map[string]string {
	refs := map[string]string{}
	for kv := range strings.SplitSeq(strings.TrimSuffix(s, ";"), ";") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			refs[k] = v
		}
	}
	return refs
}

// multiModel is a ref map with a compare-and-set per push. A push that
// conflicts never lands, but with retries it may conflict while its ref
// still matches, because the retries ran out.
var multiModel = porcupine.Model{
	Init: func() any { return encodeRefs(map[string]string{"refs/heads/main": oidA}) },
	Step: func(state, in, out any) (bool, any) {
		s, sok := state.(string)
		i, iok := in.(multiIn)
		o, ook := out.(multiOut)
		if !sok || !iok || !ook {
			return false, state
		}
		if i.read {
			return o.refs == s, s
		}
		refs := decodeRefs(s)
		matches := refs[i.ref] == i.old
		refs[i.ref] = i.new
		switch o.result {
		case resOK:
			return matches, encodeRefs(refs)
		case resConflict, resFailed:
			return true, s
		default:
			if matches {
				return true, encodeRefs(refs)
			}
			return true, s
		}
	},
	DescribeOperation: func(in, out any) string {
		i, iok := in.(multiIn)
		o, ook := out.(multiOut)
		if !iok || !ook {
			return fmt.Sprintf("%v -> %v", in, out)
		}
		if i.read {
			return "read -> " + o.refs
		}
		return fmt.Sprintf("push %s %s->%s: %s", i.ref, short(i.old), short(i.new), o.result)
	},
}

func addOp(h *history, op porcupine.Operation) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ops = append(h.ops, op)
}

// TestLinearizableRetry runs writers that push with retries, alternately to
// their own ref and to main, with faults on the entry upload and the manifest
// CAS, and checks the history against a ref map with a compare-and-set per push.
// The history starts with a forced conflict on main, because the schedule may
// give the writers none.
func TestLinearizableRetry(t *testing.T) {
	const writers, pushes = 6, 12
	s := fake.New(nil)
	snap := setup(t, s)
	h := &history{start: time.Now()}
	counts := map[string]int{}

	// The rival commits to main inside the push's call, before its CAS. No fault
	// rule exists yet, so none can hit either push or lose a Skip to them.
	r := &rival{writerStore: s, s: s, t: t, times: 1, write: func(t *testing.T, s *fake.Store) {
		t.Helper()
		call := h.now()
		pushRef("refs/heads/main", oidA)(t, s)
		// Left out of counts, so the check for commits still needs a writer's.
		addOp(h, porcupine.Operation{ClientId: 1, Input: multiIn{ref: "refs/heads/main", old: oidA, new: oidC}, Output: multiOut{result: resOK}, Call: call, Return: h.now()})
	}}
	call := h.now()
	if _, err := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(oidB), noRecheck); !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("push against a rival: %v, want ErrConflict", err)
	}
	addOp(h, porcupine.Operation{ClientId: 0, Input: multiIn{ref: "refs/heads/main", old: oidA, new: oidB}, Output: multiOut{result: resConflict}, Call: call, Return: h.now()})
	counts[resConflict]++

	chain(s, fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Cond: fake.CondIfMatch, Skip: 3}, 4,
		fake.DropResponse(),
		fake.FailAfter(objectstore.ErrPreconditionFailed),
		fake.FailAfter(objectstore.ErrUnknownOutcome),
		fake.Fail(objectstore.ErrUnknownOutcome),
		fake.DelayReply(time.Hour),
		fake.Delay(time.Hour),
	)
	// Outlasts the push during its entry upload, with and without the entry
	// landing.
	chain(s, fake.Rule{Op: fake.OpPut, Key: "repos/*/wal/*", Skip: 10}, 1,
		fake.DelayReply(time.Hour),
		fake.Delay(time.Hour),
	)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for c := range writers {
		wg.Go(func() {
			w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), time.Now)
			own := fmt.Sprintf("refs/heads/w%d", c)
			for i := range pushes {
				call := h.now()
				snap, err := manifest.Read(context.Background(), s, repo)
				if err != nil {
					t.Errorf("read: %v", err)
					return
				}
				refs := refsOf(snap.Manifest)
				addOp(h, porcupine.Operation{ClientId: c, Input: multiIn{read: true}, Output: multiOut{refs: encodeRefs(refs)}, Call: call, Return: h.now()})

				ref := own
				if i%2 == 1 {
					ref = "refs/heads/main"
				}
				next := fmt.Sprintf("%020d%020d", c+1, i+1)
				call = h.now()
				ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
				u := []*margitv1.RefUpdate{{Ref: []byte(ref), OldOid: refs[ref], NewOid: next}}
				_, err = w.Push(ctx, wal.Actor{}, repo, snap, u, fakePack(next), noRecheck)
				cancel()
				ret := h.now()
				var res string
				switch {
				case err == nil:
					res = resOK
				case errors.Is(err, wal.ErrConflict):
					res = resConflict
				case errors.Is(err, wal.ErrUnknownOutcome):
					res, ret = resUnknown, math.MaxInt64
				case errors.Is(err, context.DeadlineExceeded):
					// The push stopped in an upload, so it must have no effect.
					res = resFailed
				default:
					t.Errorf("push: %v", err)
					return
				}
				addOp(h, porcupine.Operation{ClientId: c, Input: multiIn{ref: ref, old: refs[ref], new: next}, Output: multiOut{result: res}, Call: call, Return: ret})
				mu.Lock()
				counts[res]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	call = h.now()
	verify(t, s)
	addOp(h, porcupine.Operation{ClientId: writers, Input: multiIn{read: true}, Output: multiOut{refs: encodeRefs(refsOf(read(t, s).Manifest))}, Call: call, Return: h.now()})

	res, info := porcupine.CheckOperationsVerbose(multiModel, h.ops, time.Minute)
	if res != porcupine.Ok {
		path := t.ArtifactDir() + "/history.html"
		if err := porcupine.VisualizePath(multiModel, info, path); err == nil {
			t.Logf("history written to %s", path)
		}
		t.Fatalf("history is %s, results %v", res, counts)
	}
	t.Logf("results %v", counts)
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 || counts[resFailed] == 0 {
		t.Fatalf("results %v, want commits, conflicts, unknown outcomes and failed uploads", counts)
	}
}
