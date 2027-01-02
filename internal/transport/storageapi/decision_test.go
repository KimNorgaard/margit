package storageapi_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	decidedPull    = "01ARYZ6S41TSV4RRFFQ69G5FP9"
	decidedVersion = "01ARYZ6S41TSV4RRFFQ69G5FV9"
	decidedPath    = registerPath + "/" + decidedPull + "/versions/" + decidedVersion
	approvalsPath  = decidedPath + "/approvals"
	withdrawPath   = decidedPath + "/withdrawals"
)

// operation returns the operation ID number i.
func operation(i int) string { return fmt.Sprintf("01ARYZ6S41TSV4RRFFQ69H%04d", i) }

// decisionEnv is a registrationEnv with a pull request that alice opened and bob
// pushed the only commit of, so carol may approve it.
type decisionEnv struct {
	*registrationEnv
	source, target, mergeBase string
}

func newDecisionEnv(t *testing.T) *decisionEnv {
	t.Helper()
	r := newRegistrationEnv(t)
	src := r.source(r.repoID)
	base := src.commit(src.tree("100644 blob " + src.blob("base") + "\tf"))
	d := &decisionEnv{
		registrationEnv: r, mergeBase: base,
		source: src.commit(src.tree("100644 blob "+src.blob("proposed")+"\tf"), base),
		target: src.commit(src.tree("100644 blob "+src.blob("released")+"\tf"), base),
	}
	d.branch(src, "refs/heads/release", d.target, base, d.target)
	d.branch(src, "refs/heads/proposal", d.source, d.source)
	if _, err := r.registrar().PullRequest(t.Context(), registrant(alice, aliceID), r.repoID, r.id(decidedPull, decidedVersion),
		[]byte("refs/heads/proposal"), []byte("refs/heads/release"), register.Comparison{SourceOID: d.source, TargetOID: d.target, MergeBase: base}); err != nil {
		t.Fatal(err)
	}
	return d
}

// branch creates ref at oid as bob, who introduces commits.
func (d *decisionEnv) branch(src *source, ref, oid string, commits ...string) {
	d.t.Helper()
	data, index := src.packOf(src.objects(oid)...)
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		introduced := make([]wal.IntroducedCommit, len(commits))
		for i, c := range commits {
			introduced[i].OID = c
		}
		return introduced, nil
	}}
	if _, err := d.registrar().WAL.PushReview(d.t.Context(), wal.Actor{Subject: bob, AccountID: bobID}, d.repoID, read(d.t, d.env, d.repoID),
		[]*margitv1.RefUpdate{{Ref: []byte(ref), NewOid: oid}}, &wal.Pack{Data: strings.NewReader(string(data)), Index: strings.NewReader(string(index))}, nil, review); err != nil {
		d.t.Fatal(err)
	}
}

func (d *decisionEnv) approval(op int, withdrawalSeq uint64) fields {
	return fields{
		"repository_id": d.repoID, "marker": reviewMarker, "operation_id": operation(op),
		"source_ref_raw": []byte("refs/heads/proposal"), "target_ref_raw": []byte("refs/heads/release"),
		"source_oid": d.source, "target_oid": d.target, "merge_base": d.mergeBase, "latest_withdrawal_seq": withdrawalSeq,
	}
}

func (d *decisionEnv) withdrawal(op int, reviewer string) fields {
	return fields{"repository_id": d.repoID, "marker": reviewMarker, "operation_id": operation(op), "reviewer_account_id": reviewer}
}

// decision is a request to one of the two routes, which carol may send.
type decision struct {
	name, path string
	body       fields
}

func (d *decisionEnv) decisions() []decision {
	return []decision{{"approve", approvalsPath, d.approval(1, 0)}, {"withdraw", withdrawPath, d.withdrawal(2, carolID)}}
}

