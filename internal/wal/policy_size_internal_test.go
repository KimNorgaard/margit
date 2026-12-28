package wal

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// sizedRules protect a branch that no merge of these tests moves.
func sizedRules() []*margitv1.RefPolicyRule {
	return []*margitv1.RefPolicyRule{{Ref: refName(5), RequiredApprovals: 1}}
}

// setSizedRules sets sizedRules and expects the revision of a repository without a policy.
func setSizedRules(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
	return w.SetRefPolicy(ctx, Actor{}, reviewRepo, snap, "", sizedRules())
}

// checkPolicyRefused checks that set on snap gives want, and nothing else that a caller
// tells apart, and sends nothing, not even the entry.
func checkPolicyRefused(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot, set commitFunc, want error) { //nolint:revive // argument-limit: the pod, what it sends and the answer.
	t.Helper()
	s.puts = map[string]int{}
	before, entries := storedManifest(t, s), len(snap.Manifest.GetEntries())
	_, err := set(t.Context(), w, snap)
	if (err == nil) != (want == nil) || want == ErrManifestTooLarge && err != want { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, want %v", err, want)
	}
	for _, e := range []error{ErrManifestTooLarge, ErrConflict, ErrUnknownOutcome, manifest.ErrRefPolicy} {
		if errors.Is(err, e) != errors.Is(want, e) {
			t.Errorf("got %v, want %v", err, want)
		}
	}
	if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) || len(snap.Manifest.GetEntries()) != entries {
		t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
	}
}

// checkPolicySet sets sizedRules on snap and checks the stored result.
func checkPolicySet(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot) manifest.Snapshot {
	t.Helper()
	got, err := setSizedRules(t.Context(), w, snap)
	if err != nil {
		t.Fatal(err)
	}
	checkStoredManifest(t, s, got)
	if !proto.Equal(&margitv1.RefPolicy{Rules: got.Manifest.GetRefPolicy().GetRules()}, &margitv1.RefPolicy{Rules: sizedRules()}) {
		t.Errorf("policy %v, want %v", got.Manifest.GetRefPolicy(), sizedRules())
	}
	return got
}

// A ref policy may bring the manifest to exactly the cap and not a byte past it. At the
// cap, the answers that need no write stay the same, and equal rules under the current
// revision are refused too, because each of them would add an entry.
func TestSetRefPolicyManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, setSizedRules)
		s, w, snap := sizedSnapshot(t, fits)
		full := checkPolicySet(t, s, w, snap)
		if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
			t.Fatalf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
		}

		checkPolicyRefused(t, s, w, full, setSizedRules, nil)
		set := func(expected string, rules []*margitv1.RefPolicyRule) commitFunc {
			return func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
				return w.SetRefPolicy(ctx, Actor{}, reviewRepo, snap, expected, rules)
			}
		}
		current := full.Manifest.GetRefPolicy().GetRevision()
		checkPolicyRefused(t, s, w, full, set(current, sizedRules()), ErrManifestTooLarge)
		checkPolicyRefused(t, s, w, full, set("", nil), ErrConflict)
		checkPolicyRefused(t, s, w, full, set(current, []*margitv1.RefPolicyRule{{Ref: []byte("refs/tags/v1")}}), manifest.ErrRefPolicy)

		for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
			s, w, snap := sizedSnapshot(t, size)
			for range 2 {
				checkPolicyRefused(t, s, w, snap, setSizedRules, ErrManifestTooLarge)
			}

			// The identical request commits once there is room.
			checkPolicySet(t, s, w, compaction(t, s))
		}
	})
}

// Above the cap, a policy commits if the rules it removes take more bytes than its entry
// adds.
func TestSetRefPolicyShrinksManifest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, tc := range map[string]struct {
			pad  int
			want error
		}{"long rule": {1000, nil}, "short rule": {10, ErrManifestTooLarge}} {
			s, w, snap := sizedSnapshot(t, 100_000)
			m := proto.CloneOf(snap.Manifest)
			m.SchemaVersion = manifest.RefPolicySchemaVersion
			m.RefPolicy = &margitv1.RefPolicy{Revision: laterID, Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/" + strings.Repeat("r", tc.pad))}}}
			resize(t, m, MaxManifestSize+5000)
			snap = storeReview(t, s.Store, m)
			empty := func(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
				return w.SetRefPolicy(ctx, Actor{}, reviewRepo, snap, laterID, nil)
			}
			if tc.want != nil {
				checkPolicyRefused(t, s, w, snap, empty, tc.want)
				continue
			}
			got, err := empty(t.Context(), w, snap)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			checkStoredManifest(t, s, got)
			if n := len(storedManifest(t, s)); n <= MaxManifestSize || n >= MaxManifestSize+5000 {
				t.Errorf("%s: stored %d bytes, want fewer than before and still above the cap", name, n)
			}
		}
	})
}

