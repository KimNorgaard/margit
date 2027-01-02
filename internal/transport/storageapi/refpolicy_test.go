package storageapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const policyPath = "/-/api/v1/repos/acme/app/ref-policy"

// rule returns a rule as JSON, without ref.
func rule(ref string, approvals int) string {
	return fmt.Sprintf(`{"ref_raw":%q,"required_approvals":%d}`, base64.StdEncoding.EncodeToString([]byte(ref)), approvals)
}

func policyBody(revision string, rules ...string) string {
	return fmt.Sprintf(`{"revision":%q,"rules":[%s]}`, revision, strings.Join(rules, ","))
}

// policyOf returns the policy in r in short form, and its revision.
func policyOf(t *testing.T, r response) (rules, revision string) {
	t.Helper()
	var p storageapiv1.RefPolicy
	r.decode(t, http.StatusOK, &p)
	if p.Revision == nil || p.Rules == nil {
		t.Fatalf("body %s, want a revision and rules", r.body)
	}
	for _, r := range p.Rules {
		rules += fmt.Sprintf("%s=%d ", r.RefRaw, *r.RequiredApprovals)
	}
	return strings.TrimSpace(rules), *p.Revision
}

// policyText returns a stored policy in the short form of policyOf.
func policyText(p *margitv1.RefPolicy) string {
	rules := make([]string, 0, len(p.GetRules()))
	for _, r := range p.GetRules() {
		rules = append(rules, fmt.Sprintf("%s=%d", r.GetRef(), r.GetRequiredApprovals()))
	}
	return strings.Join(rules, " ")
}

// replays has verify replay the whole log of acme/app without a problem. Replay stops
// at an entry of an unknown type and reports no problem.
func (e *env) replays(token string) {
	e.t.Helper()
	var rep storageapiv1.VerifyReport
	e.do("POST", "/-/api/v1/repos/acme/app/verify", token, "").decode(e.t, http.StatusOK, &rep)
	if len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		stopped := "nowhere"
		if rep.ReplayStoppedAt != nil {
			stopped = fmt.Sprint("at entry ", *rep.ReplayStoppedAt)
		}
		e.t.Errorf("verify: %v, stopped %s, want no problem and a whole replay", rep.Problems, stopped)
	}
}

func newPolicyEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, builtin.New())
	e.org("acme")
	return e, e.repo("acme", "app", false)
}

// putPolicy expects PUT of body to succeed and returns the new revision.
func (e *env) putPolicy(body, want string) string {
	e.t.Helper()
	rules, revision := policyOf(e.t, e.do("PUT", policyPath, "appadmin", body))
	if rules != want {
		e.t.Fatalf("PUT %s = %q, want %q", body, rules, want)
	}
	return revision
}

// checkPolicy checks what GET answers.
func (e *env) checkPolicy(want, revision string) {
	e.t.Helper()
	if rules, got := policyOf(e.t, e.do("GET", policyPath, "appreader", "")); rules != want || got != revision {
		e.t.Errorf("GET = %q at %q, want %q at %q", rules, got, want, revision)
	}
}

// refuse sends body and expects status without a write.
func (e *env) refuse(id, name, body string, status int) {
	e.t.Helper()
	before := read(e.t, e, id)
	if r := e.do("PUT", policyPath, "appadmin", body); r.status != status {
		e.t.Errorf("%s: status %d, want %d: %s", name, r.status, status, r.body)
	}
	if after := read(e.t, e, id); after.Version != before.Version {
		e.t.Errorf("%s: the refused request changed the manifest", name)
	}
}

// TestRefPolicyRevisions covers the revision table of docs/adr/0093-ref-policy.md on
// the routes. A stale request with the stored rules succeeds without a write.
func TestRefPolicyRevisions(t *testing.T) {
	e, id := newPolicyEnv(t)
	e.checkPolicy("", "")
	if r := e.do("GET", policyPath, "appreader", ""); string(r.body) != `{"revision":"","rules":[]}` {
		t.Errorf("GET without a policy = %s", r.body)
	}
	const main, dev = "refs/heads/main", "refs/heads/dev"
	stale := "01ARYZ6S41TSV4RRFFQ69G5FZZ"
	e.refuse(id, "stale without a policy", policyBody(stale, rule(main, 1)), http.StatusConflict)

	// The rules of a request can have any order, and storage sorts them.
	first := e.putPolicy(policyBody("", rule(main, 1), rule(dev, 0)), dev+"=0 "+main+"=1")
	e.checkPolicy(dev+"=0 "+main+"=1", first)
	entry := lastEntry(t, e.s, id)
	if p := principals["appadmin"]; entry.GetSetRefPolicy().GetNew().GetRevision() != first || entry.GetSetRefPolicy().GetOld() != nil || entry.GetActor() != p.Subject {
		t.Errorf("entry %v, want the first policy by %s", entry, p.Subject)
	}
	before := read(t, e, id)
	if again := e.putPolicy(policyBody("", rule(dev, 0), rule(main, 1)), dev+"=0 "+main+"=1"); again != first || read(t, e, id).Version != before.Version {
		t.Errorf("stale and equal: revision %q, want %q and no write", again, first)
	}
	e.refuse(id, "stale and different", policyBody("", rule(main, 2)), http.StatusConflict)
	e.refuse(id, "stale and empty", policyBody(stale), http.StatusConflict)

	second := e.putPolicy(policyBody(first, rule(dev, 0), rule(main, 1)), dev+"=0 "+main+"=1")
	if second == first {
		t.Error("equal rules under the current revision kept it")
	}
	emptied := e.putPolicy(policyBody(second), "")
	if emptied == second || emptied == "" {
		t.Errorf("emptied policy has revision %q", emptied)
	}
	e.checkPolicy("", emptied)
	if m := read(t, e, id).Manifest; m.GetSchemaVersion() != manifest.RefPolicySchemaVersion || m.GetRefPolicy() == nil {
		t.Errorf("emptied policy: manifest %v, want version 4 with a policy", m)
	}

	e.replays("admin")
}