// receipt fails the test unless res is the receipt of body about carol's approval at
// the last seq, or at the given one.
func (d *decisionEnv) receipt(name string, res response, body fields, at ...uint64) uint64 {
	d.t.Helper()
	if res.status != http.StatusOK {
		d.t.Fatalf("%s: status %d, want 200: %s", name, res.status, res.body)
	}
	want := storageapiv1.ReviewReceipt{
		RepositoryId: d.repoID, Marker: reviewMarker, OperationId: fmt.Sprint(body["operation_id"]),
		PullRequestId: decidedPull, VersionId: decidedVersion, ReviewerAccountId: carolID,
		Seq: read(d.t, d.env, d.repoID).Manifest.GetSeq(),
	}
	if len(at) > 0 {
		want.Seq = at[0]
	}
	var got storageapiv1.ReviewReceipt
	res.decode(d.t, http.StatusOK, &got)
	if got != want {
		d.t.Errorf("%s: receipt %+v, want %+v", name, got, want)
	}
	return got.Seq
}

// The reviewer comes from the credential. The same request gets its first receipt
// after a withdrawal and on another pod, and a new approval has to name the
// withdrawal. No forge credential is needed.
func TestDecisionRoutes(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(func(c *storageapi.Config) { c.ForgeClients = nil })
	approve := d.approval(1, 0)
	res := sendJSON(e, approvalsPath, "carol", approve)
	approved := d.receipt("approve", res, approve)
	entry := lastEntry(t, d.s, d.repoID)
	if entry.GetApprove() == nil || entry.GetActor() != carol || entry.GetActorAccountId() != carolID ||
		entry.GetActorTokenId() != registrants.tokens["carol"].TokenID || entry.GetRequestId() != res.header.Get("X-Request-Id") {
		t.Errorf("entry %v, want an approval by carol", entry)
	}

	own := d.withdrawal(2, carolID)
	withdrawn := d.receipt("withdraw", sendJSON(e, withdrawPath, "carol", own), own)
	if entry := lastEntry(t, d.s, d.repoID); entry.GetWithdraw() == nil || entry.GetActorAccountId() != carolID {
		t.Errorf("entry %v, want a withdrawal by carol", entry)
	}
	other := d.registering(nil)
	d.unchanged("again", func() {
		d.receipt("approve again", sendJSON(other, approvalsPath, "carol", approve), approve, approved)
		d.receipt("withdraw again", sendJSON(other, withdrawPath, "carol", own), own, withdrawn)
		checkCode(t, "approval that names no withdrawal", sendJSON(e, approvalsPath, "carol", d.approval(3, 0)), http.StatusConflict, "decision_refused")
	})
	renewed := d.approval(3, withdrawn)
	d.receipt("approve after the withdrawal", sendJSON(e, approvalsPath, "carol", renewed), renewed)

	byAdmin := d.withdrawal(4, carolID)
	d.receipt("withdraw as an admin", sendJSON(e, withdrawPath, "alice", byAdmin), byAdmin)
	if entry := lastEntry(t, d.s, d.repoID); entry.GetActorAccountId() != aliceID || entry.GetWithdraw().GetReviewerAccountId() != carolID {
		t.Errorf("entry %v, want carol's approval withdrawn by alice", entry)
	}

	// Carol doesn't know the seq of alice's withdrawal, and learns a newer one from a
	// withdrawal by carol.
	checkCode(t, "approval that names the older withdrawal", sendJSON(e, approvalsPath, "carol", d.approval(5, withdrawn)), http.StatusConflict, "decision_refused")
	own = d.withdrawal(6, carolID)
	withdrawn = d.receipt("withdraw after the admin", sendJSON(e, withdrawPath, "carol", own), own)
	renewed = d.approval(7, withdrawn)
	d.receipt("approve after the admin's withdrawal", sendJSON(e, approvalsPath, "carol", renewed), renewed)
}

