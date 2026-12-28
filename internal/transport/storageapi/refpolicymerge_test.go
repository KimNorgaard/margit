package storageapi_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// revision returns the revision of the stored policy, which is empty without one.
func (m *mergeEnv) revision() string {
	m.t.Helper()
	return read(m.t, m.env, m.repoID).Manifest.GetRefPolicy().GetRevision()
}

// require has alice, an admin, PUT a policy on e under which the target branch needs
// this many approvals, and returns the new revision.
func (m *mergeEnv) require(e *env, approvals int) string {
	m.t.Helper()
	before := m.revision()
	_, revision := policyOf(m.t, e.do("PUT", policyPath, "alice", policyBody(before, rule(releaseRef, approvals))))
	stored := read(m.t, m.env, m.repoID).Manifest.GetRefPolicy()
	if revision == before || revision != stored.GetRevision() {
		m.t.Errorf("PUT returned revision %q, want a new one that is stored", revision)
	}
	if got, want := policyText(stored), fmt.Sprintf("%s=%d", releaseRef, approvals); got != want {
		m.t.Errorf("PUT stored rules %q, want %q", got, want)
	}
	return revision
}

// conflict checks that res refuses a merge with code and a message that holds reason.
func (m *mergeEnv) conflict(name string, res response, code, reason string) {
	m.t.Helper()
	var got storageapiv1.Error
	res.decode(m.t, http.StatusConflict, &got)
	if got.Code == nil || *got.Code != code || !strings.Contains(got.Message, reason) {
		m.t.Errorf("%s: %s, want %s with %q", name, res.body, code, reason)
	}
}

// approved has carol approve the version.
func (m *mergeEnv) approved(e *env) {
	m.t.Helper()
	body := m.approval(9, 0)
	m.receipt("approve", sendJSON(e, approvalsPath, "carol", body), body)
}

// Policy changes land between the checks of a merge and its CAS. The merge commits only
// if the policy that its CAS replaces allows it, however often it tries. See
// docs/adr/0093-ref-policy.md.
func TestRefPolicyOvertakesMerge(t *testing.T) {
	const refused = "requires 2 approvals, and 1 count"
	for name, tc := range map[string]struct {
		before int   // approvals that the first policy requires, or -1 for no policy
		puts   []int // approvals that the PUT ahead of each CAS requires
		cas    int
		code   string // empty if the merge commits
		reason string
	}{
		"first policy":             {-1, []int{2}, 1, "merge_refused", refused},
		"needs approvals":          {0, []int{2}, 1, "merge_refused", refused},
		"needs more":               {1, []int{2}, 1, "merge_refused", refused},
		"needs more, last attempt": {1, []int{1, 1, 1, 1, 2}, 5, "merge_refused", refused},
		"needs more, no attempts":  {1, []int{1, 1, 1, 1, 1, 2}, 6, "merge_conflict", ""},
		"equal rules":              {1, []int{1}, 2, "", ""},
		"needs less":               {1, []int{0}, 2, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMergeEnv(t)
			admin := m.merging(nil)
			if tc.before >= 0 {
				m.require(admin, tc.before)
			}
			m.approved(admin)

			cas, revision := 0, ""
			var e *env
			e = m.merging(func(c *storageapi.Config) {
				m.racing(c, func() {
					e.onTest(func() {
						if cas++; cas <= len(tc.puts) {
							revision = m.require(admin, tc.puts[cas-1])
						}
					})
				})
			})
			body := m.binding(1)
			res := doMerge.send(e, body)
			if cas != tc.cas {
				t.Errorf("%d CASes, want %d", cas, tc.cas)
			}
			want := m.source
			if tc.code == "" {
				m.settled("merge", res, body, "committed")
			} else {
				want = m.target
				m.conflict("merge", res, tc.code, tc.reason)
				m.unchanged("again", func() { m.conflict("again", doMerge.send(admin, body), "merge_refused", refused) })
			}
			if got := m.release(); got != want {
				t.Errorf("the target is at %s, want %s", got, want)
			}

			// The newest entry is the merge or the last PUT, and signs the policy of that PUT.
			entry := lastEntry(t, m.s, m.repoID)
			if merged := entry.GetPush().GetMerge() != nil; merged != (tc.code == "") {
				t.Errorf("newest entry %v, want a merge: %t", entry, tc.code == "")
			}
			hash, err := wal.RefPolicyHash(read(t, m.env, m.repoID).Manifest.GetRefPolicy())
			if err != nil {
				t.Fatal(err)
			}
			if m.revision() != revision || !bytes.Equal(entry.GetRefPolicySha384(), hash) {
				t.Errorf("policy at %q, want %q and its hash in the newest entry", m.revision(), revision)
			}
			m.replays("hostadmin")
		})
	}
}

