//go:build e2e

package compat

import (
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// beforeVersion3 is a release that reads only manifests of versions 1 and 2, so it
// also comes before the first that enforces required checks. It stays the same when
// previousRelease moves to one that reads versions 3 and 4.
const beforeVersion3 = "v0.1.0-rc.1"

// This release reads schema 4 but predates SSH signer pins (ADR 0134).
// Keep it fixed when previousRelease changes.
const beforeRequiredSSHSigners = "v0.1.0-rc.3"

const reviewMarker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"

// The only check that the protected branch requires.
const (
	checkName     = "ci/build"
	checkReporter = "serviceaccount:ci"
)

// TestOlderReleaseRefuses checks that a pod of a release before manifest
// versions 3 and 4 neither serves nor changes a repository that has one, while
// the current code reads it. With required checks, that includes a push to and a
// merge into the protected branch. See docs/adr/0087-review-storage.md,
// docs/adr/0093-ref-policy.md and docs/adr/0098-required-status-checks.md.
func TestOlderReleaseRefuses(t *testing.T) {
	older := install(t, beforeVersion3)
	current := buildCurrent(t)
	setStoreEnv(t)

	// It changes the environment, which a parallel subtest can't do.
	x := newExternal(t)
	for name, tc := range map[string]struct {
		review, policy, checks bool
		version                uint32
	}{
		"version 3":                      {review: true, version: 3},
		"version 4":                      {policy: true, version: 4},
		"version 4 with review":          {review: true, policy: true, version: 4},
		"version 4 with required checks": {review: true, checks: true, version: 4},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			pod := e.serve(current)
			e.issueAdmin(current)
			e.token = e.admin
			for _, repo := range []string{"one", "two"} {
				e.call(pod, "POST", "/orgs", map[string]any{"name": repo}, nil)
				e.call(pod, "POST", "/orgs/"+repo+"/repos", map[string]any{"name": "app"}, nil)
				e.push(pod, repo)
			}
			var r storageapiv1.Repository
			e.call(pod, "GET", "/repos/two/app", nil, &r)
			var (
				m        move
				accounts []string
			)
			if tc.checks {
				m.repoID = r.Id
				e.propose(pod, &m)
				e.call(pod, "POST", "/orgs/one/repos", map[string]any{"name": "twin"}, nil)
			}
			pod.stop(t)

			// No command of the current code writes these versions yet.
			signer, err := signing.LoadSigner(e.signingKeys)
			if err != nil {
				t.Fatal(err)
			}
			var snap manifest.Snapshot
			if tc.review {
				snap = waltest.EnableReview(t, e.store, signer, r.Id, reviewMarker)
			}
			if tc.policy {
				snap = waltest.SetRefPolicy(t, e.store, signer, r.Id, &margitv1.RefPolicy{
					Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: 1}},
				})
			}
			if tc.checks {
				m.requireCheck(t, e.store, signer)
				snap, accounts = e.register(current, x, &m)
			}
			if got := snap.Manifest.GetSchemaVersion(); got != tc.version {
				t.Fatalf("the manifest has version %d, want %d", got, tc.version)
			}
			before := e.repoObjects(r.Id)

			pod = e.serve(older)
			refusal := fmt.Sprintf("unsupported schema version: %d", tc.version)
			commands := [][]string{
				{"ls-remote", e.url(pod, "two")},
				{"push", e.url(pod, "two"), "HEAD:refs/heads/new"},
			}
			if tc.checks {
				commands = append(commands, []string{"push", e.url(pod, "two"), m.source + ":refs/heads/main"})
			}
			for _, args := range commands {
				if out, err := git(t, e.work, args...); err == nil || !strings.Contains(out, "error: 500") {
					t.Errorf("git %s on %s: %v, want status 500\n%s", args[0], beforeVersion3, err, out)
				}
			}
			if n := pod.logged(t, `"msg":"smart http request failed"`, refusal); n != len(commands) {
				t.Errorf("%s refused %d requests for the version, want %d", beforeVersion3, n, len(commands))
			}
			if tc.checks {
				e.olderRefusesMove(pod, m, refusal)
			}

			// Its maintenance reads the manifest too.
			e.waitFor("a sweep to refuse the manifest", 30*time.Second, func() bool {
				return pod.logged(t, `"msg":"read manifest"`, refusal) > 0
			})

			// It still serves the version 2 repository on the same bucket.
			e.clone(pod, "one")
			e.push(pod, "one")
			pod.stop(t)
			if after := e.repoObjects(r.Id); !maps.Equal(before, after) {
				t.Errorf("%s changed the repository, a name, an organization or the audit log", beforeVersion3)
			}

			pod = e.serve(current, accounts...)
			if tc.checks {
				e.currentRefusesPush(pod, m)
			}
			e.clone(pod, "two")
			var rep storageapiv1.VerifyReport
			e.call(pod, "POST", "/repos/two/app/verify", nil, &rep)
			if len(rep.Problems) != 0 || rep.Entries != snap.Manifest.GetSeq() {
				t.Errorf("verify read %d entries and found %+v, want %d and no problems", rep.Entries, rep.Problems, snap.Manifest.GetSeq())
			}

			// The replay stops without a problem at an entry it can't undo.
			if rep.ReplayStoppedAt != nil {
				t.Errorf("verify's replay stopped at entry %d, want a whole replay", *rep.ReplayStoppedAt)
			}
			if tc.checks {
				e.merges(pod, m, snap.Manifest.GetSeq())
			}
		})
	}
}