// With the built-in authorizer, both routes need Write and an account before the body
// is read. A forge credential
// adds nothing, and only an admin withdraws someone else's approval.
func TestDecisionPermissions(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(nil)
	d.unchanged("refused callers", func() {
		for _, q := range d.decisions() {
			for token, want := range map[string]int{
				"": http.StatusUnauthorized, "nope": http.StatusUnauthorized, forgeCredential: http.StatusUnauthorized,
				"reads": http.StatusForbidden, "unscoped": http.StatusForbidden, "hostonly": http.StatusForbidden,
				"robot": http.StatusForbidden, "unbound": http.StatusForbidden,
			} {
				checkCode(t, q.name+", "+token, sendJSON(e, q.path, token, q.body, forgeCredential), want, "")
				checkCode(t, q.name+", malformed, "+token, sendRaw(e, q.path, token, content{"text/plain", "{"}, forgeCredential), want, "")
			}
		}
		checkCode(t, "another reviewer", sendJSON(e, withdrawPath, "carol", d.withdrawal(1, aliceID), forgeCredential), http.StatusForbidden, "")
	})
}

// An approval records when the credential was issued, which only a ULID tells. A
// withdrawal records no such time.
func TestApproveNeedsIssueTime(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(func(c *storageapi.Config) {
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			return authn.Principal{Subject: carol, TokenID: "opaque", Scopes: []string{"acme/*:write"}}, carolID, nil
		})
	})
	d.unchanged("approve", func() {
		checkCode(t, "approve", sendJSON(e, approvalsPath, "carol", d.approval(1, 0)), http.StatusForbidden, "")
	})
	own := d.withdrawal(2, carolID)
	d.receipt("withdraw", sendJSON(e, withdrawPath, "carol", own), own)
}

// Every value is required, also the statement that there is no withdrawal.
func TestDecisionBody(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(nil)
	d.unchanged("refused bodies", func() {
		for _, q := range d.decisions() {
			for name, tc := range map[string]struct {
				body content
				want int
			}{
				"text":      {content{"text/plain", `{}`}, http.StatusUnsupportedMediaType},
				"malformed": {content{"application/json", `{`}, http.StatusBadRequest},
				"empty":     {content{"application/json", `{}`}, http.StatusUnprocessableEntity},
			} {
				checkCode(t, q.name+", "+name, sendRaw(e, q.path, "carol", tc.body), tc.want, "")
			}
			for _, field := range []string{"account_id", "reviewer_subject", "withdrawer_account_id", "request_digest", "approval", "pull_request_id"} {
				checkCode(t, q.name+", "+field, sendJSON(e, q.path, "carol", q.body.with(field, aliceID)), http.StatusBadRequest, "")
			}
			for field := range q.body {
				missing := maps.Clone(q.body)
				delete(missing, field)
				checkCode(t, q.name+", no "+field, sendJSON(e, q.path, "carol", missing), http.StatusUnprocessableEntity, "")
				checkCode(t, q.name+", null "+field, sendJSON(e, q.path, "carol", q.body.with(field, nil)), http.StatusUnprocessableEntity, "")
			}
			for _, field := range []string{"repository_id", "operation_id", "reviewer_account_id", "source_oid", "target_oid", "merge_base"} {
				if _, ok := q.body[field]; ok {
					checkCode(t, q.name+", invalid "+field, sendJSON(e, q.path, "carol", q.body.with(field, "1")), http.StatusUnprocessableEntity, "")
				}
			}
			suffix := q.path[strings.LastIndex(q.path, "/"):]
			for _, path := range []string{registerPath + "/1/versions/" + decidedVersion, registerPath + "/" + decidedPull + "/versions/1"} {
				checkCode(t, q.name+" at "+path, sendJSON(e, path+suffix, "carol", q.body), http.StatusUnprocessableEntity, "")
			}
		}
		checkCode(t, "reviewer in an approval", sendJSON(e, approvalsPath, "carol", d.approval(1, 0).with("reviewer_account_id", carolID)), http.StatusBadRequest, "")
		checkCode(t, "tag", sendJSON(e, approvalsPath, "carol", d.approval(1, 0).with("source_ref_raw", []byte("refs/tags/v1"))), http.StatusUnprocessableEntity, "")
		for _, seq := range []any{-1, 1.5, "0"} {
			checkCode(t, fmt.Sprintf("latest_withdrawal_seq %v", seq), sendJSON(e, approvalsPath, "carol", d.approval(1, 0).with("latest_withdrawal_seq", seq)), http.StatusBadRequest, "")
		}
	})
}

