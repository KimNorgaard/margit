package wal_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const enableMarker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

// enabler returns the writer of a new process over s, with marker for repo.
func enabler(t *testing.T, s writerStore, marker string) (*wal.Guard, *wal.Writer) {
	t.Helper()
	g := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	return g, wal.NewWriter(s, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: marker})
}

// setupRefs is setup with n refs besides main at seq 2.
func setupRefs(t *testing.T, s *fake.Store, n int) manifest.Snapshot {
	t.Helper()
	snap := setup(t, s)
	if n == 0 {
		return snap
	}
	updates := make([]*margitv1.RefUpdate, n)
	for i := range updates {
		updates[i] = &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/heads/%d", i), NewOid: oidA}
	}
	_, w := enabler(t, s, "")
	snap, err := w.Push(t.Context(), wal.Actor{}, repo, snap, updates, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// checkEnabled checks with a new guard that review is enabled at seq: the version,
// the signed state, and an index with one record for each ref and nothing else.
func checkEnabled(t *testing.T, s *fake.Store, seq uint64, version uint32) *margitv1.Manifest {
	t.Helper()
	g, _ := enabler(t, s, enableMarker)
	snap, err := g.Read(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	m := snap.Manifest
	r := m.GetReview()
	if m.GetSeq() != seq || m.GetSchemaVersion() != version || r.GetMarker() != enableMarker || r.GetThroughSeq() != seq {
		t.Fatalf("seq %d in version %d with review state %v, want a complete index at seq %d in version %d", m.GetSeq(), m.GetSchemaVersion(), r, seq, version)
	}

	// Walk checks every node against its reference, which indexRecords doesn't.
	if err := reviewindex.Walk(t.Context(), s, reviewindex.Tree{RepoID: repo, ManifestVersion: version, Review: r}, func(string) error { return nil }); err != nil {
		t.Fatalf("index: %v", err)
	}
	want := map[string]uint64{}
	for _, ref := range m.GetRefs() {
		want[string(refKey(t, ref.GetName()))] = seq
	}
	if got := indexRecords(t, s, r.GetRoot()); !maps.Equal(got, want) {
		t.Fatalf("index has the records %x, want only a ref record at seq %d for each of %d refs", got, seq, len(want))
	}
	return m
}

func TestWriterEnableReview(t *testing.T) {
	for name, tc := range map[string]struct {
		refs    int
		policy  bool
		seq     uint64
		version uint32
	}{
		"version 2":         {seq: 2, version: manifest.ReviewSchemaVersion},
		"several leaves":    {refs: 1000, seq: 3, version: manifest.ReviewSchemaVersion},
		"with a ref policy": {policy: true, seq: 3, version: manifest.RefPolicySchemaVersion},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			snap := setupRefs(t, s, tc.refs)
			if tc.policy {
				snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"})
			}
			before := proto.CloneOf(snap.Manifest)

			_, w := enabler(t, s, enableMarker)
			got, err := w.EnableReview(t.Context(), wal.Actor{Subject: "operator"}, repo, snap)
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(snap.Manifest, before) {
				t.Error("the snapshot changed")
			}
			m := checkEnabled(t, s, tc.seq, tc.version)
			if !proto.Equal(m, got.Manifest) || !proto.Equal(m.GetRefPolicy(), before.GetRefPolicy()) || len(m.GetRefs()) != len(before.GetRefs()) {
				t.Errorf("stored %v, returned %v, want the refs and the policy of %v", m, got.Manifest, before)
			}
			_, e := entryAt(t, s)
			if e.GetEnableReview().GetMarker() != enableMarker || e.GetActor() != "operator" || e.GetActorAccountId() != "" || (len(e.GetRefPolicySha384()) > 0) != tc.policy {
				t.Errorf("entry %v, want EnableReview by the operator", e)
			}

			// A push by the next process advances the index.
			g, w := enabler(t, s, enableMarker)
			cur, err := g.Read(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			pushed, err := w.PushReview(t.Context(), wal.Actor{}, repo, cur, move(oidA, oidB), nil, nil, wal.Review{
				Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
					return []wal.IntroducedCommit{{OID: oidB}}, nil
				},
			})
			if err != nil || pushed.Manifest.GetReview().GetThroughSeq() != tc.seq+1 {
				t.Errorf("push after enabling: review state %v, %v, want through_seq %d", pushed.Manifest.GetReview(), err, tc.seq+1)
			}
		})
	}
}

// A new repository has no refs, so its index is an empty leaf.
func TestWriterEnableReviewNoRefs(t *testing.T) {
	s := fake.New(time.Now)
	_, w := enabler(t, s, enableMarker)
	snap, err := w.Create(t.Context(), wal.Actor{}, repo, "acme", "app", mainBranch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); err != nil {
		t.Fatal(err)
	}
	checkEnabled(t, s, 2, manifest.ReviewSchemaVersion)
}

// Every refusal comes before the first upload.
func TestWriterEnableReviewRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		marker string
		change func(t *testing.T, s *fake.Store, snap manifest.Snapshot) manifest.Snapshot
		want   error
	}{
		"no marker":        {want: wal.ErrReviewUnavailable},
		"restored marker":  {marker: "restored-01ARYZ6S41TSV4RRFFQ69G5FAV", want: wal.ErrReviewUnavailable},
		"malformed marker": {marker: "initial-1", want: wal.ErrReviewUnavailable},
		"enabled": {marker: enableMarker, want: wal.ErrReviewEnabled, change: func(t *testing.T, s *fake.Store, _ manifest.Snapshot) manifest.Snapshot {
			t.Helper()
			return waltest.EnableReview(t, s, signingtest.Signer(), repo, enableMarker)
		}},
		"enabled with another marker": {marker: enableMarker, want: wal.ErrReviewEnabled, change: func(t *testing.T, s *fake.Store, _ manifest.Snapshot) manifest.Snapshot {
			t.Helper()
			return waltest.EnableReview(t, s, signingtest.Signer(), repo, "initial-01ARYZ6S41TSV4RRFFQ69G5FAW")
		}},
		"no version": {marker: enableMarker, want: objectstore.ErrInvalidCondition, change: func(_ *testing.T, _ *fake.Store, snap manifest.Snapshot) manifest.Snapshot {
			snap.Version = ""
			return snap
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(time.Now)
			snap := setup(t, s)
			if tc.change != nil {
				snap = tc.change(t, s, snap)
			}
			before := keys(t, s)
			_, w := enabler(t, s, tc.marker)
			if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); !errors.Is(err, tc.want) {
				t.Errorf("EnableReview = %v, want %v", err, tc.want)
			}
			if after := keys(t, s); !slices.Equal(after, before) {
				t.Errorf("objects %q, want %q", after, before)
			}
		})
	}
}