func TestOlderReleaseRefusesSSHSigners(t *testing.T) {
	older := install(t, beforeRequiredSSHSigners)
	current := buildCurrent(t)
	setStoreEnv(t)
	e := newEnv(t)
	p := e.serve(current)
	e.issueAdmin(current)
	e.token = e.admin
	e.call(p, "POST", "/orgs", map[string]any{"name": "two"}, nil)
	e.call(p, "POST", "/orgs/two/repos", map[string]any{"name": "app"}, nil)
	e.push(p, "two")
	var r storageapiv1.Repository
	e.call(p, "GET", "/repos/two/app", nil, &r)
	p.stop(t)

	// The older pod can clone and push with the same rule before pinning.
	signer, err := signing.LoadSigner(e.signingKeys)
	if err != nil {
		t.Fatal(err)
	}
	rule := &margitv1.RefPolicyRule{Ref: []byte("refs/heads/main")}
	policy := &margitv1.RefPolicy{Revision: ulid.New(time.Now()), Rules: []*margitv1.RefPolicyRule{rule}}
	if snap := waltest.SetRefPolicy(t, e.store, signer, r.Id, policy); snap.Manifest.GetSchemaVersion() != 4 {
		t.Fatal("expected a version 4 manifest")
	}
	p = e.serve(older)
	e.clone(p, "two")
	m := move{repoID: r.Id}
	e.propose(p, &m)
	p.stop(t)

	// A later writer adds the first pin, without changing the schema version.
	policy.Revision = ulid.New(time.Now())
	rule.RequiredSshSigners = []*margitv1.RequiredSSHSigner{{AccountId: ulid.New(time.Now()), Fingerprint: make([]byte, sha256.Size)}}
	snap := waltest.SetRefPolicy(t, e.store, signer, r.Id, policy)
	before := e.repoObjects(r.Id)
	p = e.serve(older)
	if status := e.refsStatus(p, e.token); status != http.StatusInternalServerError {
		t.Errorf("advertisement on %s: %d, want 500", beforeRequiredSSHSigners, status)
	}
	if status, _ := e.pushMain(p, "two/app", m); status != http.StatusInternalServerError {
		t.Errorf("push to main on %s: %d, want 500", beforeRequiredSSHSigners, status)
	}
	if n := p.logged(t, `"msg":"smart http request failed"`, "rule 0: unknown field"); n != 2 {
		t.Errorf("%d refusals for the unknown rule field, want 2", n)
	}
	p.stop(t)
	if !maps.Equal(before, e.repoObjects(r.Id)) {
		t.Errorf("%s changed the pinned repository", beforeRequiredSSHSigners)
	}

	p = e.serve(current)
	e.clone(p, "two")
	var rep storageapiv1.VerifyReport
	e.call(p, "POST", "/repos/two/app/verify", nil, &rep)
	if len(rep.Problems) != 0 || rep.Entries != snap.Manifest.GetSeq() || rep.ReplayStoppedAt != nil {
		t.Errorf("incomplete replay of pinned policy: %+v", rep)
	}
}

// move is a fast-forward of main in two/app to the tip of the branch proposal.
type move struct {
	repoID, source, target string

	// merge is the body of the request to merge it. token is the access token of the
	// person who merges, and forge the credential of the forge client.
	merge        storageapiv1.MergeBinding
	token, forge string

	// pin and markers are the files with the account directory's pin and the review
	// marker, which pods and review enable read.
	pin, markers string
}