// Change A to B and lose the reply, let another admin set A again, then retry. The
// retry must not bring B back.
func TestRefPolicyLostReply(t *testing.T) {
	const main = "refs/heads/main"
	a, b := rule(main, 1), rule(main, 2)
	e, id := newPolicyEnv(t)
	atA := e.putPolicy(policyBody("", a), main+"=1")

	// The read-backs fail too, so the client gets no outcome.
	unreachable := make(chan struct{})
	broken := e.pod(func(c *storageapi.Config) {
		st := &lostReplies{Store: e.s, lost: unreachable}
		c.WAL = wal.NewWriter(st, wal.NewGuard(st, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	})
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, "PUT", broken.srv.URL+policyPath, strings.NewReader(policyBody(atA, b)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer appadmin")
	req.Header.Set("Content-Type", "application/json")
	go func() {
		<-unreachable
		cancel()
	}()
	if res, err := http.DefaultClient.Do(req); err == nil {
		_ = res.Body.Close()
		t.Fatalf("status %d, want no reply", res.StatusCode)
	}
	atB := read(t, e, id).Manifest.GetRefPolicy().GetRevision()
	if atB == atA {
		t.Fatal("the change to B didn't land")
	}

	// Without another change the same request succeeds and writes nothing.
	if again := e.putPolicy(policyBody(atA, b), main+"=2"); again != atB {
		t.Errorf("retry: revision %q, want %q", again, atB)
	}
	back := e.putPolicy(policyBody(atB, a), main+"=1")
	e.refuse(id, "retry after A returned", policyBody(atA, b), http.StatusConflict)
	e.checkPolicy(main+"=1", back)
}

// lostReplies stores the next manifest and loses the reply. Later reads of the
// manifest fail. It closes lost when the manifest is stored.
type lostReplies struct {
	*fake.Store
	lost chan struct{}
}

func (s *lostReplies) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if err == nil && strings.HasSuffix(key, "/manifest") {
		close(s.lost)
		return "", objectstore.ErrUnknownOutcome
	}
	return v, err
}

func (s *lostReplies) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	select {
	case <-s.lost:
		return nil, errors.New("unreachable")
	default:
		return s.Store.Get(ctx, key, v)
	}
}

// pod serves e's bucket from another pod, which has seen no manifest yet.
func (e *env) pod(change func(*storageapi.Config)) *env {
	e.t.Helper()
	p := newEnvWith(e.t, builtin.New(), func(c *storageapi.Config) {
		c.Store = e.s
		c.WAL = wal.NewWriter(e.s, wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now))), signingtest.Signer(), time.Now)
		change(c)
	})
	p.s = e.s
	return p
}

// TestRefPolicyRestore follows the restore steps of docs/adr/0093-ref-policy.md. The
// restore brings back policy A with its revision, and a PUT of B from before it
// arrives late, before or after the admin's own PUT, whose reply can get lost. The
// wanted rules must be there under a new revision before the repository reopens, and
// the late PUT must not change them afterwards.
func TestRefPolicyRestore(t *testing.T) {
	const (
		main             = "refs/heads/main"
		marker, restored = "initial-01JF000000000000000000000M", "restored-01JF000000000000000000000N"
	)
	b := rule(main, 2)
	for name, tc := range map[string]struct {
		set    bool     // Whether the backup has a policy.
		wanted []string // Its rules, and what the admin wants.
		show   string
	}{
		"policy":      {true, []string{rule(main, 1)}, main + "=1"},
		"empty rules": {true, nil, ""},
		"no policy":   {false, nil, ""},
	} {
		for with, review := range map[string]bool{"without review": false, "from before review": true} {
			for _, late := range []string{"before", "between", "after"} {
				t.Run(name+"/"+with+"/late PUT "+late, func(t *testing.T) {
					e, id := newPolicyEnv(t)
					var noted string
					if tc.set {
						noted = e.putPolicy(policyBody("", tc.wanted...), tc.show)
					}
					backup := read(t, e, id)

					// The restore loses these.
					live := e
					if review {
						waltest.EnableReview(t, e.s, signingtest.Signer(), id, marker)
						live = e.withMarker(id, marker)
					}
					live.putPolicy(policyBody(noted, b), main+"=2")
					e.restore(id, backup.Manifest)

					// The restored repository can never use review again, so its pods
					// have another marker.
					e = e.withMarker(id, restored)
					e.checkPolicy(tc.show, noted)
					delayed := policyBody(noted, b)
					if late == "before" {
						e.putPolicy(delayed, main+"=2")
					}

					// Step 1 reads the revision, and step 2 checks the result. A late
					// PUT between them makes the admin start again.
					_, revision := policyOf(t, e.do("GET", policyPath, "appadmin", ""))
					if late == "between" {
						e.putPolicy(delayed, main+"=2")
						e.refuse(id, "admin's PUT after the late one", policyBody(revision, tc.wanted...), http.StatusConflict)
						_, revision = policyOf(t, e.do("GET", policyPath, "appadmin", ""))
					}
					e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(id), Times: 1, Fault: fake.DropResponse()})
					renewed := e.putPolicy(policyBody(revision, tc.wanted...), tc.show)
					if again := e.putPolicy(policyBody(revision, tc.wanted...), tc.show); again != renewed || renewed == revision || renewed == noted {
						t.Errorf("revision %q, then %q, want the same new one", renewed, again)
					}

					e.refuse(id, "late PUT", delayed, http.StatusConflict)
					e.checkPolicy(tc.show, renewed)
				})
			}
		}
	}
}