// A lost reply to the CAS is a success once the read-back finds the entry.
func TestWriterEnableReviewLostReply(t *testing.T) {
	s := fake.New(time.Now)
	snap := setup(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.DropResponse()})
	_, w := enabler(t, s, enableMarker)
	if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); err != nil {
		t.Fatal(err)
	}
	checkEnabled(t, s, 2, manifest.ReviewSchemaVersion)
}

// The loser of a race with a push commits nothing, whichever of them it is.
func TestWriterEnableReviewRace(t *testing.T) {
	s := fake.New(time.Now)
	snap := setup(t, s)
	_, w := enabler(t, s, enableMarker)
	if _, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); !errors.Is(err, wal.ErrConflict) {
		t.Fatalf("EnableReview after a push = %v, want ErrConflict", err)
	}
	if m, _ := entryAt(t, s); m.GetReview() != nil || m.GetSchemaVersion() != manifest.SchemaVersion || m.GetSeq() != 2 {
		t.Fatalf("manifest %v, want that of the push", m)
	}

	// Its ref records come from the manifest it replaces, so it starts again.
	g, w := enabler(t, s, enableMarker)
	snap, err := g.Read(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidB, oidC), nil, nil); !errors.Is(err, wal.ErrConflict) {
		t.Errorf("Push on the manifest from before enabling = %v, want ErrConflict", err)
	}
	checkEnabled(t, s, 3, manifest.ReviewSchemaVersion)
}