// A merge lands between the read of a PUT and its CAS. The PUT is refused, and once it
// is sent again, the stricter policy doesn't undo the merge.
func TestMergeOvertakesRefPolicy(t *testing.T) {
	m := newMergeEnv(t)
	other := m.merging(nil)
	first := m.require(other, 1)
	m.approved(other)

	body, cas := m.binding(1), 0
	var merged storageapiv1.MergeReceipt
	var e *env
	e = m.merging(func(c *storageapi.Config) {
		m.racing(c, func() {
			e.onTest(func() {
				if cas++; cas == 1 {
					merged = m.settled("merge", doMerge.send(other, body), body, "committed")
				}
			})
		})
	})
	stricter := policyBody(first, rule(releaseRef, 2))
	if res := e.do("PUT", policyPath, "alice", stricter); res.status != http.StatusConflict || cas != 1 {
		t.Fatalf("PUT: status %d after %d CASes, want 409 after one: %s", res.status, cas, res.body)
	}
	if last := read(t, m.env, m.repoID).Manifest.GetSeq(); last != merged.Seq || m.revision() != first {
		t.Errorf("seq %d with the policy at %q, want the merge at %d and the policy at %q", last, m.revision(), merged.Seq, first)
	}

	if rules, _ := policyOf(t, e.do("PUT", policyPath, "alice", stricter)); rules != releaseRef+"=2" {
		t.Errorf("PUT again: rules %q, want 2 approvals", rules)
	}
	m.stays(other, body, merged)
}

// stays checks that the merge of body keeps its receipt and the branch, although the
// policy would refuse it by now.
func (m *mergeEnv) stays(e *env, body fields, merged storageapiv1.MergeReceipt) {
	m.t.Helper()
	m.unchanged("again", func() {
		m.settled("merge again", doMerge.send(e, body), body, "committed", merged)
	})
	if got := m.release(); got != m.source {
		m.t.Errorf("the target is at %s, want %s", got, m.source)
	}
	m.replays("hostadmin")
}

// lateReply loses the reply to the first manifest CAS that lands, and calls after
// before the writer learns that.
type lateReply struct {
	*fake.Store
	key   string
	after func()
}

func (s *lateReply) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if err != nil || key != s.key || s.after == nil {
		return v, err
	}
	after := s.after
	s.after = nil
	after()
	return "", objectstore.ErrUnknownOutcome
}

// A merge commits and loses its reply, and a stricter policy lands before the writer
// reads the manifest back. The merge is still answered as committed.
func TestRefPolicyAfterMergeLostReply(t *testing.T) {
	m := newMergeEnv(t)
	other := m.merging(nil)
	m.require(other, 1)
	m.approved(other)

	body := m.binding(1)
	var merged storageapiv1.MergeReceipt
	var e *env
	e = m.merging(func(c *storageapi.Config) {
		st := &lateReply{Store: m.s, key: manifest.Key(m.repoID), after: func() {
			e.onTest(func() {
				merged = m.settled("receipt", doMerge.send(other, body), body, "committed")
				m.require(other, 2)
			})
		}}
		c.WAL = wal.NewWriter(st, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{m.repoID: reviewMarker})
	})
	res := doMerge.send(e, body)
	if merged.Seq == 0 {
		t.Fatalf("no merge landed: status %d: %s", res.status, res.body)
	}
	m.settled("merge", res, body, "committed", merged)
	m.stays(other, body, merged)
}