// fill pushes refs with long names until the manifest of id has no room for an entry.
func (e *env) fill(id string) {
	e.t.Helper()
	for i := 0; ; i++ {
		snap := read(e.t, e, id)
		free := wal.MaxManifestSize - manifest.Size(snap.Manifest)
		if free < 100 {
			return
		}
		name := fmt.Sprintf("%s%03d", fillerPrefix, i)
		if pad := min(free-300, 500_000); pad > 0 {
			name += strings.Repeat("f", pad)
		}
		_, err := e.w.Push(e.t.Context(), wal.Actor{}, id, snap, []*margitv1.RefUpdate{{Ref: []byte(name), NewOid: strings.Repeat("a", 40)}}, nil, nil)
		if errors.Is(err, wal.ErrManifestTooLarge) {
			return
		} else if err != nil {
			e.t.Fatal(err)
		}
	}
}

// makeRoom deletes one of the refs that fill pushed.
func (e *env) makeRoom(w *wal.Writer, id string) {
	e.t.Helper()
	snap := read(e.t, e, id)
	for _, ref := range snap.Manifest.GetRefs() {
		if bytes.HasPrefix(ref.GetName(), []byte(fillerPrefix)) {
			if _, err := w.Push(e.t.Context(), wal.Actor{}, id, snap, []*margitv1.RefUpdate{{Ref: ref.GetName(), OldOid: ref.GetOid()}}, nil, nil); err != nil {
				e.t.Fatal(err)
			}
			return
		}
	}
	e.t.Fatal("the manifest isn't filled")
}

// refuseSize sends body and expects the code for a full manifest, without a write.
func (e *env) refuseSize(id, name, body string) {
	e.t.Helper()
	before := read(e.t, e, id)
	checkCode(e.t, name, e.do("PUT", policyPath, "appadmin", body), http.StatusConflict, "manifest_too_large")
	if after := read(e.t, e, id); after.Version != before.Version {
		e.t.Errorf("%s: the refused request changed the manifest", name)
	}
}

// A manifest without room refuses a change with a code of its own, still answers a
// request that changes nothing, and takes the same request once there is room.
func TestRefPolicyManifestTooLarge(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	first := e.putPolicy(policyBody("", rule(main, 1)), main+"=1")
	e.fill(id)
	e.refuseSize(id, "other rules", policyBody(first, rule(main, 2)))
	e.refuseSize(id, "equal rules", policyBody(first, rule(main, 1)))
	if again := e.putPolicy(policyBody("", rule(main, 1)), main+"=1"); again != first {
		t.Errorf("replay: revision %q, want %q", again, first)
	}

	// The other 409 has no code, because the client must read the policy again.
	checkCode(t, "stale", e.do("PUT", policyPath, "appadmin", policyBody("", rule(main, 2))), http.StatusConflict, "")
	e.makeRoom(e.w, id)
	e.putPolicy(policyBody(first, rule(main, 2)), main+"=2")
}