// A process that dies at any write leaves the repository as it was, or with review
// enabled if the CAS landed. The next process then enables it or finds it enabled.
func TestWriterEnableReviewCrash(t *testing.T) {
	const refs = 1000
	total := func() int {
		s := fake.New(time.Now)
		snap := setupRefs(t, s, refs)
		before := len(keys(t, s))
		_, w := enabler(t, s, enableMarker)
		if _, err := w.EnableReview(t.Context(), wal.Actor{}, repo, snap); err != nil {
			t.Fatal(err)
		}

		// The CAS replaces an object.
		return len(keys(t, s)) - before + 1
	}()
	if total < 5 {
		t.Fatalf("%d writes, want several nodes, the entry and the CAS", total)
	}
	for n := 1; n <= total; n++ {
		for _, applied := range []bool{false, true} {
			t.Run(fmt.Sprintf("write %d applied %t", n, applied), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := fake.New(time.Now)
					snap := setupRefs(t, s, refs)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					c := &crashStore{Store: s, n: n, applied: applied, cancel: cancel}
					_, w := enabler(t, c, enableMarker)
					_, err := w.EnableReview(ctx, wal.Actor{}, repo, snap)
					want := "/review/"
					switch n {
					case total - 1:
						want = "/wal/"
					case total:
						want = "/manifest"
					}
					if err == nil || !strings.Contains(c.key, want) {
						t.Fatalf("EnableReview = %v, crashed at %q, want a crash at a key with %s", err, c.key, want)
					}

					landed := n == total && applied
					if got := errors.Is(err, wal.ErrUnknownOutcome); got != (n == total) {
						t.Errorf("EnableReview = %v, want an unknown outcome: %t", err, n == total)
					}
					g, w := enabler(t, s, enableMarker)
					cur, err := g.Read(t.Context(), repo)
					if err != nil {
						t.Fatal(err)
					}
					if (cur.Manifest.GetReview() != nil) != landed || !landed && cur.Version != snap.Version {
						t.Fatalf("manifest %s has review state %v, want it: %t", cur.Version, cur.Manifest.GetReview(), landed)
					}
					_, err = w.EnableReview(t.Context(), wal.Actor{}, repo, cur)
					if landed != errors.Is(err, wal.ErrReviewEnabled) || !landed && err != nil {
						t.Errorf("second EnableReview = %v, want ErrReviewEnabled: %t", err, landed)
					}
					checkEnabled(t, s, 3, manifest.ReviewSchemaVersion)
				})
			})
		}
	}
}

// raceStore is one client's view of a store that others use too. Every request takes
// a random time, and some manifest CAS requests get no reply before the client gives
// up. Those land first, never, or after the client has gone.
type raceStore struct {
	*fake.Store

	// Three of odds manifest CAS requests get no reply.
	odds int

	mu  sync.Mutex
	rnd *rand.Rand
}

func (s *raceStore) intN(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rnd.IntN(n)
}

func (s *raceStore) wait(limit int) { time.Sleep(time.Duration(1+s.intN(limit)) * time.Millisecond) }

func (s *raceStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	s.wait(10)
	return s.Store.Get(ctx, key, v)
}

func (s *raceStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.wait(10)
	put := func() (objectstore.Version, error) {
		return s.Store.Put(context.WithoutCancel(ctx), key, body, size, cond)
	}
	fault := s.intN(s.odds)
	if key != manifest.Key(repo) || fault > 2 {
		return put()
	}
	switch fault {
	case 0:
		_, _ = put()
	case 1:
		go func() {
			<-ctx.Done()
			s.wait(200)
			_, _ = put()
		}()
	}
	<-ctx.Done()
	return "", objectstore.ErrUnknownOutcome
}

// enableState is what a manifest says about main and review.
type enableState struct {
	seq     uint64
	main    string
	enabled bool
}

func enableStateOf(m *margitv1.Manifest) enableState {
	return enableState{m.GetSeq(), refOf(m), m.GetReview() != nil}
}

// enableOp is a read, or a commit on the manifest at seq. A push moves main from old
// to next, and next is the subject of an enable, so it names each commit in the log.
type enableOp struct {
	read, enable, retry bool
	seq                 uint64
	old, next           string
}

// enableResult is what a read saw, or the result of a commit.
type enableResult struct {
	state  enableState
	result string
}

