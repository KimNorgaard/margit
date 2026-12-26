//go:build e2e

package compat

import (
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// beforeVersion3 is a release that reads only manifests of versions 1 and 2. It
// stays the same when previousRelease moves to one that reads versions 3 and 4.
const beforeVersion3 = "v0.1.0-rc.1"

// TestOlderReleaseRefuses checks that a pod of a release before manifest
// versions 3 and 4 neither serves nor changes a repository that has one, while
// the current code reads it. See docs/adr/0087-review-storage.md and
// docs/adr/0093-ref-policy.md.
func TestOlderReleaseRefuses(t *testing.T) {
	older := install(t, beforeVersion3)
	current := buildCurrent(t)
	setStoreEnv(t)
	for name, tc := range map[string]struct {
		review, policy bool
		version        uint32
	}{
		"version 3":             {review: true, version: 3},
		"version 4":             {policy: true, version: 4},
		"version 4 with review": {review: true, policy: true, version: 4},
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
			pod.stop(t)

			// No command of the current code writes these versions yet.
			signer, err := signing.LoadSigner(e.signingKeys)
			if err != nil {
				t.Fatal(err)
			}
			var snap manifest.Snapshot
			if tc.review {
				snap = waltest.EnableReview(t, e.store, signer, r.Id, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
			}
			if tc.policy {
				snap = waltest.SetRefPolicy(t, e.store, signer, r.Id, &margitv1.RefPolicy{
					Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: 1}},
				})
			}
			if got := snap.Manifest.GetSchemaVersion(); got != tc.version {
				t.Fatalf("the manifest has version %d, want %d", got, tc.version)
			}
			before := e.repoObjects(r.Id)

			pod = e.serve(older)
			refusal := fmt.Sprintf("unsupported schema version: %d", tc.version)
			for _, args := range [][]string{
				{"ls-remote", e.url(pod, "two")},
				{"push", e.url(pod, "two"), "HEAD:refs/heads/new"},
			} {
				if out, err := git(t, e.work, args...); err == nil || !strings.Contains(out, "error: 500") {
					t.Errorf("git %s on %s: %v, want status 500\n%s", args[0], beforeVersion3, err, out)
				}
			}
			if n := pod.logged(t, `"msg":"smart http request failed"`, refusal); n != 2 {
				t.Errorf("%s refused %d requests for the version, want 2", beforeVersion3, n)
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
				t.Errorf("%s changed the repository's objects", beforeVersion3)
			}

			pod = e.serve(current)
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
		})
	}
}

// repoObjects returns the SHA-256 of every object of a repository by key.
func (e *env) repoObjects(id string) map[string][sha256.Size]byte {
	e.Helper()
	objects := map[string][sha256.Size]byte{}

	// The store refuses a listing that doesn't say whether it is complete.
	for entry, err := range e.store.List(e.Context(), "repos/"+id+"/", "") {
		if err != nil {
			e.Fatal(err)
		}
		objects[entry.Key] = e.digest(entry.Key)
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