// After a restore to a full manifest, neither the admin's PUT nor a late one of B
// commits. Once there is room the late one can win, so the admin starts again with a GET
// and reopens only under a new revision. See
// docs/adr/0119-check-and-policy-manifest-cap.md.
func TestRefPolicyRestoreManifestTooLarge(t *testing.T) {
	const main = "refs/heads/main"
	a, b := rule(main, 1), rule(main, 2)
	for name, late := range map[string]bool{"late PUT first": true, "admin first": false} {
		t.Run(name, func(t *testing.T) {
			e, id := newPolicyEnv(t)
			noted := e.putPolicy(policyBody("", a), main+"=1")
			e.fill(id)
			backup := read(t, e, id)
			e.makeRoom(e.w, id)
			delayed := policyBody(noted, b)
			e.putPolicy(delayed, main+"=2")
			e.restore(id, backup.Manifest)

			// Writers that saw the newer manifest refuse the restored one.
			var w *wal.Writer
			e = e.pod(func(c *storageapi.Config) { w = c.WAL })
			e.refuseSize(id, "admin", policyBody(noted, a))
			e.refuseSize(id, "late PUT", delayed)
			e.checkPolicy(main+"=1", noted)
			e.makeRoom(w, id)
			if late {
				e.putPolicy(delayed, main+"=2")
				e.refuse(id, "admin's PUT after the late one", policyBody(noted, a), http.StatusConflict)
			}
			_, revision := policyOf(t, e.do("GET", policyPath, "appadmin", ""))
			renewed := e.putPolicy(policyBody(revision, a), main+"=1")
			if renewed == revision || renewed == noted {
				t.Errorf("revision %q, want a new one", renewed)
			}
			e.refuse(id, "late PUT after the renewal", delayed, http.StatusConflict)
			e.checkPolicy(main+"=1", renewed)
		})
	}
}

// withMarker serves e's bucket from a pod with marker for the repository id.
func (e *env) withMarker(id, marker string) *env {
	return e.pod(func(c *storageapi.Config) { c.WAL = c.WAL.WithReviewMarkers(map[string]string{id: marker}) })
}

// restore stores m over the manifest of id. The caller needs a new pod, because the
// old ones refuse a lower seq.
func (e *env) restore(id string, m *margitv1.Manifest) {
	e.t.Helper()
	b, err := manifest.Encode(id, proto.CloneOf(m))
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), manifest.Key(id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(read(e.t, e, id).Version)); err != nil {
		e.t.Fatal(err)
	}
}

// Rules that need approvals or checks can be set while review is off, or has ended after
// a restore, so an admin can always set a lost rule again.
func TestRefPolicyReviewEnded(t *testing.T) {
	const main, marker = "refs/heads/main", "initial-01JF000000000000000000000M"
	e, id := newPolicyEnv(t)
	off := e.putPolicy(policyBody("", ruleWithChecks(main, 0, "ci", "ci")), main+"=0")
	waltest.EnableReview(t, e.s, signingtest.Signer(), id, marker)
	revision := e.withMarker(id, marker).putPolicy(policyBody(off, rule(main, 1)), main+"=1")
	if m := read(t, e, id).Manifest; m.GetReview().GetThroughSeq() != m.GetSeq() {
		t.Errorf("the index ends at %d, want %d", m.GetReview().GetThroughSeq(), m.GetSeq())
	}
	e.withMarker(id, "restored-01JF000000000000000000000N").putPolicy(policyBody(revision, ruleWithChecks(main, 2, "ci", "ci")), main+"=2")
	m := read(t, e, id).Manifest
	if m.GetReview().GetThroughSeq() != m.GetSeq()-1 {
		t.Errorf("the index ends at %d, want the gap to start at %d", m.GetReview().GetThroughSeq(), m.GetSeq())
	}
	if n := len(m.GetRefPolicy().GetRules()[0].GetRequiredChecks()); n != 1 {
		t.Errorf("%d required checks, want 1", n)
	}
}

