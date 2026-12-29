//go:build e2e

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"google.golang.org/protobuf/proto"
)

// TestReviewRestore restores a manifest and a bucket from before and after review
// enable, as docs/adr/0087-review-storage.md describes it for the pods. Pushes must
// work under the restored- marker. Requests from before the restore and review enable
// must be refused and write nothing. The test doesn't rehearse the provider's
// confirmation.
func TestReviewRestore(t *testing.T) {
	isolate(t)
	const (
		approveOp  = "01JF00000000000000000000A1"
		withdrawOp = "01JF00000000000000000000A2"
		mergeOp    = "01JF00000000000000000000A3"
	)
	plain := newCrashSeed(t)
	plain.markers = writeFile(t, "markers.json", `{"`+plain.repoID+`": "`+crashMarker+`"}`)
	seed, alice, bob := plain.withAccounts(t)
	merge, cancellation := bob.settlements(seed, mergeOp)

	for name, tc := range map[string]struct{ bucket, enabled bool }{
		"manifest from before enabling": {},
		"manifest from after enabling":  {enabled: true},
		"bucket from before enabling":   {bucket: true},
		"bucket from after enabling":    {bucket: true, enabled: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// The pods of this test get a marker file of their own.
			s := *seed
			e := newCrashEnv(t, &s, "")
			backup := map[string][]byte{}
			keep := func(key string) bool { return !skipBackup(key) }
			if !tc.enabled {
				e.backup(backup, keep)
			}
			e.enable()
			e.checkExit("")
			e.pushAs(alice, e.second, s.next, "dev")
			reg := alice.first(&s)
			e.checkAnswer(e.reviewRequest(alice, e.second, reg.path, reg.body), reg.want)
			approval := bob.approve(&s, approveOp, 0, e.manifest().Manifest.GetSeq()+1)
			e.checkAnswer(e.send(approval, e.second), approval.want)
			if tc.enabled {
				// The index is complete and has the approval, so only the marker stops
				// the merge at first.
				e.backup(backup, keep)
			}
			withdrawal := bob.withdraw(&s, withdrawOp, approval.want.Seq+1)
			e.checkAnswer(e.send(withdrawal, e.second), withdrawal.want)

			e.secondPod.kill(t)
			s.markers = writeFile(t, "restored.json", `{"`+s.repoID+`": "restored-01JF000000000000000000000N"}`)
			if tc.bucket {
				s.objects = backup
				e = newCrashEnv(t, &s, "")
			} else {
				e.overwrite(manifest.Key(s.repoID), backup[manifest.Key(s.repoID)])
				e.startSecond()
			}
			restored := e.manifest().Manifest
			if got := restored.GetReview() != nil; got != tc.enabled {
				t.Fatalf("the restored manifest has review state %v, want some: %t", restored.GetReview(), tc.enabled)
			}

			refuses := func(step string) {
				t.Helper()
				start := time.Now()
				e.checkUnavailable(step, e.second, reg, approval, withdrawal)
				for _, m := range []settlement{merge, cancellation} {
					status, b, err := roundTrip(e.settle(m, e.second))
					if err != nil || status != http.StatusConflict || !strings.Contains(string(b), `"merge_refused"`) || !strings.Contains(string(b), "review is unavailable") {
						t.Fatalf("%s: %s: %d %s, %v, want 409 merge_refused because review is unavailable", step, m.route, status, b, err)
					}
				}
				e.checkNoNodeReads(step, start)
				e.enable()
				e.checkExit("a restored- marker can never enable review")
				e.checkNoWrites(start)
			}
			// pushed checks that n pushes committed since the restore and left the
			// review state as it was.
			pushed := func(n uint64, branch, commit string) {
				t.Helper()
				m := e.manifest().Manifest
				if e.ref(branch) != commit || m.GetSeq() != restored.GetSeq()+n || m.GetSchemaVersion() != restored.GetSchemaVersion() || !proto.Equal(m.GetReview(), restored.GetReview()) {
					t.Fatalf("%s is at %q, with version %d and review state %v at seq %d, want it at %s, with version %d and %v at %d",
						branch, e.ref(branch), m.GetSchemaVersion(), m.GetReview(), m.GetSeq(), commit, restored.GetSchemaVersion(), restored.GetReview(), restored.GetSeq()+n)
				}
			}

			refuses("restored")
			e.pushAs(bob, e.second, s.next, "again")
			pushed(1, "again", s.next)
			refuses("running pod after a push")

			e.secondPod.kill(t)
			e.startSecond()
			refuses("restarted pod")
			e.push(e.second, s.last)
			pushed(2, "main", s.last)
			e.clone(e.second, s.last)

			if !tc.enabled {
				// verify then expects a log and a manifest without review.
				s.markers = ""
				e.verify(s.last)
			}
		})
	}
}