func TestDecisionRefused(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(nil)
	restored := d.pod(restoredMarker, func(c *storageapi.Config) { c.Authn = registrants })
	unknown := registerPath + "/" + decidedPull + "/versions/" + unknownID
	d.unchanged("refusals", func() {
		refused := func(name string, res response) {
			t.Helper()
			checkCode(t, name, res, http.StatusConflict, "decision_refused")
		}
		for _, q := range d.decisions() {
			refused(q.name+", another repository's ID", sendJSON(e, q.path, "carol", q.body.with("repository_id", d.other)))
			refused(q.name+", another marker", sendJSON(e, q.path, "carol", q.body.with("marker", restoredMarker)))
			refused(q.name+", restored pod", sendJSON(restored, q.path, "carol", q.body))
			checkCode(t, q.name+", missing repository", sendJSON(e, strings.Replace(q.path, "/app/", "/ghost/", 1), "carol", q.body), http.StatusNotFound, "")
		}
		refused("opener", sendJSON(e, approvalsPath, "alice", d.approval(1, 0)))
		refused("another withdrawal", sendJSON(e, approvalsPath, "carol", d.approval(1, 7)))
		refused("unregistered version", sendJSON(e, unknown+"/approvals", "carol", d.approval(1, 0)))
		for field, v := range map[string]any{
			"source_ref_raw": []byte("refs/heads/main"), "target_ref_raw": []byte("refs/heads/main"),
			"source_oid": d.target, "target_oid": d.source, "merge_base": d.source,
		} {
			refused("another "+field, sendJSON(e, approvalsPath, "carol", d.approval(1, 0).with(field, v)))
		}
		checkCode(t, "withdrawal of an unregistered version", sendJSON(e, unknown+"/withdrawals", "carol", d.withdrawal(1, carolID)), http.StatusNotFound, "not_registered")
	})

	first := d.approval(1, 0)
	d.receipt("approve", sendJSON(e, approvalsPath, "carol", first), first)
	d.unchanged("operation ID used again", func() {
		checkCode(t, "other values", sendJSON(e, approvalsPath, "carol", d.approval(1, 7)), http.StatusConflict, "operation_reused")
		checkCode(t, "other kind", sendJSON(e, withdrawPath, "carol", d.withdrawal(1, carolID)), http.StatusConflict, "operation_reused")
	})
}