func TestRefPolicyRefused(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	raw := base64.StdEncoding.EncodeToString([]byte(main))
	many := make([]string, manifest.MaxRefPolicyRules+1)
	for i := range many {
		many[i] = rule(fmt.Sprintf("refs/heads/%03d", i), 0)
	}
	pairs := func(from, n int) []string {
		out := make([]string, 0, 2*n)
		for i := range n {
			out = append(out, fmt.Sprintf("ci/%03d", from+i), "ci")
		}
		return out
	}
	distinct := make([]string, 6)
	for i := range distinct {
		distinct[i] = ruleWithChecks(fmt.Sprintf("refs/heads/%d", i), 0, pairs(17*i, 17)...)
	}
	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"no revision":         {`{"rules":[]}`, http.StatusUnprocessableEntity},
		"null revision":       {`{"revision":null,"rules":[]}`, http.StatusUnprocessableEntity},
		"no rules":            {`{"revision":""}`, http.StatusUnprocessableEntity},
		"null rules":          {`{"revision":"","rules":null}`, http.StatusUnprocessableEntity},
		"no approvals":        {policyBody("", `{"ref_raw":"`+raw+`"}`), http.StatusUnprocessableEntity},
		"null approvals":      {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":null}`), http.StatusUnprocessableEntity},
		"null ref":            {policyBody("", `{"ref":null,"ref_raw":"`+raw+`","required_approvals":1}`), http.StatusUnprocessableEntity},
		"null raw ref":        {policyBody("", `{"ref_raw":null,"required_approvals":1}`), http.StatusUnprocessableEntity},
		"null checks":         {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":1,"required_checks":null}`), http.StatusUnprocessableEntity},
		"null check":          {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":1,"required_checks":[null]}`), http.StatusUnprocessableEntity},
		"null rule":           {policyBody("", "null"), http.StatusUnprocessableEntity},
		"null":                {`null`, http.StatusBadRequest},
		"no raw ref":          {policyBody("", `{"ref":"`+main+`","required_approvals":1}`), http.StatusUnprocessableEntity},
		"refs disagree":       {policyBody("", `{"ref":"refs/heads/dev","ref_raw":"`+raw+`","required_approvals":1}`), http.StatusUnprocessableEntity},
		"tag":                 {policyBody("", rule("refs/tags/v1", 1)), http.StatusUnprocessableEntity},
		"pattern":             {policyBody("", rule("refs/heads/*", 1)), http.StatusUnprocessableEntity},
		"101 approvals":       {policyBody("", rule(main, 101)), http.StatusUnprocessableEntity},
		"two rules, one ref":  {policyBody("", rule(main, 1), rule("refs/heads/a", 1), rule(main, 2)), http.StatusUnprocessableEntity},
		"one of two invalid":  {policyBody("", rule(main, 1), rule("refs/heads/a..b", 1)), http.StatusUnprocessableEntity},
		"101 rules":           {policyBody("", many...), http.StatusUnprocessableEntity},
		"over 60 KiB":         {policyBody("", rule(main, 1), rule("refs/heads/"+strings.Repeat("a", 26500), 1)), http.StatusUnprocessableEntity},
		"over the body limit": {policyBody("", rule("refs/heads/"+strings.Repeat("a", 60000), 1)), http.StatusRequestEntityTooLarge},
		"check, no reporter":  {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":0,"required_checks":[{"context":"ci"}]}`), http.StatusUnprocessableEntity},
		"check, no context":   {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":0,"required_checks":[{"reporter":"serviceaccount:ci"}]}`), http.StatusUnprocessableEntity},
		"check, null context": {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":0,"required_checks":[{"context":null,"reporter":"serviceaccount:ci"}]}`), http.StatusUnprocessableEntity},
		"check by a person":   {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":0,"required_checks":[{"context":"ci","reporter":"alice"}]}`), http.StatusUnprocessableEntity},
		"unknown check field": {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":0,"required_checks":[{"context":"ci","reporter":"serviceaccount:ci","optional":true}]}`), http.StatusBadRequest},
		"check twice":         {policyBody("", ruleWithChecks(main, 0, "ci", "a", "lint", "a", "ci", "a")), http.StatusUnprocessableEntity},
		"21 checks":           {policyBody("", ruleWithChecks(main, 0, pairs(0, 21)...)), http.StatusUnprocessableEntity},
		"101 distinct checks": {policyBody("", distinct...), http.StatusUnprocessableEntity},
		"signer version null": {`{"revision":"","rules":[],"ssh_signers_version":null}`, http.StatusUnprocessableEntity},
		"signer version -1":   {`{"revision":"","rules":[],"ssh_signers_version":-1}`, http.StatusUnprocessableEntity},
		"signer version 0":    {`{"revision":"","rules":[],"ssh_signers_version":0}`, http.StatusUnprocessableEntity},
		"signer version 2":    {`{"revision":"","rules":[],"ssh_signers_version":2}`, http.StatusUnprocessableEntity},
		"version above int32": {`{"revision":"","rules":[],"ssh_signers_version":2147483648}`, http.StatusUnprocessableEntity},
		"version max int64":   {`{"revision":"","rules":[],"ssh_signers_version":9223372036854775807}`, http.StatusUnprocessableEntity},
		"version overflow":    {`{"revision":"","rules":[],"ssh_signers_version":9223372036854775808}`, http.StatusBadRequest},
		"version fractional":  {`{"revision":"","rules":[],"ssh_signers_version":1.5}`, http.StatusBadRequest},
		"version string":      {`{"revision":"","rules":[],"ssh_signers_version":"1"}`, http.StatusBadRequest},
		"unknown field":       {policyBody("", `{"ref_raw":"`+raw+`","required_approvals":1,"force":true}`), http.StatusBadRequest},
		"negative approvals":  {policyBody("", rule(main, -1)), http.StatusBadRequest},
		"array":               {`[]`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) { e.refuse(id, name, tc.body, tc.want) })
	}
	e.checkPolicy("", "")

	// An empty list requires no check, and a name can be the text null.
	revision := e.putPolicy(policyBody("", `{"ref_raw":"`+raw+`","required_approvals":1,"required_checks":[]}`), main+"=1")
	null := "refs/heads/null"
	e.putPolicy(policyBody(revision, `{"ref":"`+null+`","ref_raw":"`+base64.StdEncoding.EncodeToString([]byte(null))+`","required_approvals":1}`), null+"=1")
}

// A client that removed the last pin can resend version 1. Its reply,
// like a GET of any unpinned policy, still has the old shape.
func TestRefPolicySignerVersion(t *testing.T) {
	e, id := newPolicyEnv(t)
	const empty = `{"revision":"","rules":[],"ssh_signers_version":1}`
	revision := e.putPolicy(empty, "")
	before := read(t, e, id).Version
	for _, r := range []response{
		e.do("PUT", policyPath, "appadmin", empty),
		e.do("GET", policyPath, "appreader", ""),
	} {
		if _, got := policyOf(t, r); got != revision || bytes.Contains(r.body, []byte("ssh_signers_version")) {
			t.Errorf("unpinned policy: %s", r.body)
		}
	}
	for _, rev := range []string{"", revision} {
		body := policyBody(rev, pinnedRule("refs/heads/main"))
		r := e.do("PUT", policyPath, "appadmin", body)
		if r.status != http.StatusUnprocessableEntity || !bytes.Contains(r.body, []byte("ssh_signers_version")) {
			t.Errorf("missing version: got %d %s", r.status, r.body)
		}
		want := http.StatusUnprocessableEntity
		if rev != revision {
			want = http.StatusConflict
		}
		e.refuse(id, "versioned pin", withSignerVersion(body), want)
	}
	if read(t, e, id).Version != before {
		t.Error("retry or refused pin changed the manifest")
	}
}

func withSignerVersion(body string) string {
	return strings.Replace(body, "{", `{"ssh_signers_version":1,`, 1)
}

func pinnedRule(ref string) string {
	return fmt.Sprintf(`{"ref":%q,"ref_raw":%q,"required_approvals":0,"required_ssh_signers":[{"account_id":"01ARYZ6S41TSV4RRFFQ69G5FAW","fingerprint":"SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}]}`,
		ref, base64.StdEncoding.EncodeToString([]byte(ref)))
}

// Release N can encounter pins written by N+1. Renewal, removal and replay
// must work even when no signer keys or accounts are available.
func TestRefPolicyPinned(t *testing.T) {
	const revision = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	const main = "refs/heads/main"
	e := newEnv(t, builtin.New())
	e.org("acme")
	id := e.repo("acme", "app", true)
	p := mainPolicy(revision, 0)
	p.GetRules()[0].RequiredSshSigners = []*margitv1.RequiredSSHSigner{
		{AccountId: "01ARYZ6S41TSV4RRFFQ69G5FAW", Fingerprint: make([]byte, 32)},
	}
	waltest.SetRefPolicy(t, e.s, signingtest.Signer(), id, p)

	if r := e.do("GET", policyPath, "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous GET: %d, want 401", r.status)
	}
	get := e.do("GET", policyPath, "appreader", "")
	want := withSignerVersion(policyBody(revision, pinnedRule(main)))
	if get.status != http.StatusOK || !sameJSON(t, string(get.body), want) {
		t.Fatalf("GET: %d %s, want %s", get.status, get.body, want)
	}

	e.refuse(id, "unversioned removal", policyBody(revision), http.StatusUnprocessableEntity)
	e.refuse(id, "stale unversioned removal", policyBody(""), http.StatusUnprocessableEntity)
	e.refuse(id, "move pin", withSignerVersion(policyBody(revision, pinnedRule("refs/heads/dev"))), http.StatusUnprocessableEntity)

	renew := string(get.body)
	r := e.do("PUT", policyPath, "appadmin", renew)
	_, next := policyOf(t, r)
	if next == revision || !sameJSON(t, string(r.body), strings.Replace(want, revision, next, 1)) {
		t.Fatalf("renewal: %s", r.body)
	}
	backup := read(t, e, id)
	if again := e.putPolicy(renew, main+"=0"); again != next || read(t, e, id).Version != backup.Version {
		t.Error("retry of renewal wrote again")
	}

	remove := withSignerVersion(policyBody(next))
	removed := e.putPolicy(remove, "")
	before := read(t, e, id).Version
	if again := e.putPolicy(remove, ""); again != removed || read(t, e, id).Version != before {
		t.Error("retry of removal wrote again")
	}
	e.refuse(id, "late renewal", renew, http.StatusConflict)
	if r := e.do("GET", policyPath, "", ""); r.status != http.StatusOK || !sameJSON(t, string(r.body), policyBody(removed)) {
		t.Errorf("anonymous GET after removal: %d %s", r.status, r.body)
	}
	e.replays("admin")

	// Renew the restored pins before reopening. A delayed copy of the
	// pre-restore removal must no longer match their revision.
	e.restore(id, backup.Manifest)
	e = e.withMarker(id, restoredMarker)
	get = e.do("GET", policyPath, "appadmin", "")
	if _, got := policyOf(t, get); got != next {
		t.Fatalf("restored revision %q, want %q", got, next)
	}
	renewed := e.putPolicy(string(get.body), main+"=0")
	if renewed == next {
		t.Fatal("renewing the restored pins kept their revision")
	}
	e.refuse(id, "late removal", remove, http.StatusConflict)
	get = e.do("GET", policyPath, "appreader", "")
	if get.status != http.StatusOK || !sameJSON(t, string(get.body), withSignerVersion(policyBody(renewed, pinnedRule(main)))) {
		t.Errorf("GET after late removal: %d %s", get.status, get.body)
	}
}

// GET needs read and PUT admin on the repository, and host:admin gives neither.
func TestRefPolicyPermissions(t *testing.T) {
	e, id := newPolicyEnv(t)
	e.repo("acme", "pub", true)
	const public = "/-/api/v1/repos/acme/pub/ref-policy"
	before := read(t, e, id).Version
	for _, tc := range []struct {
		path, token string
		get, put    int
	}{
		{policyPath, "", http.StatusUnauthorized, http.StatusUnauthorized},
		{policyPath, "nope", http.StatusUnauthorized, http.StatusUnauthorized},
		{policyPath, "other", http.StatusForbidden, http.StatusForbidden},
		{policyPath, "admin", http.StatusForbidden, http.StatusForbidden},
		{policyPath, "appreader", http.StatusOK, http.StatusForbidden},
		{public, "", http.StatusOK, http.StatusUnauthorized},
		{"/-/api/v1/repos/acme/ghost/ref-policy", "appreader", http.StatusForbidden, http.StatusForbidden},
		{"/-/api/v1/repos/acme/ghost/ref-policy", "acmeadmin", http.StatusNotFound, http.StatusNotFound},
	} {
		if r := e.do("GET", tc.path, tc.token, ""); r.status != tc.get {
			t.Errorf("GET %s as %q: status %d, want %d", tc.path, tc.token, r.status, tc.get)
		}
		if r := e.do("PUT", tc.path, tc.token, policyBody("")); r.status != tc.put {
			t.Errorf("PUT %s as %q: status %d, want %d", tc.path, tc.token, r.status, tc.put)
		}
	}
	if read(t, e, id).Version != before {
		t.Error("a refused PUT changed the manifest")
	}
}

// An admin who loses access while the body arrives can't set a policy.
func TestRefPolicyRechecksAccess(t *testing.T) {
	checks := 0
	e := newEnv(t, authz.Func(func(_ context.Context, _ authn.Principal, _ string, act authz.Action, _ authz.Resource) (bool, error) {
		checks++
		return act == authz.Admin && checks == 1, nil
	}))
	e.org("acme")
	id := e.repo("acme", "app", false)
	for _, body := range []string{policyBody(""), `{"revision":"","rules":[],"ssh_signers_version":2}`} {
		checks = 0
		e.refuse(id, "lost access", body, http.StatusForbidden)
		if checks != 2 {
			t.Errorf("%d access checks, want 2", checks)
		}
	}
}

// largestRules returns the rules that take the most bytes, with the most distinct checks,
// all by ci. The rule for releaseRef has 20 of them and needs no approvals.
func largestRules() []*margitv1.RefPolicyRule {
	refs := []string{"refs/heads/m\xff\xfe", "refs/heads/<&>\u2028\"q", releaseRef}
	for i := len(refs); i < manifest.MaxRefPolicyRules-1; i++ {
		refs = append(refs, fmt.Sprintf("refs/heads/%03d", i))
	}
	checks := func(from int) []*margitv1.RequiredCheck {
		out := make([]*margitv1.RequiredCheck, 20)
		for i := range out {
			out[i] = &margitv1.RequiredCheck{Context: fmt.Sprintf("<&>\u2028\"%03d", from+i), Reporter: ciSubject}
		}
		return out
	}
	rules := func(pad, contextPad int) []*margitv1.RefPolicyRule {
		out := make([]*margitv1.RefPolicyRule, 0, len(refs)+1)
		for i, ref := range append(slices.Clone(refs), "refs/heads/"+strings.Repeat("a", pad)) {
			r := &margitv1.RefPolicyRule{Ref: []byte(ref), RequiredApprovals: 100}
			if ref == releaseRef {
				r.RequiredApprovals = 0
			}
			if i < 5 {
				r.RequiredChecks = checks(i * 20)
			}
			out = append(out, r)
		}
		out[0].RequiredChecks[19].Context += strings.Repeat("a", contextPad)
		slices.SortFunc(out, func(a, b *margitv1.RefPolicyRule) int { return bytes.Compare(a.GetRef(), b.GetRef()) })
		return out
	}
	refused := func(pad, contextPad int) bool {
		return manifest.CheckRefPolicy(&margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: rules(pad, contextPad)}) != nil
	}
	// A byte more in a ref can add 5 bytes, because ref_raw is base64. A byte more in a
	// context adds one, so it fills the rest.
	pad := sort.Search(manifest.MaxRefPolicyJSON, func(n int) bool { return refused(n+1, 0) })
	return rules(pad, sort.Search(10, func(n int) bool { return refused(pad, n+1) }))
}

// The policy that takes the most bytes, with the most distinct checks, can be sent back
// as GET returned it, also with names that aren't UTF-8 or that JSON escapes.
func TestRefPolicyRoundTrip(t *testing.T) {
	e, id := newPolicyEnv(t)
	if _, err := e.w.SetRefPolicy(t.Context(), wal.Actor{}, id, read(t, e, id), "", largestRules()); err != nil {
		t.Fatal(err)
	}
	stored := read(t, e, id).Manifest.GetRefPolicy()

	r := e.do("GET", policyPath, "appreader", "")
	var p storageapiv1.RefPolicy
	r.decode(t, http.StatusOK, &p)
	if !slices.ContainsFunc(p.Rules, func(r storageapiv1.RefPolicyRule) bool {
		return *r.Ref == "refs/heads/m\uFFFD" && string(r.RefRaw) == "refs/heads/m\xff\xfe"
	}) {
		t.Error("no rule for the name that isn't UTF-8 with its replaced name")
	}

	// The limit measures the rules as this encoder writes them. It escapes U+2028, which
	// the body of the response doesn't.
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p.Rules); err != nil {
		t.Fatal(err)
	}
	if n := b.Len() - len("\n"); n != 61440 {
		t.Errorf("the rules of the largest policy take %d bytes, want 61440", n)
	}
	var got storageapiv1.RefPolicy
	e.do("PUT", policyPath, "appadmin", string(r.body)).decode(t, http.StatusOK, &got)
	after := read(t, e, id).Manifest.GetRefPolicy()
	if *got.Revision != after.GetRevision() || after.GetRevision() == stored.GetRevision() ||
		!slices.EqualFunc(after.GetRules(), stored.GetRules(), func(a, b *margitv1.RefPolicyRule) bool { return proto.Equal(a, b) }) {
		t.Error("the policy sent back isn't stored with the same rules under a new revision")
	}
}

// Checks are stored in one order whatever the order of the request, so a retry in
// another order writes nothing. A changed check is another rule.
func TestRefPolicyChecks(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	first := e.putPolicy(policyBody("", ruleWithChecks(main, 0, "lint", "b", "ci", "b", "ci", "a")), main+"=0")
	want := &margitv1.RefPolicyRule{Ref: []byte(main), RequiredChecks: []*margitv1.RequiredCheck{
		{Context: "ci", Reporter: "serviceaccount:a"}, {Context: "ci", Reporter: "serviceaccount:b"}, {Context: "lint", Reporter: "serviceaccount:b"},
	}}
	if got := read(t, e, id).Manifest.GetRefPolicy().GetRules(); len(got) != 1 || !proto.Equal(got[0], want) {
		t.Fatalf("stored %v, want %v", got, want)
	}

	before := read(t, e, id).Version
	if again := e.putPolicy(policyBody("", ruleWithChecks(main, 0, "ci", "a", "lint", "b", "ci", "b")), main+"=0"); again != first || read(t, e, id).Version != before {
		t.Errorf("retry: revision %q, want %q and no write", again, first)
	}
	e.refuse(id, "stale without the checks", policyBody("", rule(main, 0)), http.StatusConflict)
	e.refuse(id, "stale with another reporter", policyBody("", ruleWithChecks(main, 0, "ci", "a", "ci", "b", "lint", "a")), http.StatusConflict)

	r := e.do("GET", policyPath, "appreader", "")
	var p storageapiv1.RefPolicy
	r.decode(t, http.StatusOK, &p)
	if c := p.Rules[0].RequiredChecks; c == nil || !slices.Equal(*c, []storageapiv1.RequiredCheck{
		{Context: "ci", Reporter: "serviceaccount:a"}, {Context: "ci", Reporter: "serviceaccount:b"}, {Context: "lint", Reporter: "serviceaccount:b"},
	}) {
		t.Errorf("GET = %s", r.body)
	}

	// An admin can remove the checks, and the response then leaves the field out.
	e.putPolicy(policyBody(first, rule(main, 0)), main+"=0")
	if r := e.do("GET", policyPath, "appreader", ""); strings.Contains(string(r.body), "required_checks") {
		t.Errorf("GET without checks = %s", r.body)
	}
}

// ruleWithChecks is rule with required checks, given as pairs of a context and the name
// of a service account.
func ruleWithChecks(ref string, approvals int, pairs ...string) string {
	checks := make([]string, 0, len(pairs)/2)
	for p := range slices.Chunk(pairs, 2) {
		checks = append(checks, fmt.Sprintf(`{"context":%q,"reporter":"serviceaccount:%s"}`, p[0], p[1]))
	}
	return strings.TrimSuffix(rule(ref, approvals), "}") + `,"required_checks":[` + strings.Join(checks, ",") + "]}"
}

// A write that lands between the read and the CAS gives a conflict, and a store that
// never answers gives an unknown outcome.
func TestRefPolicyCASLost(t *testing.T) {
	const main = "refs/heads/main"
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"another write":   {objectstore.ErrPreconditionFailed, http.StatusConflict},
		"unknown outcome": {objectstore.ErrUnknownOutcome, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			e, id := newPolicyEnv(t)
			p := e.pod(func(c *storageapi.Config) {
				st := &overtaken{Store: e.s, err: tc.err, before: func() {
					if tc.want == http.StatusConflict {
						waltest.SetRefPolicy(t, e.s, signingtest.Signer(), id, mainPolicy("01ARYZ6S41TSV4RRFFQ69G5FAV", 2))
					}
				}}
				c.WAL = wal.NewWriter(st, wal.NewGuard(st, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
			})
			if r := p.do("PUT", policyPath, "appadmin", policyBody("", rule(main, 1))); r.status != tc.want {
				t.Errorf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
			for _, r := range read(t, e, id).Manifest.GetRefPolicy().GetRules() {
				if r.GetRequiredApprovals() == 1 {
					t.Error("the refused rules were stored")
				}
			}
		})
	}
}

// overtaken runs before once and fails every manifest write with err.
type overtaken struct {
	*fake.Store
	before func()
	err    error
}

func (s *overtaken) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if !strings.HasSuffix(key, "/manifest") {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	if s.before != nil {
		s.before()
		s.before = nil
	}
	return "", s.err
}