// enableModel has one state for the whole manifest. A commit that lands replaces the
// manifest it was built on. Only a push that may retry can land on a later one, and
// only if main hasn't moved.
var enableModel = porcupine.Model{
	Init: func() any { return enableState{seq: 1, main: oidA} },
	Step: func(state, in, out any) (bool, any) {
		s, sok := state.(enableState)
		i, iok := in.(enableOp)
		o, ook := out.(enableResult)
		if !sok || !iok || !ook {
			return false, state
		}
		switch {
		case i.read:
			return o.state == s, s
		case o.result == resConflict:
			return s.seq != i.seq, s
		case i.enable:
			return s.seq == i.seq && !s.enabled, enableState{s.seq + 1, s.main, true}
		default:
			return s.main == i.old && (i.retry || s.seq == i.seq), enableState{s.seq + 1, i.next, s.enabled}
		}
	},
}

// Pushes and two enables run at once, with lost replies and late requests. Every
// result must fit one order of the commits, exactly one enable commits, and the index
// has a record for every push after it, also for one that started before it.
func TestWriterEnableReviewLinearizable(t *testing.T) {
	counts := map[string]int{}
	var mu sync.Mutex
	t.Run("seeds", func(t *testing.T) {
		for seed := range uint64(100) {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				got := raceEnable(t, seed)
				mu.Lock()
				defer mu.Unlock()
				for k, n := range got {
					counts[k] += n
				}
			})
		}
	})
	if t.Failed() {
		return
	}
	t.Logf("results %v", counts)
	wantCounts(t, counts, "enable "+resOK, "enable "+resConflict, "enable unknown, landed true", "enable unknown, landed false",
		"enable lost to an enable", "push lost to an enable", "push retried on an enable")
}