// A version without its pull request, or a missing one that the pull request names as
// its first, is damage, so the answer doesn't say that it isn't registered. Another
// missing version of the same pull request isn't registered.
func TestWithdrawDamagedRegistration(t *testing.T) {
	d := newDecisionEnv(t)
	version, err := reviewindex.VersionRecord(unknownID, decidedVersion, 1, &margitv1.ReviewVersion{
		AuthorAccountId: aliceID, AuthorSubject: alice, SourceOid: d.source, TargetOid: d.target, MergeBase: d.mergeBase,
	})
	if err != nil {
		t.Fatal(err)
	}
	const opened = "01JF000000000000000000000F"
	pullRequest, err := reviewindex.PullRequestRecord(opened, &margitv1.ReviewPullRequest{
		OpenerAccountId: aliceID, OpenerSubject: alice,
		SourceRef: []byte("refs/heads/proposal"), TargetRef: []byte("refs/heads/release"), FirstVersionId: decidedVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	waltest.AddReviewRecord(t, d.s, signingtest.Signer(), d.repoID, version)
	waltest.AddReviewRecord(t, d.s, signingtest.Signer(), d.repoID, pullRequest)
	e := d.registering(nil)
	d.unchanged("damaged registrations", func() {
		for name, tc := range map[string]struct {
			pullRequest, version string
			status               int
			code                 string
		}{
			"no pull request":  {unknownID, decidedVersion, http.StatusInternalServerError, ""},
			"no first version": {opened, decidedVersion, http.StatusInternalServerError, ""},
			"neither":          {unknownID, unknownID, http.StatusNotFound, "not_registered"},
			"no later version": {opened, unknownID, http.StatusNotFound, "not_registered"},
		} {
			path := registerPath + "/" + tc.pullRequest + "/versions/" + tc.version + "/withdrawals"
			checkCode(t, name, sendJSON(e, path, "carol", d.withdrawal(1, carolID)), tc.status, tc.code)
		}
	})
}

// Every attempt checks the whole access twice, also for a receipt, and a failed check
// is never answered as an outcome of the commit.
func TestDecisionReauthorized(t *testing.T) {
	carolNow := registrants.tokens["carol"]
	renewed := carolNow
	renewed.TokenID = "01JF0000000000000000000005"
	for name, tc := range map[string]struct {
		p       authn.Principal
		account string
		err     error
		want    int
	}{
		"revoked or suspended": {authn.Principal{}, "", authn.ErrUnauthenticated, http.StatusUnauthorized},
		"no scope":             {registrants.tokens["unscoped"], carolID, nil, http.StatusForbidden},
		"account gone":         {carolNow, "", nil, http.StatusForbidden},
		"another account":      {carolNow, bobID, nil, http.StatusForbidden},
		"another token":        {renewed, carolID, nil, http.StatusForbidden},
		"error like a conflict": {
			authn.Principal{}, "", fmt.Errorf("directory: %w", wal.ErrConflict), http.StatusInternalServerError,
		},
		"error like unknown": {
			authn.Principal{}, "", fmt.Errorf("directory: %w", wal.ErrUnknownOutcome), http.StatusInternalServerError,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDecisionEnv(t)
			calls, changed, cas := 0, 0, 0
			e := d.registering(func(c *storageapi.Config) {
				c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
					if calls++; calls == changed {
						return tc.p, tc.account, tc.err
					}
					return carolNow, carolID, nil
				})
				d.racing(c, func() {
					if cas++; cas == 1 {
						d.commit()
					}
				})
			})

			// The route checks once, and each attempt twice.
			for _, q := range d.decisions() {
				for changed = 2; changed <= 5; changed++ {
					calls, cas = 0, 0
					checkCode(t, fmt.Sprintf("%s, check %d", q.name, changed), sendJSON(e, q.path, "carol", q.body), tc.want, "")
					if wantCAS := (changed - 2) / 2; calls != changed || cas != wantCAS {
						t.Errorf("%s, check %d: %d checks and %d CASes, want %d", q.name, changed, calls, cas, wantCAS)
					}
				}
				changed = 0
				d.receipt(q.name, sendJSON(e, q.path, "carol", q.body), q.body)
				d.unchanged("again", func() {
					for changed = 2; changed <= 3; changed++ {
						calls = 0
						checkCode(t, fmt.Sprintf("%s again, check %d", q.name, changed), sendJSON(e, q.path, "carol", q.body), tc.want, "")
					}
				})
			}
		})
	}
}

