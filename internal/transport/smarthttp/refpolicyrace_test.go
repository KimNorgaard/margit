package smarthttp_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	conflictText = "the repository changed, so fetch and push again"
	policyText   = "moves only through a merge"
)

// casStore calls before ahead of each manifest CAS of a pod. If after is set, it loses
// the reply to the first CAS that lands, and calls after before the pod learns that.
type casStore struct {
	*fake.Store
	key    string
	before func(cas int)
	after  func()
	cas    int
}

func (s *casStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != s.key {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	s.cas++
	if s.before != nil {
		s.before(s.cas)
	}
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if err != nil || s.after == nil {
		return v, err
	}
	after := s.after
	s.after = nil
	after()
	return "", objectstore.ErrUnknownOutcome
}

// raceEnv is a repository whose main and dev branches are at c1, with c2 on top of it
// in the working repository.
type raceEnv struct {
	*env
	work, c1, c2 string
	seq          uint64
}

func newRaceEnv(t *testing.T) *raceEnv {
	t.Helper()
	e := newEnv(t, allow)
	r := &raceEnv{env: e, work: work(t, e.url+"/acme/widgets")}
	git(t, r.work, "checkout", "-q", "-b", "main")
	r.c1 = commitFile(t, r.work, "a", []byte("a"))
	git(t, r.work, "push", "-q", "origin", "main", "main:dev")
	r.c2 = commitFile(t, r.work, "b", []byte("b"))
	return r
}

// store is a store for one more pod.
func (r *raceEnv) store() *casStore { return &casStore{Store: r.s, key: manifest.Key(r.id)} }

func (r *raceEnv) guard() *wal.Guard {
	return wal.NewGuard(r.s, signingtest.Verifier(r.t, fake.New(time.Now)))
}

// pushes serves git from another pod that commits through s.
func (r *raceEnv) pushes(s *casStore) string {
	r.t.Helper()
	pod := *r.env
	pod.w = wal.NewWriter(s, r.guard(), signingtest.Signer(), time.Now)
	return pod.serve(allow) + "/acme/widgets"
}

// policies serves the Storage API from another pod that commits through s, and returns
// a PUT of rules by an admin. The PUT answers with its status and the new revision.
func (r *raceEnv) policies(s *casStore) func(revision string, rules ...storageapiv1.RefPolicyRule) (int, string) {
	r.t.Helper()
	g := r.guard()
	admin := authnFunc(func(*http.Request) (authn.Principal, error) {
		return authn.Principal{Subject: "serviceaccount:admin", Scopes: []string{"acme/widgets:admin"}}, nil
	})
	srv := httptest.NewUnstartedServer(storageapi.New(storageapi.Config{
		Store: r.s, Names: names.NewCache(r.s), Guard: g, Cache: cache.New(r.t.TempDir(), r.s, g, cache.Options{}), Git: gitexectest.Runner(),
		Verifier: signingtest.Verifier(r.t, fake.New(nil)), WAL: wal.NewWriter(s, g, signingtest.Signer(), time.Now),
		Audit: audit.NewWriter(r.s, signingtest.Signer(), time.Now), Authn: admin, Authz: builtin.New(),
		Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 1),
	}))
	srv.Config.ConnContext = writedeadline.ConnContext
	srv.Start()
	r.t.Cleanup(srv.Close)

	// It reports failures with Errorf, because the other pod's handler calls it too.
	return func(revision string, rules ...storageapiv1.RefPolicyRule) (int, string) {
		b, err := json.Marshal(storageapiv1.RefPolicy{Revision: &revision, Rules: append([]storageapiv1.RefPolicyRule{}, rules...)})
		if err != nil {
			r.t.Error(err)
			return 0, ""
		}
		req, err := http.NewRequestWithContext(r.t.Context(), http.MethodPut, srv.URL+"/-/api/v1/repos/acme/widgets/ref-policy", bytes.NewReader(b))
		if err != nil {
			r.t.Error(err)
			return 0, ""
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			r.t.Error(err)
			return 0, ""
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return res.StatusCode, ""
		}
		var p storageapiv1.RefPolicy
		if err := json.UnmarshalRead(res.Body, &p); err != nil || p.Revision == nil {
			r.t.Errorf("PUT answered %+v, %v", p, err)
			return res.StatusCode, ""
		}
		return res.StatusCode, *p.Revision
	}
}

// setFirst sets the first policy with put, and stops the test unless exactly these rules
// are stored under the revision that the PUT returned.
func (r *raceEnv) setFirst(put func(string, ...storageapiv1.RefPolicyRule) (int, string), rules ...storageapiv1.RefPolicyRule) {
	r.t.Helper()
	status, revision := put("", rules...)
	stored := storedPolicy(r.manifest().Manifest.GetRefPolicy())
	if want := policySet(revision, rules...); status != http.StatusOK || revision == "" || stored != want {
		r.t.Fatalf("first PUT: status %d, stored %q, want 200 and %q with a revision", status, stored, want)
	}
}

