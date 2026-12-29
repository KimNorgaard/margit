package wal

import (
	"context"
	"errors"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// overlapPush prepares one attempt of a push by account to ref 1 on snap.
func overlapPush(ctx context.Context, t *testing.T, w *Writer, snap manifest.Snapshot, account string, r Review, reads *reviewReads) error { //nolint:revive // argument-limit: the arguments of prepareAttempt that vary.
	t.Helper()
	updates := []*margitv1.RefUpdate{moveRef(1)}
	next, err := apply(snap.Manifest, updates)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.prepareAttempt(ctx, Actor{AccountID: account}, reviewRepo, snap.Manifest, next, pushEntry(updates...), "", r, reads)
	return err
}

// introducing returns a Review whose search takes d and then gives commits and err.
func introducing(d time.Duration, commits []IntroducedCommit, err error) Review {
	return Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
		time.Sleep(d)
		return commits, err
	}}
}

// The root is read once, while the search for commits runs, also when there is no
// room to keep it for later attempts.
func TestOverlapReadsRootOnce(t *testing.T) {
	for name, size := range map[string]int{"room": 0, "full": maxReviewReads} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				root := snap.Manifest.GetReview().GetRoot().GetKey()
				s.Add(fake.Rule{Op: fake.OpGet, Key: root, Fault: fake.Delay(3 * time.Second)})
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				reads := &reviewReads{g: gets, size: size}
				r := Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
					synctest.Wait()
					if got := gets.take(); !maps.Equal(got, map[string]int{root: 1}) {
						t.Errorf("read %v during the search, want only the root", got)
					}
					time.Sleep(3 * time.Second)
					return []IntroducedCommit{{OID: newOID, Held: true}}, nil
				}}

				start := time.Now()
				if err := overlapPush(t.Context(), t, w, snap, alice, r, reads); err != nil {
					t.Fatal(err)
				}
				if d := time.Since(start); d != 3*time.Second {
					t.Errorf("prepared in %v, want 3s", d)
				}
				for key, n := range gets.take() {
					if key == root || n != 1 {
						t.Errorf("read %s %d times after the search", key, n)
					}
				}
				if reads.overflow != nil || reads.overflowSize != 0 || reads.lookingUp {
					t.Errorf("%d nodes over the limit kept, looking up %t", len(reads.overflow), reads.lookingUp)
				}
				if full := size != 0; full != (len(reads.nodes) == 0) {
					t.Errorf("%d nodes kept for later attempts", len(reads.nodes))
				}
			})
		})
	}
}

// If the search fails, its error wins, the read of the root is canceled and has
// ended, and nothing over the limit stays.
func TestOverlapSearchFails(t *testing.T) {
	errGit, errStore := errors.New("git failed"), errors.New("store is down")
	for name, tc := range map[string]struct {
		fault fake.Fault
		size  int
	}{
		"read waits":      {fault: fake.Delay(time.Minute)},
		"read failed":     {fault: fake.Fail(errStore)},
		"read ended":      {fault: fake.Delay(0)},
		"read ended full": {fault: fake.Delay(0), size: maxReviewReads},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Fault: tc.fault})
				reads := &reviewReads{g: s, size: tc.size}
				start := time.Now()
				err := overlapPush(t.Context(), t, w, snap, alice, introducing(time.Second, nil, errGit), reads)
				if !errors.Is(err, errGit) || errors.Is(err, errStore) || errors.Is(err, context.Canceled) {
					t.Errorf("prepareAttempt = %v, want only %v", err, errGit)
				}
				if d := time.Since(start); d != time.Second {
					t.Errorf("returned after %v, want 1s", d)
				}
				if reads.overflow != nil || reads.overflowSize != 0 || reads.lookingUp {
					t.Errorf("%d nodes over the limit kept, looking up %t", len(reads.overflow), reads.lookingUp)
				}
			})
		})
	}
}

// An unreadable root fails the attempt after one request. The errors that came
// before the read of the root when nothing overlapped still come first.
func TestOverlapRootFails(t *testing.T) {
	errStore := errors.New("store is down")
	held := []IntroducedCommit{{OID: newOID, Held: true}}
	for name, tc := range map[string]struct {
		fault   fake.Fault
		account string
		commits []IntroducedCommit
		want    error
	}{
		"store down":        {fake.Fail(errStore), alice, held, errStore},
		"no held commit":    {fake.Fail(errStore), alice, nil, errStore},
		"missing":           {fake.Fail(objectstore.ErrNotFound), alice, held, objectstore.ErrNotFound},
		"damaged":           {fake.Corrupt(), alice, held, reviewindex.ErrNode},
		"cut short":         {fake.Truncate(10), alice, held, reviewindex.ErrNode},
		"timeout":           {fake.Delay(time.Minute), alice, held, context.DeadlineExceeded},
		"malformed account": {fake.Fail(errStore), "alice", held, errReviewBatch},
		"too many commits":  {fake.Fail(errStore), alice, manyIntroduced(MaxIntroduced + 1), errReviewBatch},
		"repeated commit":   {fake.Fail(errStore), alice, []IntroducedCommit{{OID: newOID}, {OID: newOID}}, reviewindex.ErrKey},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				gets := &countedGets{Getter: s, gets: map[string]int{}}
				reads := &reviewReads{g: gets}
				s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/review/*", Times: 1, Fault: tc.fault})

				err := overlapPush(t.Context(), t, w, snap, tc.account, introducing(0, tc.commits, nil), reads)
				if !errors.Is(err, tc.want) || errors.Is(err, errStore) != errors.Is(tc.want, errStore) {
					t.Errorf("prepareAttempt = %v, want %v", err, tc.want)
				}
				root := map[string]int{snap.Manifest.GetReview().GetRoot().GetKey(): 1}
				if got := gets.take(); !maps.Equal(got, root) {
					t.Errorf("read %v, want the root once", got)
				}
				if len(reads.nodes)+len(reads.overflow) != 0 || reads.lookingUp {
					t.Errorf("%d nodes kept and %d over the limit, looking up %t, want none", len(reads.nodes), len(reads.overflow), reads.lookingUp)
				}

				// The next attempt reads the root again.
				if err := overlapPush(t.Context(), t, w, snap, alice, introducing(0, held, nil), reads); err != nil {
					t.Errorf("prepareAttempt after the error = %v", err)
				}
			})
		})
	}
}

// An attempt that is refused before it uses the root keeps nothing over the limit.
func TestOverlapRefusedReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		reads := &reviewReads{g: s, size: maxReviewReads}
		err := overlapPush(t.Context(), t, w, snap, "alice", introducing(0, nil, nil), reads)
		if !errors.Is(err, errReviewBatch) || reads.overflow != nil || reads.overflowSize != 0 {
			t.Errorf("prepareAttempt = %v with %d nodes over the limit, want %v and none", err, len(reads.overflow), errReviewBatch)
		}
	})
}

// A merge asks nothing for commits, so its root waits for the first lookup.
func TestOverlapNotForMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		gets := &countedGets{Getter: s, gets: map[string]int{}}
		e := pushEntry(moveRef(1))
		e.GetPush().Merge = &margitv1.MergeBinding{}
		b, err := w.batch(t.Context(), reviewRepo, snap.Manifest, e, Review{}, &reviewReads{g: gets})
		if err != nil || b.tree != nil || len(gets.take()) != 0 {
			t.Errorf("batch = %v, %v, want no read", b, err)
		}
	})
}
