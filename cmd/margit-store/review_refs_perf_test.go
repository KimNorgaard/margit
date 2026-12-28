//go:build e2e && perf

package main

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refTips returns the object that each ref in m is at.
func refTips(m *margitv1.Manifest) map[string]string {
	tips := make(map[string]string, len(m.GetRefs()))
	for _, r := range m.GetRefs() {
		tips[string(r.GetName())] = r.GetOid()
	}
	return tips
}

// One push creates 5,000 branches at a commit that the repository already reaches,
// in the repository that TestPerfReview starts from.
func TestPerfReviewRefs(t *testing.T) {
	const (
		introducers = 100_000
		branches    = 5000
		format      = "refs/heads/many-%04d"
	)
	r := newReviewPerf(t, introducers, 0)

	// Compaction and GC would add their store requests to those of the one push.
	holdMaintenance(t, r.store)
	r.proxy, r.purl = startLatencyProxy(t, s3Endpoint(), storeDelay(t))
	r.startPod(r.podFlags...)
	r.warm()

	// main dates from before review was enabled, so its commit has no introducer
	// record. If the push counted it as introduced, checkIndex would find new ones.
	oid := r.requests.ref("main")
	if oid == "" {
		t.Fatal("the repository has no main")
	}
	before := r.requests.manifest().Manifest
	want, created := refTips(before), make(map[string]string, branches)
	records := reviewRecords(t, r.store, r.seed.repoID, before)
	for i := range branches {
		ref := fmt.Sprintf(format, i)
		want[ref], created[ref] = oid, oid
		key, err := reviewindex.RefKey([]byte(ref))
		if err != nil {
			t.Fatal(err)
		}
		records[string(key)] = &margitv1.ReviewRecord{Key: key, Seq: before.GetSeq() + 1}
	}
	if n := len(before.GetRefs()) + branches; len(want) != n {
		t.Fatalf("%d refs expected after the push, want %d, so some branches exist already", len(want), n)
	}

	push := r.branchPush(oid, format, branches)
	requests, start := r.proxy.total(), time.Now()
	mustGit(t, r.seed.work, push...)
	took := time.Since(start)
	requests = r.proxy.total() - requests

	after := r.requests.manifest().Manifest
	if after.GetSeq() != before.GetSeq()+1 {
		t.Fatalf("the manifest went from seq %d to %d, want one commit", before.GetSeq(), after.GetSeq())
	}
	if got := refTips(after); !maps.Equal(got, want) {
		t.Fatalf("the manifest has %d refs that differ from the %d expected", len(got), len(want))
	}

	_, entry, err := wal.Read(t.Context(), r.store, signing.NewVerifier(r.store, trustedIDs(t), nil), r.seed.repoID, r.requests.entryAt(after.GetSeq()))
	if err != nil {
		t.Fatal(err)
	}
	updates := entry.GetPush().GetUpdates()
	if entry.GetSeq() != after.GetSeq() || len(updates) != branches || entry.GetPush().GetPack() != nil {
		t.Fatalf("the entry has seq %d, %d ref updates and pack %v, want %d, %d and none", entry.GetSeq(), len(updates), entry.GetPush().GetPack(), after.GetSeq(), branches)
	}
	got := make(map[string]string, branches)
	for _, u := range updates {
		if u.GetOldOid() != "" {
			t.Fatalf("the entry moves %s from %s, want a new ref", u.GetRef(), u.GetOldOid())
		}
		got[string(u.GetRef())] = u.GetNewOid()
	}
	if !maps.Equal(got, created) {
		t.Fatalf("the entry creates %d refs that differ from the %d pushed", len(got), len(created))
	}

	r.checkIndex(introducers+1, reviewPullRequests)
	if got := reviewRecords(t, r.store, r.seed.repoID, after); !sameReviewRecords(got, records) {
		t.Fatalf("the index has %d records that differ from the %d expected, the old ones unchanged and one at seq %d for each new ref", len(got), len(records), after.GetSeq())
	}

	t.Logf("store delay %s", storeDelay(t))
	t.Logf("| New refs | New commits | Refs after the push | Push ms | Store requests |")
	t.Logf("|---|---|---|---|---|")
	t.Logf("| %d | 0 | %d | %s | %d |", branches, len(want), ms(took), requests)
}
