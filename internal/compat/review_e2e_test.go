//go:build e2e

package compat

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// beforeReviewEnable is the release that reads and enforces review state, a ref policy
// and required checks, but can't create them. It is release N of
// docs/adr/0087-review-storage.md and release M of
// docs/adr/0098-required-status-checks.md. It is also release N of
// docs/adr/0114-version-five-review-hash.md, which commits to and compacts a version 5
// manifest but never introduces one. It stays the same when previousRelease moves.
const beforeReviewEnable = "v0.1.0-rc.2"

// TestReviewAcrossReleases runs a pod of beforeReviewEnable and one of the current code
// on one bucket, where the current code enables review and requires an approval and a
// check. Each of them does the maintenance once. Where the older one does, the current code
// then registers the first automatic version.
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
	if olderMaintains {
		e.automaticVersion(older, olderBin, currentBin, flags, m)
	}
}

// automaticVersion lets a pod of currentBin register the first automatic version of
// two/app, and older, a pod of olderBin that holds the maintenance lease, push and
// compact after that. flags are those of older, and m is a merged pull request. See
// docs/adr/0114-version-five-review-hash.md.
func (e *env) automaticVersion(older *pod, olderBin, currentBin string, flags []string, m move) {
	e.Helper()

	// The last of two equal flags counts, so only the client file differs from that of older.
	flags = append(slices.Clone(flags), e.clientsFlag(m, fmt.Sprintf(`, "automatic_versions": [%q]`, m.repoID)))
	e.refusesStart(olderBin, `"error":"-forge-clients-file: invalid forge clients: not a JSON object of the expected form"`, flags...)
	current := e.serve(currentBin, flags...)

	e.propose(current, &m)
	pullRequestID, firstID := ulid.New(time.Now()), ulid.New(time.Now())
	if status, body := e.review(current, m, "pull-requests", storageapiv1.RegisterPullRequestRequest{
		RepositoryId: m.repoID, Marker: reviewMarker, PullRequestId: pullRequestID, VersionId: firstID,
		SourceRefRaw: []byte("refs/heads/proposal"), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: m.source, TargetOid: m.target, MergeBase: m.target,
	}); status != http.StatusOK {
		e.Fatalf("register the pull request = %d %q, want 200", status, body)
	}
	mustGit(e.T, e.work, "commit", "-q", "--allow-empty", "-m", "move the source")
	mustGit(e.T, e.work, "push", "-q", e.url(older, "two"), "HEAD:refs/heads/proposal")

	// The move is the newest entry, and the manifest is still at version 4.
	seq := e.completeReview(m.repoID)
	want := storageapiv1.AutomaticVersion{
		RepositoryId: m.repoID, Marker: reviewMarker, PullRequestId: pullRequestID, VersionId: ulid.New(time.Now()), PreviousVersionId: firstID,
		SourceSeq: seq, SourceOid: mustGit(e.T, e.work, "rev-parse", "HEAD"), TargetOid: m.target, MergeBase: m.target,
	}
	e.registersAutomatic(current, m, want)
	seq++
	before := e.signedVersion5(m.repoID, seq).GetCheckpoint().GetKey()

	// The repository already has a checkpoint, so only a new one shows a compaction.
	const compacted = `"msg":"compacted"`
	compactions := older.logged(e.T, compacted)
	for range compact.RepackAt {
		e.pushDev(older)
		seq++
		e.signedVersion5(m.repoID, seq)
	}
	e.waitFor("a compaction of the version 5 manifest by "+older.bin, 2*maintenance.SweepEvery, func() bool {
		return older.logged(e.T, compacted) > compactions && e.signedVersion5(m.repoID, seq).GetCheckpoint().GetKey() != before
	})
	if n := current.logged(e.T, compacted); n != 0 {
		e.Errorf("%s compacted %d times, want only %s to compact", current.bin, n, older.bin)
	}
	e.refusesPush(older, "HEAD")

	// The same request gets the first answer from the index and commits nothing.
	e.verifies(current)
	e.registersAutomatic(current, m, want)
	e.signedVersion5(m.repoID, seq)

	e.pushDev(current)
	seq++
	e.signedVersion5(m.repoID, seq)
	e.verifies(older)
}

// refusesStart expects a pod of bin with the extra flags in args to exit because of
// reason.
func (e *env) refusesStart(bin, reason string, args ...string) {
	e.Helper()
	ctx, cancel := context.WithTimeout(e.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, e.podArgs(e.TempDir(), args...)...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(string(out), reason) {
		e.Fatalf("serve of %s: %v, want exit status 1 with %s\n%s", bin, err, reason, out)
	}
}

// registersAutomatic sends the request for the automatic version want to p with only the
// credential of the forge client of m, and expects want as the answer.
func (e *env) registersAutomatic(p *pod, m move, want storageapiv1.AutomaticVersion) {
	e.Helper()
	b, err := json.Marshal(storageapiv1.RegisterAutomaticVersionRequest{
		RepositoryId: want.RepositoryId, Marker: want.Marker, VersionId: want.VersionId,
		PreviousVersionId: want.PreviousVersionId, SourceSeq: want.SourceSeq,
	})
	if err != nil {
		e.Fatal(err)
	}
	status, body := e.post(p, "/-/api/v1/repos/two/app/review/pull-requests/"+want.PullRequestId+"/automatic-versions",
		http.Header{forgeclient.Header: {m.forge}, "Content-Type": {"application/json"}}, b)
	if status != http.StatusOK {
		e.Fatalf("an automatic version on %s = %d %q, want 200", p.bin, status, body)
	}
	var got storageapiv1.AutomaticVersion
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		e.Fatal(err)
	}
	if got != want {
		e.Fatalf("the automatic version on %s is %+v, want %+v", p.bin, got, want)
	}
}

// signedVersion5 returns a repository's manifest. It expects version 5 at seq, a review
// index without a gap, and a head entry that signs the review hash of version 5.
func (e *env) signedVersion5(repoID string, seq uint64) *margitv1.Manifest {
	e.Helper()

	// A guard skips the head entry of a manifest that it has accepted before. It finds the
	// entry in the checkpoints too.
	snap, err := wal.NewGuard(e.store, signing.NewVerifier(e.store, strings.Split(e.trusted, ","), nil)).Read(e.Context(), repoID)
	if err != nil {
		e.Fatal(err)
	}
	got := snap.Manifest
	if got.GetSchemaVersion() != 5 || got.GetSeq() != seq || got.GetReview().GetThroughSeq() != seq {
		e.Fatalf("the manifest has version %d, seq %d and a review index up to %d, want version 5 and both at %d",
			got.GetSchemaVersion(), got.GetSeq(), got.GetReview().GetThroughSeq(), seq)
	}
	return got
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
