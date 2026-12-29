//go:build e2e

package compat

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// beforeReviewEnable is the release that reads and enforces review state, a ref policy
// and required checks, but can't create them. It is release N of
// docs/adr/0087-review-storage.md and release M of
// docs/adr/0098-required-status-checks.md, so it stays the same when previousRelease
// moves.
const beforeReviewEnable = "v0.1.0-rc.2"

// TestReviewAcrossReleases runs a pod of beforeReviewEnable and one of the current code
// on one bucket, where the current code enables review and requires an approval and a
// check. Each of them does the maintenance once.
func TestReviewAcrossReleases(t *testing.T) {
	older := install(t, beforeReviewEnable)
	current := buildCurrent(t)
	setStoreEnv(t)
	for name, olderMaintains := range map[string]bool{"older maintains": true, "current maintains": false} {
		// It changes the environment, which a parallel subtest can't do.
		x := newExternal(t)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			shareReview(t, x, older, current, olderMaintains)
		})
	}
}

// shareReview takes a pull request of alice from review enable to its merge, with each
// step on the release that has it or that reads what the other one wrote.
func shareReview(t *testing.T, x *external, olderBin, currentBin string, olderMaintains bool) {
	t.Helper()
	e := newEnv(t)

	// The marker file names the repository's ID, so the repository comes first.
	p := e.serve(olderBin)
	e.issueAdmin(olderBin)
	e.token = e.admin
	e.call(p, "POST", "/orgs", map[string]any{"name": "two"}, nil)
	e.call(p, "POST", "/orgs/two/repos", map[string]any{"name": "app"}, nil)
	e.push(p, "two")
	var r storageapiv1.Repository
	e.call(p, "GET", "/repos/two/app", nil, &r)
	var bootstrap []byte
	e.waitFor("the bootstrap pod's lease", time.Minute, func() bool {
		bootstrap = e.maintenanceHolder()
		return len(bootstrap) > 0
	})
	p.stop(t)

	m := move{repoID: r.Id}
	flags := e.enroll(currentBin, x, &m)
	bob := m
	_, bob.token = e.addPerson(currentBin, x, m.pin, "bob")

	bins := []string{olderBin, currentBin}
	if !olderMaintains {
		slices.Reverse(bins)
	}
	pods := make([]*pod, 2)
	pods[0] = e.serve(bins[0], flags...)
	maintainer := pods[0]

	// If the bootstrap pod failed to free the lease, it stays the holder until the lease
	// expires, and the second pod could then take it instead.
	e.waitFor("the first pod's lease", time.Minute, func() bool {
		holder := e.maintenanceHolder()
		return len(holder) > 0 && !bytes.Equal(holder, bootstrap)
	})
	pods[1] = e.serve(bins[1], flags...)
	if !olderMaintains {
		slices.Reverse(pods)
	}
	older, current := pods[0], pods[1]

	e.enableReview(currentBin, x, m)
	e.call(current, "PUT", "/repos/two/app/ref-policy", map[string]any{"revision": "", "rules": []any{map[string]any{
		"ref_raw": []byte("refs/heads/main"), "required_approvals": 1,
		"required_checks": []any{map[string]any{"context": checkName, "reporter": checkReporter}},
	}}}, nil)

	// An approval counts only if the push of each commit recorded a person's account.
	e.token = m.token
	e.propose(current, &m)
	e.refusesPush(older, m.source)
	e.refusesPush(current, m.source)
	e.open(current, x, &m)

	var ci storageapiv1.IssuedToken
	e.call(current, "POST", "/tokens", map[string]any{"name": "ci", "scopes": []string{"two/app:check"}, "ttl_seconds": 3600}, &ci)
	var result storageapiv1.CheckResult
	report := func(state storageapiv1.CheckState) {
		e.send(current, "POST /-/api/v1/repos/two/app/review/checks", ci.Token, storageapiv1.CheckReport{
			RepositoryId: m.repoID, Marker: reviewMarker, Commit: m.source, Context: checkName, State: state,
			Id: ulid.New(time.Now()), After: new(result.Seq),
		}, &result)
	}
	report(storageapiv1.CheckStatePending)
	e.refusesMerge(older, m, "has reported no success for the source commit")
	report(storageapiv1.CheckStateSuccess)
	e.refusesMerge(older, m, "requires 1 approvals, and 0 count")

	route := "pull-requests/" + m.merge.PullRequestId + "/versions/" + m.merge.VersionId + "/approvals"
	if status, body := e.review(older, bob, route, storageapiv1.ApproveRequest{
		RepositoryId: m.repoID, Marker: reviewMarker, OperationId: ulid.New(time.Now()), LatestWithdrawalSeq: new(uint64),
		SourceRefRaw: m.merge.SourceRefRaw, TargetRefRaw: m.merge.TargetRefRaw,
		SourceOid: m.source, TargetOid: m.target, MergeBase: m.merge.MergeBase,
	}); status != http.StatusOK {
		t.Fatalf("an approval on %s = %d %q, want 200", older.bin, status, body)
	}

	seq := e.completeReview(m.repoID)
	e.merges(older, m, seq)

	// The current code answers the same request from the receipt.
	e.merges(current, m, seq)

	for i := range compact.RepackAt {
		e.pushDev(pods[i%2])
	}
	e.waitFor("a compaction by "+maintainer.bin, 2*maintenance.SweepEvery, func() bool {
		return maintainer.logged(t, `"msg":"compacted"`) > 0
	})
	e.verifies(current)
	current.stop(t)

	e.pushDev(older)
	e.refusesPush(older, "HEAD")
	e.verifies(older)
	e.completeReview(m.repoID)
}