// propose pushes a new commit on main to the branch proposal of two/app, and fills in
// the commits of m.
func (e *env) propose(p *pod, m *move) {
	e.Helper()
	m.target = mustGit(e.T, e.work, "rev-parse", "refs/pushed/two")
	mustGit(e.T, e.work, "commit", "-q", "--allow-empty", "-m", "proposal")
	m.source = mustGit(e.T, e.work, "rev-parse", "HEAD")
	mustGit(e.T, e.work, "push", "-q", e.url(p, "two"), m.source+":refs/heads/proposal")
}

// register gives alice an account and registers m as her pull request through a pod
// of bin, the current code. It fills in the rest of m, so that storage has no reason
// to refuse the merge. It returns the manifest after that, and the flags with which a
// pod accepts the merge.
func (e *env) register(bin string, x *external, m *move) (snap manifest.Snapshot, flags []string) {
	e.Helper()
	flags = e.enroll(bin, x, m)
	p := e.serve(bin, flags...)
	e.open(p, x, m)
	p.stop(e.T)
	snap, err := manifest.Read(e.Context(), e.store, m.repoID)
	if err != nil {
		e.Fatal(err)
	}
	return snap, flags
}

// enroll creates the account directory with alice in it, and the credential of a forge
// client. It fills in what m needs of them, and returns the flags with which a pod
// accepts review operations on the repository of m.
func (e *env) enroll(bin string, x *external, m *move) (flags []string) {
	e.Helper()

	// output trims the last newline, which is part of the pin.
	m.pin = e.tempFile("pin", e.account(bin, x, "init", "-confirm-fresh-install", "-confirm-common-namespace", "-confirm-complete-client-set")+"\n")
	m.markers = e.tempFile("markers.json", fmt.Sprintf(`{%q: %q}`, m.repoID, reviewMarker))
	m.merge.ActorAccountId, m.token = e.addPerson(bin, x, m.pin, "alice")

	m.forge = "forge:" + random32()
	flags = append(x.serveArgs(), x.archiveArgs()...)
	return append(flags, "-account-pin-file="+m.pin, "-review-markers-file="+m.markers, e.clientsFlag(*m, ""))
}

// clientsFlag returns the flag for a file with the forge client of m, which may act on
// the repository of m. members holds more JSON members of the client, each after a comma.
func (e *env) clientsFlag(m move, members string) string {
	e.Helper()
	id, secret, _ := strings.Cut(m.forge, ":")

	// The digest covers the 32 bytes and not their base64 form.
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil {
		e.Fatal(err)
	}
	return "-forge-clients-file=" + e.tempFile("clients.json",
		fmt.Sprintf(`{"clients": [{"id": %q, "secret_sha384": ["%x"], "repositories": [%q]%s}]}`, id, sha512.Sum384(raw), m.repoID, members))
}

// open registers m as alice's pull request through p, and fills in the binding of its
// merge.
func (e *env) open(p *pod, x *external, m *move) {
	e.Helper()
	b := &margitv1.MergeBinding{
		OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA7", Marker: reviewMarker, ForgeClientId: "forge", RepoId: m.repoID,
		PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA8", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA9",
		SourceRef: []byte("refs/heads/proposal"), TargetRef: []byte("refs/heads/main"),
		SourceOid: m.source, TargetOid: m.target, MergeBase: m.target,
		ActorAccountId: m.merge.ActorAccountId, ActorSubject: authn.HumanSubject(x.URL, "alice"),
	}
	m.merge = storageapiv1.MergeBinding{
		OperationId: b.GetOperationId(), RequestDigest: hex.EncodeToString(reviewdigest.Merge(b)), Marker: b.GetMarker(), ForgeClientId: b.GetForgeClientId(),
		RepositoryId: b.GetRepoId(), PullRequestId: b.GetPullRequestId(), VersionId: b.GetVersionId(),
		SourceRefRaw: b.GetSourceRef(), TargetRefRaw: b.GetTargetRef(), SourceOid: b.GetSourceOid(), TargetOid: b.GetTargetOid(), MergeBase: b.GetMergeBase(),
		ActorAccountId: b.GetActorAccountId(), ActorSubject: b.GetActorSubject(),
	}

	if status, body := e.review(p, *m, "pull-requests", storageapiv1.RegisterPullRequestRequest{
		RepositoryId: m.merge.RepositoryId, Marker: m.merge.Marker, PullRequestId: m.merge.PullRequestId, VersionId: m.merge.VersionId,
		SourceRefRaw: m.merge.SourceRefRaw, TargetRefRaw: m.merge.TargetRefRaw,
		SourceOid: m.merge.SourceOid, TargetOid: m.merge.TargetOid, MergeBase: m.merge.MergeBase,
	}); status != http.StatusOK {
		e.Fatalf("register the pull request = %d %q, want 200", status, body)
	}
}

