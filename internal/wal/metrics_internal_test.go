package wal

import (
	"slices"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Every body has an operation that starts at 0, so none adds a series of its own.
func TestCASOperation(t *testing.T) {
	seen := map[string]bool{}
	for want, entries := range map[string][]*margitv1.Entry{
		"create_repository":  {{Body: &margitv1.Entry_CreateRepository{}}},
		"push":               {{Body: &margitv1.Entry_Push{Push: &margitv1.Push{}}}},
		"merge":              {{Body: &margitv1.Entry_Push{Push: &margitv1.Push{Merge: &margitv1.MergeBinding{}}}}},
		"merge_cancellation": {{Body: &margitv1.Entry_CancelMerge{}}},
		"registration": {
			{Body: &margitv1.Entry_RegisterPullRequest{}}, {Body: &margitv1.Entry_RegisterVersion{}}, {Body: &margitv1.Entry_RegisterAutomaticVersion{}},
		},
		"approval":     {{Body: &margitv1.Entry_Approve{}}},
		"withdrawal":   {{Body: &margitv1.Entry_Withdraw{}}},
		"check_report": {{Body: &margitv1.Entry_ReportCheck{}}},
		"settings": {
			{Body: &margitv1.Entry_SetDefaultBranch{}},
			{Body: &margitv1.Entry_SetVisibility{}},
			{Body: &margitv1.Entry_SetRefPolicy{}},
			{Body: &margitv1.Entry_EnableReview{}},
		},
	} {
		seen[want] = true
		for _, e := range entries {
			if got := casOperation(e); got != want || !slices.Contains(casOperations, got) {
				t.Errorf("%T: operation %s, want %s", e.GetBody(), got, want)
			}
		}
	}
	if len(seen) != len(casOperations) {
		t.Errorf("%d operations have a body, want %d", len(seen), len(casOperations))
	}
}

func TestPublishedDenied(t *testing.T) {
	w := &Writer{publishSeconds: metrics.NewRegistry().Histogram("publish", "Publish.", metrics.DefBuckets, "result")}
	w.published(&publication{upload: time.Now()}, ErrManifestTooLarge)
	if n := w.publishSeconds.Count("denied"); n != 1 {
		t.Errorf("%d denied publications, want 1", n)
	}
}