// The route lets Write or Admin through before it reads the body, and every check of
// an attempt then needs the one that fits the approval. The authorizer grants each
// action on its own, so Admin doesn't imply Write as in the built-in one.
func TestWithdrawActions(t *testing.T) {
	d := newDecisionEnv(t)
	var granted, acts []authz.Action
	var checkErr error
	left := 0
	e := d.registering(func(c *storageapi.Config) {
		c.Authz = authz.Func(func(_ context.Context, _ authn.Principal, _ string, act authz.Action, _ authz.Resource) (bool, error) {
			acts = append(acts, act)
			if checkErr != nil {
				return false, checkErr
			}
			if !slices.Contains(granted, act) || left == 0 {
				return false, nil
			}
			left--
			return true, nil
		})
	})
	const write, admin = authz.Write, authz.Admin
	type actions = []authz.Action
	malformed, long := content{"application/json", "{"}, content{"application/json", strings.Repeat(" ", 64<<10+1)}

	d.unchanged("refused", func() {
		for name, tc := range map[string]struct {
			token   string
			body    any
			granted actions
			// left is how many checks may pass before access is lost.
			left   int
			err    error
			status int
			want   actions
		}{
			"nothing granted":             {"alice", d.withdrawal(1, carolID), nil, 9, nil, http.StatusForbidden, actions{write, admin}},
			"nothing granted, malformed":  {"alice", malformed, nil, 9, nil, http.StatusForbidden, actions{write, admin}},
			"write, another's":            {"carol", d.withdrawal(1, aliceID), actions{write}, 9, nil, http.StatusForbidden, actions{write, admin}},
			"admin, own":                  {"carol", d.withdrawal(1, carolID), actions{admin}, 9, nil, http.StatusForbidden, actions{write, admin, write}},
			"admin lost before the read":  {"alice", d.withdrawal(1, carolID), actions{admin}, 1, nil, http.StatusForbidden, actions{write, admin, admin}},
			"admin lost after the read":   {"alice", d.withdrawal(1, carolID), actions{admin}, 2, nil, http.StatusForbidden, actions{write, admin, admin, admin}},
			"write lost after the read":   {"carol", d.withdrawal(1, carolID), actions{write}, 2, nil, http.StatusForbidden, actions{write, write, write}},
			"admin, malformed":            {"alice", malformed, actions{admin}, 9, nil, http.StatusBadRequest, actions{write, admin}},
			"admin, too large":            {"alice", long, actions{admin}, 9, nil, http.StatusRequestEntityTooLarge, actions{write, admin}},
			"admin, service account":      {"robot", malformed, actions{admin}, 9, nil, http.StatusForbidden, actions{write, admin}},
			"admin, no account":           {"unbound", malformed, actions{admin}, 9, nil, http.StatusForbidden, actions{write, admin}},
			"admin, anonymous":            {"", malformed, actions{admin}, 9, nil, http.StatusUnauthorized, nil},
			"admin, failed authorization": {"alice", malformed, actions{admin}, 9, errors.New("engine down"), http.StatusInternalServerError, actions{write}},
		} {
			granted, left, checkErr, acts = tc.granted, tc.left, tc.err, nil
			var res response
			switch body := tc.body.(type) {
			case content:
				res = sendRaw(e, withdrawPath, tc.token, body)
			case fields:
				res = sendJSON(e, withdrawPath, tc.token, body)
			}
			checkCode(t, name, res, tc.status, "")
			if !slices.Equal(acts, tc.want) {
				t.Errorf("%s: checks %v, want %v", name, acts, tc.want)
			}
		}

		// Only a withdrawal can do without Write.
		granted, left, checkErr, acts = actions{admin}, 9, nil, nil
		checkCode(t, "approve as an admin", sendJSON(e, approvalsPath, "carol", d.approval(1, 0)), http.StatusForbidden, "")
		if !slices.Equal(acts, actions{write}) {
			t.Errorf("approve as an admin: checks %v, want only Write", acts)
		}
	})

	for name, tc := range map[string]struct {
		token   string
		op      int
		granted actions
		want    actions
	}{
		"admin without write": {"alice", 2, actions{admin}, actions{write, admin, admin, admin}},
		"admin and write":     {"alice", 3, actions{write, admin}, actions{write, admin, admin}},
		"own with write":      {"carol", 4, actions{write}, actions{write, write, write}},
	} {
		body := d.withdrawal(tc.op, carolID)

		// The second send gets the receipt of the first.
		for _, send := range []string{"new", "again"} {
			granted, left, acts = tc.granted, 9, nil
			d.receipt(name+", "+send, sendJSON(e, withdrawPath, tc.token, body), body)
			if !slices.Equal(acts, tc.want) {
				t.Errorf("%s, %s: checks %v, want %v", name, send, acts, tc.want)
			}
		}
	}
}