// onMain is the rule that main needs this many approvals.
func onMain(approvals uint64) storageapiv1.RefPolicyRule {
	return storageapiv1.RefPolicyRule{RefRaw: []byte("refs/heads/main"), RequiredApprovals: &approvals}
}

func (r *raceEnv) manifest() manifest.Snapshot {
	r.t.Helper()
	snap, err := manifest.Read(r.t.Context(), r.s, r.id)
	if err != nil {
		r.t.Fatal(err)
	}
	return snap
}

func (r *raceEnv) revision() string {
	r.t.Helper()
	return r.manifest().Manifest.GetRefPolicy().GetRevision()
}

// start notes where the log ends and returns the revision of the policy.
func (r *raceEnv) start() string {
	r.t.Helper()
	r.seq = r.manifest().Manifest.GetSeq()
	return r.revision()
}

func pushed(ref, oid string) string { return "push refs/heads/" + ref + " " + oid }

func policySet(revision string, rules ...storageapiv1.RefPolicyRule) string {
	out := "policy " + revision
	for _, r := range rules {
		out += fmt.Sprintf(" %s=%d", r.RefRaw, *r.RequiredApprovals)
	}
	return out
}

// storedPolicy is policySet for a policy in the bucket.
func storedPolicy(p *margitv1.RefPolicy) string {
	out := "policy " + p.GetRevision()
	for _, r := range p.GetRules() {
		out += fmt.Sprintf(" %s=%d", r.GetRef(), r.GetRequiredApprovals())
	}
	return out
}

// logged checks that exactly these commits follow the start, each with one entry, and
// that the branches and the policy are what they leave.
func (r *raceEnv) logged(name string, want ...string) {
	r.t.Helper()
	m := r.manifest().Manifest
	var got []string
	entries := m.GetEntries()
	for _, ref := range entries[max(0, len(entries)-int(m.GetSeq()-r.seq)):] {
		_, e, err := wal.Read(r.t.Context(), r.s, signingtest.Verifier(r.t, fake.New(nil)), r.id, ref)
		if err != nil {
			r.t.Fatal(err)
		}
		if p := e.GetSetRefPolicy(); p != nil {
			got = append(got, storedPolicy(p.GetNew()))
			continue
		}
		if e.GetPush() == nil {
			got = append(got, fmt.Sprintf("another entry %v", e))
		}
		for _, u := range e.GetPush().GetUpdates() {
			got = append(got, "push "+string(u.GetRef())+" "+u.GetNewOid())
		}
	}
	if !slices.Equal(got, want) {
		r.t.Errorf("%s: the log holds %q, want %q", name, got, want)
	}

	refs, last := map[string]string{"refs/heads/main": r.c1, "refs/heads/dev": r.c1}, ""
	for _, w := range want {
		if ref, oid, ok := strings.Cut(strings.TrimPrefix(w, "push "), " "); ok && strings.HasPrefix(w, "push ") {
			refs[ref] = oid
		} else {
			last = w
		}
	}
	if stored := r.refs(); !equal(stored, refs) {
		r.t.Errorf("%s: refs = %v, want %v", name, stored, refs)
	}
	if stored := storedPolicy(m.GetRefPolicy()); last != "" && stored != last {
		r.t.Errorf("%s: stored %q, want %q", name, stored, last)
	}
}

// push pushes c2 to a branch and checks that git shows want, or succeeds if it is empty.
func (r *raceEnv) push(url, branch, want string) {
	r.t.Helper()
	out, err := gitErr(r.t, r.work, "push", url, r.c2+":refs/heads/"+branch)
	if (err == nil) != (want == "") || !strings.Contains(out, want) {
		r.t.Errorf("push to %s = %v, %s, want %q shown", branch, err, out, want)
	}
}