// requireCheck protects main with one required check and no approvals, and reports
// its success for the source commit, so no missing result can be why a pod refuses.
func (m move) requireCheck(t *testing.T, s waltest.Store, signer *signing.Signer) {
	t.Helper()
	tokenID := ulid.New(time.Now())
	waltest.SetRefPolicy(t, s, signer, m.repoID, &margitv1.RefPolicy{
		Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{
			Ref: []byte("refs/heads/main"), RequiredChecks: []*margitv1.RequiredCheck{{Context: checkName, Reporter: checkReporter}},
		}},
	})
	waltest.ReportCheck(t, s, signer, m.repoID, &margitv1.Entry{
		Actor: checkReporter, ActorTokenId: tokenID,
		Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{Commit: m.source, Result: &margitv1.ReviewCheckResult{
			Context: checkName, State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: "01ARYZ6S41TSV4RRFFQ69G5FA6",
			ReporterSubject: checkReporter, TokenId: tokenID,
		}}},
	})
}

// olderRefusesMove sends the push and the merge that git and a forge would send, and
// expects p, of the release beforeVersion3, to refuse both.
func (e *env) olderRefusesMove(p *pod, m move, refusal string) {
	e.Helper()

	// The git client stops at the refused advertisement and never names the branch.
	if status, _ := e.pushMain(p, "two/app", m); status != http.StatusInternalServerError {
		e.Errorf("a push to main on %s = %d, want 500", beforeVersion3, status)
	}
	if n := p.logged(e.T, `"msg":"smart http request failed"`, `"path":"/two/app.git/git-receive-pack"`, refusal); n != 1 {
		e.Errorf("%s refused %d pushes to main for the version, want 1", beforeVersion3, n)
	}
	e.unprotectedMoves(p, m)

	// It has no merge route. merges shows that the request is valid.
	if status, _ := e.review(p, m, "merges", m.merge); status != http.StatusNotFound {
		e.Errorf("a merge into main on %s = %d, want 404", beforeVersion3, status)
	}
}

// currentRefusesPush sends the same pushes to p, of the current code, whose ref policy
// refuses them.
func (e *env) currentRefusesPush(p *pod, m move) {
	e.Helper()
	e.refusesPush(p, m.source)

	// Git refuses a bad pack before it runs the hook that checks the policy.
	if status, body := e.pushMain(p, "two/app", m); status != http.StatusOK || !strings.Contains(body, "ng refs/heads/main pre-receive hook declined") {
		e.Errorf("a push to main on the current code = %d %q, want 200 and main refused by the hook", status, body)
	}
	e.unprotectedMoves(p, m)
}

// refusesPush expects the ref policy to refuse a git push of commit to main through p.
func (e *env) refusesPush(p *pod, commit string) {
	e.Helper()
	out, err := git(e.T, e.work, "push", e.url(p, "two"), commit+":refs/heads/main")
	if err == nil || !strings.Contains(out, "moves only through a merge") {
		e.Errorf("git push to main on %s: %v, want a refusal by the ref policy\n%s", p.bin, err, out)
	}
}

// unprotectedMoves sends the push of pushMain to one/twin, which gets the same two
// branches but has no ref policy, and expects main to move. A refusal of that push in
// two/app therefore isn't one of a malformed request.
func (e *env) unprotectedMoves(p *pod, m move) {
	e.Helper()
	url := strings.Replace(e.url(p, "one"), "/one/app.git", "/one/twin.git", 1)
	mustGit(e.T, e.work, "push", "-q", "--force", url, m.target+":refs/heads/main", m.source+":refs/heads/proposal")
	if status, body := e.pushMain(p, "one/twin", m); status != http.StatusOK || !strings.Contains(body, "ok refs/heads/main") {
		e.Errorf("a push to the unprotected main on %s = %d %q, want 200 and a moved main", p.bin, status, body)
	}
	if got, want := mustGit(e.T, e.work, "ls-remote", url, "refs/heads/main"), m.source+"\trefs/heads/main"; got != want {
		e.Errorf("%s serves the unprotected main as %q, want %q", p.bin, got, want)
	}
}