// raceEnable runs one history of TestWriterEnableReviewLinearizable, checks it and
// returns the count of each result.
func raceEnable(t *testing.T, seed uint64) map[string]int {
	t.Helper()
	const pushers, pushes, enablers = 3, 5, 2
	counts := map[string]int{}
	s := fake.New(time.Now)
	var first *margitv1.Manifest
	var ops []porcupine.Operation
	synctest.Test(t, func(t *testing.T) {
		first = setup(t, s).Manifest
		start := time.Now()
		var mu sync.Mutex
		add := func(c int, in enableOp, out enableResult, call time.Duration) {
			ret := time.Since(start).Nanoseconds()
			if out.result == resUnknown {
				ret = math.MaxInt64
			}
			mu.Lock()
			defer mu.Unlock()
			ops = append(ops, porcupine.Operation{ClientId: c, Input: in, Output: out, Call: call.Nanoseconds(), Return: ret})
		}

		// client returns the store, the writer and the recorded manifest read of a new
		// process, and commit runs and records one commit.
		client := func(c, odds int) (*raceStore, *wal.Writer, func() manifest.Snapshot) {
			rs := &raceStore{Store: s, odds: odds, rnd: rand.New(rand.NewPCG(seed, uint64(c)))} // #nosec G404 G115 -- A test needs repeatable delays.
			g := guard(t, rs)
			w := wal.NewWriter(rs, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repo: obsMarker})
			return rs, w, func() manifest.Snapshot {
				call := time.Since(start)
				snap, err := g.Read(context.Background(), repo)
				if err != nil {
					t.Errorf("read: %v", err)
					return manifest.Snapshot{}
				}
				add(c, enableOp{read: true}, enableResult{state: enableStateOf(snap.Manifest)}, call)
				return snap
			}
		}
		commit := func(c int, in enableOp, f func(ctx context.Context) error) {
			call := time.Since(start)
			ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
			defer cancel()
			res := resOK
			switch err := f(ctx); {
			case err == nil:
			case errors.Is(err, wal.ErrConflict):
				res = resConflict
			case errors.Is(err, wal.ErrUnknownOutcome):
				res = resUnknown
			case errors.Is(err, context.DeadlineExceeded):
				res = resFailed
			default:
				t.Errorf("commit: %v", err)
				res = resFailed
			}
			add(c, in, enableResult{result: res}, call)
		}

		var wg sync.WaitGroup
		for c := range pushers {
			wg.Go(func() {
				rs, w, read := client(c, 12)
				for i := range pushes {
					rs.wait(100)
					snap := read()
					if snap.Manifest == nil {
						return
					}
					in := enableOp{retry: c > 0, seq: snap.Manifest.GetSeq(), old: refOf(snap.Manifest), next: fmt.Sprintf("%020d%020d", c+1, i+1)}
					var recheck wal.Recheck
					if in.retry {
						recheck = noRecheck
					}
					commit(c, in, func(ctx context.Context) error {
						_, err := w.PushReview(ctx, wal.Actor{AccountID: fmt.Sprintf("01JF%022d", c+1)}, repo, snap, move(in.old, in.next), nil, recheck, wal.Review{
							Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
								return []wal.IntroducedCommit{{OID: in.next}}, nil
							},
						})
						return err
					})
				}
			})
		}
		for c := pushers; c < pushers+enablers; c++ {
			wg.Go(func() {
				rs, w, read := client(c, 6)
				rs.wait(200)
				for i := 0; ; i++ {
					snap := read()
					if snap.Manifest == nil || snap.Manifest.GetReview() != nil {
						return
					}
					in := enableOp{enable: true, seq: snap.Manifest.GetSeq(), next: fmt.Sprintf("enable-%d-%d", c, i)}
					commit(c, in, func(ctx context.Context) error {
						_, err := w.EnableReview(ctx, wal.Actor{Subject: in.next}, repo, snap)
						return err
					})
				}
			})
		}
		wg.Wait()

		// Every late request has landed or failed by then. verifyIndex needs a push
		// after the enable, which the last one makes sure of.
		time.Sleep(time.Minute)
		g, w := enabler(t, s, obsMarker)
		call := time.Since(start)
		snap, err := g.Read(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		add(pushers+enablers, enableOp{read: true}, enableResult{state: enableStateOf(snap.Manifest)}, call)
		last := strings.Repeat("9", 40)
		if _, err := w.PushReview(t.Context(), wal.Actor{AccountID: fmt.Sprintf("01JF%022d", pushers+1)}, repo, snap, move(refOf(snap.Manifest), last), nil, nil, wal.Review{
			Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
				return []wal.IntroducedCommit{{OID: last}}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}
	})
	if t.Failed() {
		t.FailNow()
	}

	// landed holds the seq of each commit in the log.
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	landed := map[string]uint64{}
	var enabledAt []uint64
	for _, e := range committed(t, s, snap.Manifest) {
		if e.GetEnableReview() != nil {
			landed[e.GetActor()] = e.GetSeq()
			enabledAt = append(enabledAt, e.GetSeq())
		}
		for _, u := range e.GetPush().GetUpdates() {
			landed[u.GetNewOid()] = e.GetSeq()
		}
	}
	if len(enabledAt) != 1 {
		t.Fatalf("enables at %d, want exactly one", enabledAt)
	}
	base := proto.CloneOf(first)
	base.Seq = enabledAt[0]
	verifyIndex(t, s, base)

	// A commit that never landed and gave no conflict has no effect in the model.
	var history []porcupine.Operation
	for _, op := range ops {
		in, iok := op.Input.(enableOp)
		out, ook := op.Output.(enableResult)
		if !iok || !ook {
			t.Fatalf("operation %v", op)
		}
		if in.read {
			history = append(history, op)
			continue
		}
		at, ok := landed[in.next]
		if out.result != resUnknown && ok != (out.result == resOK) {
			t.Errorf("%+v is %s, but in the log = %t", in, out.result, ok)
		}
		if ok || out.result == resConflict {
			history = append(history, op)
		}

		kind := "push "
		if in.enable {
			kind = "enable "
		}
		if out.result == resUnknown {
			counts[fmt.Sprintf("%sunknown, landed %t", kind, ok)]++
			continue
		}
		counts[kind+out.result]++
		if out.result == resConflict && in.seq+1 == enabledAt[0] {
			counts[kind+"lost to an enable"]++
		}
		if ok && !in.enable && in.seq < enabledAt[0] && at > enabledAt[0] {
			counts["push retried on an enable"]++
		}
	}
	if res := porcupine.CheckOperationsTimeout(enableModel, history, time.Minute); res != porcupine.Ok {
		t.Fatalf("history is %s: %+v", res, history)
	}
	return counts
}