// A PUT lands between the check of a push and its CAS. The push was checked under the
// older policy, so it moves nothing, also if the new one allows it. See
// docs/adr/0093-ref-policy.md.
func TestRefPolicyOvertakesPush(t *testing.T) {
	open := []storageapiv1.RefPolicyRule{onMain(0)}
	strict := []storageapiv1.RefPolicyRule{onMain(1)}
	for name, tc := range map[string]struct {
		before, put []storageapiv1.RefPolicyRule // before is nil for no policy
		lost        int                          // CASes that the push loses to other pushes first
		again       string                       // what git shows for the same push after it
	}{
		"first policy":                {nil, strict, 0, policyText},
		"needs approvals":             {open, strict, 0, policyText},
		"needs approvals, on a retry": {open, strict, 1, policyText},
		"equal rules":                 {open, open, 0, ""},
		"no rules":                    {open, nil, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRaceEnv(t)
			put := r.policies(r.store())
			if tc.before != nil {
				r.setFirst(put, tc.before...)
			}
			first := r.start()

			var want []string
			s := r.store()
			s.before = func(cas int) {
				switch {
				case cas <= tc.lost:
					branch := fmt.Sprintf("other%d", cas)
					r.push(r.url+"/acme/widgets", branch, "")
					want = append(want, pushed(branch, r.c2))
				case cas == tc.lost+1:
					status, revision := put(first, tc.put...)
					if status != http.StatusOK || revision == first {
						t.Errorf("PUT: status %d with revision %q, want 200 with a new one", status, revision)
					}
					want = append(want, policySet(revision, tc.put...))
				}
			}
			url := r.pushes(s)
			r.push(url, "main", conflictText)
			if s.cas != tc.lost+1 {
				t.Errorf("%d CASes, want %d", s.cas, tc.lost+1)
			}
			r.logged("refused push", want...)

			r.push(url, "main", tc.again)
			if tc.again == "" {
				want = append(want, pushed("main", r.c2))
			}
			r.logged("push again", want...)
		})
	}
}

// A push lands between the read of a PUT and its CAS. The PUT is refused, although no
// policy changed. Sent again, it commits, and doesn't undo the push.
func TestPushOvertakesRefPolicy(t *testing.T) {
	for name, before := range map[string][]storageapiv1.RefPolicyRule{"first policy": nil, "with a policy": {onMain(0)}} {
		for _, branch := range []string{"main", "dev"} {
			t.Run(name+"/"+branch, func(t *testing.T) {
				r := newRaceEnv(t)
				if before != nil {
					r.setFirst(r.policies(r.store()), before...)
				}
				first := r.start()
				url := r.pushes(r.store())
				s := r.store()
				s.before = func(cas int) {
					if cas == 1 {
						r.push(url, branch, "")
					}
				}
				put := r.policies(s)
				if status, _ := put(first, onMain(1)); status != http.StatusConflict || s.cas != 1 {
					t.Errorf("PUT: status %d after %d CASes, want 409 after one", status, s.cas)
				}
				r.logged("refused PUT", pushed(branch, r.c2))
				if got := r.revision(); got != first {
					t.Errorf("policy at %q, want %q", got, first)
				}

				status, revision := put(first, onMain(1))
				if status != http.StatusOK {
					t.Errorf("PUT again: status %d, want 200", status)
				}
				r.logged("PUT again", pushed(branch, r.c2), policySet(revision, onMain(1)))
				if out, err := gitErr(t, r.work, "push", url, ":refs/heads/main"); err == nil || !strings.Contains(out, "the ref policy refuses the push") {
					t.Errorf("deletion after the PUT = %v, %s, want a refusal by the ref policy", err, out)
				}
				r.logged("deletion after the PUT", pushed(branch, r.c2), policySet(revision, onMain(1)))
			})
		}
	}
}

// A push commits and loses its reply, and a policy that refuses it lands before the pod
// reads the manifest back. The push is still answered as committed.
func TestRefPolicyAfterPushLostReply(t *testing.T) {
	r := newRaceEnv(t)
	put := r.policies(r.store())
	r.setFirst(put, onMain(0))
	first := r.start()
	revision := ""
	s := r.store()
	s.after = func() { _, revision = put(first, onMain(1)) }
	url := r.pushes(s)
	r.push(url, "main", "")
	if s.cas != 1 || revision == "" {
		t.Errorf("%d CASes and a policy at %q, want one CAS and a new policy", s.cas, revision)
	}
	r.logged("push", pushed("main", r.c2), policySet(revision, onMain(1)))
}

// A PUT commits and loses its reply. A push that lands before the pod reads the manifest
// back follows the new policy, and the PUT is still answered with its own revision.
func TestPushAfterRefPolicyLostReply(t *testing.T) {
	r := newRaceEnv(t)
	first := r.start()
	url := r.pushes(r.store())
	s := r.store()
	s.after = func() {
		r.push(url, "main", policyText)
		r.push(url, "dev", "")
	}
	status, revision := r.policies(s)(first, onMain(1))
	if status != http.StatusOK || revision == first || s.cas != 1 {
		t.Errorf("PUT: status %d with revision %q after %d CASes, want 200 with a new one after one", status, revision, s.cas)
	}
	r.logged("PUT", policySet(revision, onMain(1)), pushed("dev", r.c2))
}