// A lost CAS is a conflict, also if the winner filled the manifest, and the next call
// measures the manifest that won.
func TestSetRefPolicyManifestSizeAfterConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, setSizedRules)
		for name, tc := range map[string]struct {
			write func(t *testing.T, s *casStore) manifest.Snapshot
			full  bool
		}{"filled": {fill, true}, "compacted": {compaction, false}} {
			for _, lost := range []bool{false, true} {
				s, w, snap := sizedSnapshot(t, fits)
				var newer manifest.Snapshot
				s.before = func(n int) {
					if n != 1 {
						return
					}
					newer = tc.write(t, s)
					if lost {
						// Added after the winner's write, which would meet it otherwise.
						s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
					}
				}
				if _, err := setSizedRules(t.Context(), w, snap); !errors.Is(err, ErrConflict) || errors.Is(err, ErrManifestTooLarge) || errors.Is(err, ErrUnknownOutcome) {
					t.Fatalf("%s, reply lost %t: %v, want ErrConflict", name, lost, err)
				}
				if tc.full {
					checkPolicyRefused(t, s, w, newer, setSizedRules, ErrManifestTooLarge)
				} else {
					checkPolicySet(t, s, w, newer)
				}
			}
		}
	})
}

// A policy that brought the manifest to the cap and lost its reply is found, at once or
// by the identical request, and is never refused for the size.
func TestSetRefPolicyLostReplyAtManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, setSizedRules)
		for _, down := range []bool{false, true} {
			s, w, snap := sizedSnapshot(t, fits)
			gets := &downGets{Getter: s}
			w.guard.g = gets
			s.before = func(int) { gets.down = down }
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
			_, err := setSizedRules(t.Context(), w, snap)
			gets.down = false
			if !down && err != nil || down && (!errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge)) || s.n != 1 {
				t.Fatalf("read-back fails %t: %v after %d CAS requests", down, err, s.n)
			}
			if n := len(storedManifest(t, s)); n != MaxManifestSize {
				t.Fatalf("stored %d bytes, want %d", n, MaxManifestSize)
			}
			checkPolicyRefused(t, s, w, current(t, s), setSizedRules, nil)
		}
	})
}

// While the outcome is unknown, the writer reports only that, also when another write
// filled the manifest. A CAS that is still on its way can't land after that write.
func TestSetRefPolicyUnknownAtManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, setSizedRules)
		s, w, snap := sizedSnapshot(t, fits)
		gets := &downGets{Getter: s}
		w.guard.g = gets
		var newer manifest.Snapshot
		s.before = func(int) { newer, gets.down = fill(t, s), true }
		if _, err := setSizedRules(t.Context(), w, snap); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || errors.Is(err, ErrConflict) || s.n != 1 {
			t.Fatalf("got %v after %d CAS requests, want only ErrUnknownOutcome after one", err, s.n)
		}
		gets.down, s.before = false, nil
		checkPolicyRefused(t, s, w, newer, setSizedRules, ErrManifestTooLarge)

		s, w, snap = sizedSnapshot(t, fits)
		s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: casResends + 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		if _, err := setSizedRules(t.Context(), w, snap); !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrManifestTooLarge) || s.n != casResends+1 {
			t.Fatalf("got %v after %d CAS requests, want ErrUnknownOutcome after %d", err, s.n, casResends+1)
		}
		held, cond := s.body, s.cond
		newer = fill(t, s)
		checkPolicyRefused(t, s, w, newer, setSizedRules, ErrManifestTooLarge)
		if _, err := s.Store.Put(t.Context(), manifest.Key(reviewRepo), bytes.NewReader(held), int64(len(held)), cond); !errors.Is(err, objectstore.ErrPreconditionFailed) {
			t.Errorf("the held CAS = %v, want ErrPreconditionFailed", err)
		}
	})
}

// A policy and a merge or its cancellation fit the manifest alone but not together. The
// one that loses the CAS gets a conflict, and is then refused for the size.
func TestSetRefPolicyRacesMergeAtManifestSize(t *testing.T) {
	for name, op := range forgeOps() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fits := MaxManifestSize - max(growth(t, setSizedRules), forgeGrowth(t, op.send))

				// other is a pod whose writes don't pass s.before.
				s, w, snap := sizedSnapshot(t, fits)
				other := newPod(t, s.slowStore)
				s.before = func(n int) {
					if n == 1 {
						mustSend(t, op.send, other, snap)
					}
				}
				if _, err := setSizedRules(t.Context(), w, snap); !errors.Is(err, ErrConflict) {
					t.Fatalf("policy after the %s: %v, want ErrConflict", name, err)
				}
				checkPolicyRefused(t, s, w, current(t, s), setSizedRules, ErrManifestTooLarge)
				checkMoved(t, s, snap, name == "merge")

				s, w, snap = sizedSnapshot(t, fits)
				other = newPod(t, s.slowStore)
				s.before = func(n int) {
					if n == 1 {
						if _, err := setSizedRules(t.Context(), other, snap); err != nil {
							t.Error(err)
						}
					}
				}
				if _, err := op.send(t.Context(), w, snap, sizedMerge()); !errors.Is(err, ErrConflict) {
					t.Fatalf("%s after the policy: %v, want ErrConflict", name, err)
				}
				checkForgeTooLarge(t, s, w, current(t, s), op.send)
				checkMoved(t, s, snap, false)
			})
		})
	}
}