func TestDecisionConflict(t *testing.T) {
	d := newDecisionEnv(t)
	losses, cas := 0, 0
	e := d.registering(func(c *storageapi.Config) {
		d.racing(c, func() {
			if cas++; cas <= losses {
				d.commit()
			}
		})
	})
	for _, q := range d.decisions() {
		losses, cas = 100, 0
		checkCode(t, q.name, sendJSON(e, q.path, "carol", q.body), http.StatusConflict, "decision_conflict")
		if cas != 6 {
			t.Errorf("%s: %d CASes, want 6", q.name, cas)
		}
		losses, cas = 1, 0
		d.receipt(q.name+", one lost race", sendJSON(e, q.path, "carol", q.body), q.body)
	}
}

// After an unknown outcome the same request finds the receipt.
func TestDecisionUnknownOutcome(t *testing.T) {
	d := newDecisionEnv(t)
	key := manifest.Key(d.repoID)
	armed := false
	e := d.registering(func(c *storageapi.Config) {
		d.racing(c, func() {
			if armed {
				armed = false
				d.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
				d.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
			}
		})
	})
	for _, q := range d.decisions() {
		armed = true
		checkCode(t, q.name, sendJSON(e, q.path, "carol", q.body), http.StatusServiceUnavailable, "outcome_unknown")
		d.unchanged("recovery", func() {
			d.receipt(q.name+", sent again", sendJSON(e, q.path, "carol", q.body), q.body)
		})
	}
}

// A new approval runs git and needs a read slot. A replay and a withdrawal need none.
func TestApproveTakesReadSlot(t *testing.T) {
	d := newDecisionEnv(t)
	slots := make(chan struct{}, 1)
	e := d.registering(func(c *storageapi.Config) { c.ReadSlots = slots })
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	first := d.approval(1, 0)
	slots <- struct{}{}
	d.unchanged("no slot", func() {
		res := sendJSON(e, approvalsPath, "carol", first)
		checkCode(t, "no slot", res, http.StatusTooManyRequests, "")
		if res.header.Get("Retry-After") != "10" || !res.close {
			t.Errorf("Retry-After %q, close %v, want 10 and a closed connection", res.header.Get("Retry-After"), res.close)
		}
	})
	<-slots
	approved := d.receipt("slot freed", sendJSON(e, approvalsPath, "carol", first), first)
	if len(slots) != 0 {
		t.Fatal("the slot is still held")
	}
	slots <- struct{}{}
	own := d.withdrawal(2, carolID)
	d.receipt("withdraw", sendJSON(e, withdrawPath, "carol", own), own)
	d.receipt("again", sendJSON(e, approvalsPath, "carol", first), first, approved)
}

// At the manifest cap a new approval has its own code, and a replay and a withdrawal
// still work.
func TestApproveManifestTooLarge(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(nil)
	first := d.approval(1, 0)
	approved := d.receipt("with room", sendJSON(e, approvalsPath, "carol", first), first)
	for i := 0; ; i++ {
		free := wal.MaxManifestSize - manifest.Size(read(t, d.env, d.repoID).Manifest)
		if free < 100 {
			break
		}
		name := fmt.Sprintf("refs/heads/%03d", i)
		if pad := min(free-300, 500_000); pad > 0 {
			name += strings.Repeat("f", pad)
		}
		if err := d.push(&margitv1.RefUpdate{Ref: []byte(name), NewOid: d.second.MergeBase}); errors.Is(err, wal.ErrManifestTooLarge) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	d.unchanged("at the cap", func() {
		checkCode(t, "new approval", sendJSON(e, approvalsPath, "carol", d.approval(2, 0)), http.StatusConflict, "manifest_too_large")
		d.receipt("again", sendJSON(e, approvalsPath, "carol", first), first, approved)
	})
	own := d.withdrawal(3, carolID)
	d.receipt("withdraw", sendJSON(e, withdrawPath, "carol", own), own)
}