// maintenanceHolder returns the holder of the maintenance lease, which is empty if the
// lease is missing or free.
func (e *env) maintenanceHolder() []byte {
	e.Helper()
	if !e.exists(maintenance.LeaseKey) {
		return nil
	}
	l, err := lease.Decode(e.object(maintenance.LeaseKey))
	if err != nil {
		e.Fatal(err)
	}
	return l.GetHolder()
}

// enableReview runs review enable of bin, which needs the current code, on two/app.
func (e *env) enableReview(bin string, x *external, m move) {
	e.Helper()
	args := append([]string{
		"review", "enable", "-repo=two/app", "-trusted-key-ids=" + e.trusted, "-pin-file=" + m.pin,
		"-review-markers-file=" + m.markers, "-confirm-never-restored",
	}, x.oidcArgs()...)
	output(e.T, bin, e.storeArgs(append(args, x.archiveArgs()...)...)...)
}

// refusesMerge expects p to refuse the merge of m because of the ref policy, for reason.
func (e *env) refusesMerge(p *pod, m move, reason string) {
	e.Helper()
	if status, body := e.review(p, m, "merges", m.merge); status != http.StatusConflict || !strings.Contains(body, reason) {
		e.Fatalf("a merge into main on %s = %d %q, want 409 with %q", p.bin, status, body, reason)
	}
}

// pushDev pushes a new commit to the unprotected branch dev of two/app through p.
func (e *env) pushDev(p *pod) {
	e.Helper()
	mustGit(e.T, e.work, "commit", "-q", "--allow-empty", "-m", "change")
	mustGit(e.T, e.work, "push", "-q", e.url(p, "two"), "HEAD:refs/heads/dev")
}

// verifies clones two/app, which was compacted, through p. It expects p's verify to read
// a checkpoint, to know every entry and to find no problem.
func (e *env) verifies(p *pod) {
	e.Helper()
	e.clone(p, "two")
	var rep storageapiv1.VerifyReport
	e.call(p, "POST", "/repos/two/app/verify", nil, &rep)
	if len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		e.Errorf("verify on %s found %+v and stopped early: %t, want no problems and a whole replay", p.bin, rep.Problems, rep.ReplayStoppedAt != nil)
	}

	// Maintenance also logs a compaction that had nothing to do.
	if rep.Checkpoints == 0 {
		e.Errorf("verify on %s read no checkpoint, want one of the compaction", p.bin)
	}
}

// completeReview returns the seq of a repository's manifest. It expects version 4 and a
// review index without a gap, which a commit that left the index alone would open.
func (e *env) completeReview(repoID string) uint64 {
	e.Helper()
	snap, err := manifest.Read(e.Context(), e.store, repoID)
	if err != nil {
		e.Fatal(err)
	}
	got := snap.Manifest
	if got.GetSchemaVersion() != 4 || got.GetReview().GetThroughSeq() != got.GetSeq() {
		e.Fatalf("the manifest has version %d, seq %d and a review index up to %d, want version 4 and a complete index",
			got.GetSchemaVersion(), got.GetSeq(), got.GetReview().GetThroughSeq())
	}
	return got.GetSeq()
}
