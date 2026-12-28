package storageapi_test

import (
	"fmt"
	"net/http"
	"slices"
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

// policiesAfter returns the policies that the log set after seq, with their rules, and
// fails the test if it holds another entry there or one doesn't replace the policy
// before it.
func (e *env) policiesAfter(id string, seq uint64, revision string) []string {
	e.t.Helper()
	m := read(e.t, e, id).Manifest
	refs, n := m.GetEntries(), int(m.GetSeq()-seq)
	if n > len(refs) {
		e.t.Fatalf("the manifest names %d entries, want at least %d", len(refs), n)
	}
	out := make([]string, 0, n)
	for _, ref := range refs[len(refs)-n:] {
		_, entry, err := wal.Read(e.t.Context(), e.s, signingtest.Verifier(e.t, fake.New(nil)), id, ref)
		if err != nil {
			e.t.Fatal(err)
		}
		p := entry.GetSetRefPolicy()
		if p == nil || p.GetOld().GetRevision() != revision {
			e.t.Errorf("entry %v, want a policy that replaces %q", entry, revision)
		}
		revision = p.GetNew().GetRevision()
		out = append(out, policyText(p.GetNew())+" at "+revision)
	}
	return out
}

// Two admins read the same policy and PUT through different pods. The rival's PUT lands
// between the other's read and its CAS, or after that CAS and before the pod learns the
// outcome. Each PUT that commits has one entry, and a stale one never undoes the other.
// See docs/adr/0093-ref-policy.md.
func TestRefPolicyRacesRefPolicy(t *testing.T) {
	const main = "refs/heads/main"
	for name, tc := range map[string]struct{ mine, rival int }{
		"rival is stricter": {1, 2},
		"rival is looser":   {2, 1},
		"equal rules":       {1, 1},
	} {
		for with, before := range map[string]bool{"first policy": false, "with a policy": true} {
			for _, landed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/landed first %t", name, with, landed), func(t *testing.T) {
					t.Parallel()
					e, id := newPolicyEnv(t)
					var start string
					if before {
						start = e.putPolicy(policyBody("", rule(main, 0)), main+"=0")
					}
					seq := read(t, e, id).Manifest.GetSeq()
					stored := func() string { return read(t, e, id).Manifest.GetRefPolicy().GetRevision() }

					// The rival names the revision that it can read when it sends.
					cas, mine, rival := 0, "", ""
					var p *env
					overtake := func() {
						p.onTest(func() {
							if cas++; cas == 1 {
								mine = stored()
								rival = e.putPolicy(policyBody(mine, rule(main, tc.rival)), fmt.Sprintf("%s=%d", main, tc.rival))
							}
						})
					}
					p = e.pod(func(c *storageapi.Config) {
						var st objectstore.Putter = &podStore{e.s, manifest.Key(id), overtake}
						if landed {
							st = &lateReply{Store: e.s, key: manifest.Key(id), after: overtake}
						}
						c.Guard = wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now)))
						c.WAL = wal.NewWriter(st, c.Guard, signingtest.Signer(), time.Now)
					})
					body := policyBody(start, rule(main, tc.mine))
					res := p.do("PUT", policyPath, "appadmin", body)

					set := func(approvals int, revision string) string {
						return fmt.Sprintf("%s=%d at %s", main, approvals, revision)
					}
					want := []string{set(tc.rival, rival)}
					if landed {
						want = []string{set(tc.mine, mine), set(tc.rival, rival)}

						// The answer is the stored policy, which the rival has set since.
						rules, got := policyOf(t, res)
						if answer := rules + " at " + got; answer != set(tc.rival, rival) {
							t.Errorf("PUT returned %q, want %q", answer, set(tc.rival, rival))
						}
						if mine == start {
							t.Errorf("PUT landed at %q, want a new revision", mine)
						}
					} else {
						var refused storageapiv1.Error
						res.decode(t, http.StatusConflict, &refused)
						if refused.Code != nil || !strings.Contains(refused.Message, "read the ref policy again") {
							t.Errorf("PUT: %s, want a conflict that says to read the policy again", res.body)
						}
					}
					if cas != 1 {
						t.Errorf("%d CASes, want 1", cas)
					}

					// The client sends the same request again. It names a stale revision.
					if tc.mine != tc.rival {
						p.refuse(id, "again", body, http.StatusConflict)
					} else if again := p.putPolicy(body, fmt.Sprintf("%s=%d", main, tc.mine)); again != rival {
						t.Errorf("again: revision %q, want %q", again, rival)
					}
					p.checkPolicy(fmt.Sprintf("%s=%d", main, tc.rival), rival)
					if got := e.policiesAfter(id, seq, start); !slices.Equal(got, want) {
						t.Errorf("the log set %q, want %q", got, want)
					}
					e.replays("admin")
				})
			}
		}
	}
}