// merges sends the merge of m to p, and expects main at its source and the receipt of a
// commit on top of seq. That also holds for a replay, if nothing committed since.
func (e *env) merges(p *pod, m move, seq uint64) {
	e.Helper()
	status, body := e.review(p, m, "merges", m.merge)
	if status != http.StatusOK {
		e.Fatalf("a merge into main on %s = %d %q, want 200", p.bin, status, body)
	}
	var got storageapiv1.MergeReceipt
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		e.Fatal(err)
	}
	snap, err := manifest.Read(e.Context(), e.store, m.repoID)
	if err != nil {
		e.Fatal(err)
	}
	entries := snap.Manifest.GetEntries()
	if len(entries) == 0 || snap.Manifest.GetSeq() != seq+1 {
		e.Fatalf("the manifest after the merge has seq %d and %d entries, want seq %d and its entry", snap.Manifest.GetSeq(), len(entries), seq+1)
	}
	want := storageapiv1.MergeReceipt{Binding: m.merge, Outcome: storageapiv1.Committed, Seq: seq + 1, EntryKey: entries[len(entries)-1].GetKey()}
	if !reflect.DeepEqual(got, want) {
		e.Errorf("the receipt of the merge is %+v, want %+v", got, want)
	}

	// clone compares main with the last push.
	mustGit(e.T, e.work, "update-ref", "refs/pushed/two", m.source)
	e.clone(p, "two")
}

// pushMain sends the request in which git names the branch and its commits to repo.
func (e *env) pushMain(p *pod, repo string, m move) (status int, body string) {
	e.Helper()

	// The repository already has the source commit, so the pack holds no objects.
	const emptyPack = "PACK\x00\x00\x00\x02\x00\x00\x00\x00" +
		"\x02\x9d\x08\x82\x3b\xd8\xa8\xea\xb5\x10\xad\x6a\xc7\x5c\x82\x3c\xfd\x3e\xd3\x1e"
	command := m.target + " " + m.source + " refs/heads/main\x00report-status"
	return e.post(p, "/"+repo+".git/git-receive-pack", http.Header{
		"Authorization": {"Bearer " + e.admin}, "Content-Type": {"application/x-git-receive-pack-request"},
	}, fmt.Appendf(nil, "%04x%s0000%s", len(command)+4, command, emptyPack))
}

// review sends body to a review route of two/app as a forge does for alice.
func (e *env) review(p *pod, m move, route string, body any) (status int, answer string) {
	e.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		e.Fatal(err)
	}
	return e.post(p, "/-/api/v1/repos/two/app/review/"+route, http.Header{
		"Authorization": {"Bearer " + m.token}, forgeclient.Header: {m.forge}, "Content-Type": {"application/json"},
	}, b)
}

// post sends body to p and returns the answer whatever its status is.
func (e *env) post(p *pod, path string, header http.Header, body []byte) (status int, answer string) {
	e.Helper()
	req, err := http.NewRequestWithContext(e.Context(), http.MethodPost, "http://"+p.addr+path, bytes.NewReader(body))
	if err != nil {
		e.Fatal(err)
	}
	req.Header = header
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		e.Fatalf("POST %s on %s: %v", path, p.bin, err)
	}
	return resp.StatusCode, string(b)
}

// repoObjects returns the SHA-256 by key of every object of a repository, and of
// every name, organization and audit event, which a pod that only serves requests
// never writes.
func (e *env) repoObjects(id string) map[string][sha256.Size]byte {
	e.Helper()
	objects := map[string][sha256.Size]byte{}
	for _, prefix := range []string{"repos/" + id + "/", "names/", "orgs/", "audit/"} {
		// The store refuses a listing that doesn't say whether it is complete.
		for entry, err := range e.store.List(e.Context(), prefix, "") {
			if err != nil {
				e.Fatal(err)
			}
			objects[entry.Key] = e.digest(entry.Key)
		}
	}
	if _, ok := objects[manifest.Key(id)]; !ok {
		e.Fatalf("listed %d objects of %s without the manifest", len(objects), id)
	}
	return objects
}

// digest returns the SHA-256 of an object without holding it in memory.
func (e *env) digest(key string) [sha256.Size]byte {
	e.Helper()
	o, err := e.store.Get(e.Context(), key, "")
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, o.Body); err != nil {
		e.Fatalf("read %s: %v", key, err)
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// logged returns the number of lines on p's stderr that contain every part.
func (p *pod) logged(t *testing.T, parts ...string) int {
	t.Helper()
	n := 0
lines:
	for line := range strings.Lines(p.stderr(t)) {
		for _, part := range parts {
			if !strings.Contains(line, part) {
				continue lines
			}
		}
		n++
	}
	return n
}
