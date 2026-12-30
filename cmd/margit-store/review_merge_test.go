package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const mergeCookie = "__Host-margit-review-merge"

// mergePod serves the start and the callback of a sign-in for a merge, and the page after
// it, with the parts that serve would give them. Only this fixture turns them on.
func mergePod(t *testing.T) *registerPod {
	t.Helper()
	p, f, cfg := reviewSetup(t)
	p.serveMerges(f, cfg, "web-1")
	return p
}

// mergeSetup replaces h's server with a pod that issues merge tickets, which uses the
// account directory through b. It returns the setup and the configuration for
// serveMerges. change edits the configuration.
func (h *reviewHost) mergeSetup(b accountBootstrap, change ...func(*storageapi.Config)) (*authSetup, storageapi.Config) {
	h.t.Helper()
	var f *authSetup
	var cfg storageapi.Config
	o := h.options(b, h.st, append(change, func(c *storageapi.Config) { c.SealMergeTicket = sealMergeTicket(f.key) })...)
	o.keep(&f, &cfg)
	h.srv = policyPod(h.t, h.idp, h.st, o)
	return f, cfg
}

// sealMergeTicket returns a storageapi.Config.SealMergeTicket with the pod's token key
// and clock. The route answers 500 to an error that doesn't wrap storageapi.ErrInvalid.
func sealMergeTicket(k token.Key) func(*margitv1.MergeTicket) (string, error) {
	return func(mt *margitv1.MergeTicket) (string, error) {
		s, err := token.SealMergeTicket(k, mt, time.Now())
		if errors.Is(err, token.ErrInvalid) {
			err = fmt.Errorf("%w: %w", storageapi.ErrInvalid, err)
		}
		return s, err
	}
}

// aliceMerge signs alice in to the forge, which gives her an account, and returns the
// merge of carol's pull request that the forge client clientID reserves for her. The IdP
// signs in alice from then on.
func (h *reviewHost) aliceMerge(clientID string) *margitv1.MergeBinding {
	h.t.Helper()
	h.idp.subject = func(string) string { return "alice" }
	newWriteSession(h.t, h.srv, h.idp, true)
	b := &margitv1.MergeBinding{
		OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA3", Marker: sessionMarker, ForgeClientId: clientID,
		RepoId: h.repo, PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA1", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2",
		SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), SourceOid: h.dev, TargetOid: h.main, MergeBase: h.main,
		ActorAccountId: h.binding("alice").GetAccountId(), ActorSubject: authn.HumanSubject(h.idp.URL, "alice"),
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return b
}

// askTicket asks h's pod for the ticket of b as the forge does.
func (h *reviewHost) askTicket(b *margitv1.MergeBinding, deadline time.Time) (string, error) {
	h.t.Helper()
	return client.New(h.srv.URL, nil, h.srv.Client()).IssueMergeTicket(h.t.Context(), "acme", "app", "forge:"+forgeSecret(7), storageapiv1.MergeTicketRequest{
		Binding: storageapiv1.MergeBinding{
			OperationId: b.GetOperationId(), RequestDigest: hex.EncodeToString(b.GetRequestDigest()), Marker: b.GetMarker(), ForgeClientId: b.GetForgeClientId(),
			RepositoryId: b.GetRepoId(), PullRequestId: b.GetPullRequestId(), VersionId: b.GetVersionId(),
			SourceRefRaw: b.GetSourceRef(), TargetRefRaw: b.GetTargetRef(), SourceOid: b.GetSourceOid(), TargetOid: b.GetTargetOid(), MergeBase: b.GetMergeBase(),
			ActorAccountId: b.GetActorAccountId(), ActorSubject: b.GetActorSubject(),
		},
		Deadline: deadline,
	})
}

// serveMerges replaces p's server with one that completes sign-ins for merges and shows
// their page, with the setup and the configuration of another pod's handlers. clientID is
// the one forge client that may act on the repository.
func (p *registerPod) serveMerges(f *authSetup, cfg storageapi.Config, clientID string) {
	t := p.t
	t.Helper()
	provider, err := f.provider(t.Context(), token.NewRevocationCache(p.st, time.Now), p.idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	clients, err := loadForgeClients(writeFile(t, "clients", fmt.Sprintf(
		`{"clients": [{"id": %q, "secret_sha384": ["%096x"], "repositories": [%q]}]}`, clientID, 1, p.repo)))
	if err != nil {
		t.Fatal(err)
	}
	hc := f.handlerConfig(provider, cfg.Audit, cfg.Log)
	hc.SealMergeLogin = func(ls *margitv1.LoginState) (string, error) { return token.SealMergeLogin(f.key, ls, time.Now()) }
	hc.Merges = mergeConfig(f, clients, cfg.Audit)
	mux := http.NewServeMux()
	mux.Handle("/-/auth/", oidc.NewHandler(hc))
	mux.Handle("/-/review/", reviewpage.NewHandler(reviewpage.Config{
		Access:    *f.approvals,
		Decider:   decide.Decider{Guard: cfg.Guard, WAL: cfg.WAL, Cache: cfg.Cache, Git: cfg.Git, Tracing: cfg.Tracing},
		ReadSlots: cfg.ReadSlots, Origin: f.publicURL, ForgeURL: f.reviewForgeURL, Log: cfg.Log,
		Merge: &reviewpage.MergeConfig{
			Open: func(s string) (*margitv1.MergeTicket, error) { return token.OpenMergeTicket(f.keys, s, time.Now()) },
			Start: func(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error {
				return oidc.StartMerge(hc, w, r, mt)
			},
			OpenConfirmation: func(s string) (*margitv1.MergeConfirmation, error) {
				return token.OpenMergeConfirmation(f.keys, s, time.Now())
			},
			Covers: clients.Covers,
			Merger: decide.Merger{Admit: policy.New(cfg.Authz), Refs: policy.RefChecker{}, CountApprovals: cfg.AccountStates.CountApprovals},
		},
	}))
	p.srv = httptest.NewTLSServer(requestid.Middleware(mux))
	t.Cleanup(p.srv.Close)
}

// mergeConfig completes a sign-in for a merge with the parts of f, as addApprovals does
// for an approval.
func mergeConfig(f *authSetup, clients *forgeclient.Clients, aw *audit.Writer) *oidc.MergeConfig {
	access := *f.approvals
	return &oidc.MergeConfig{
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenMergeLogin(f.keys, s, time.Now()) },
		CheckAccess: func(ctx context.Context, c oidc.Claims, issued time.Time, mt *margitv1.MergeTicket) error {
			return checkBrowserAccess(ctx, func(ctx context.Context) error {
				return access.CheckSignIn(ctx, authn.Principal{Subject: c.Subject, Groups: c.Groups, Scopes: c.Scopes}, issued, decide.BrowserVersion{
					Org: mt.GetOrg(), Repo: mt.GetRepo(), RepositoryID: mt.GetRepoId(), PullRequestID: mt.GetPullRequestId(), VersionID: mt.GetVersionId(),
				})
			})
		},
		Covers: clients.Covers,
		Issue: func(ctx context.Context, mt *margitv1.MergeTicket, subject string) (string, string, error) {
			cookie, id, err := token.IssueMergeConfirmation(ctx, aw, f.key, mt, subject, time.Now())
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
			}
			return cookie, id, err
		},
	}
}

// signInToMerge follows the link with a ticket for the repository and the client. Its
// digest is that of no merge.
func (p *registerPod) signInToMerge(repoID, clientID string, deadline time.Time) reply {
	p.t.Helper()
	return p.followTicket(repoID, clientID, deadline, make([]byte, 48))
}

// followTicket is signInToMerge with the digest that the forge computed.
func (p *registerPod) followTicket(repoID, clientID string, deadline time.Time, digest []byte) reply {
	p.t.Helper()
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		p.t.Fatal(err)
	}
	var k token.Key
	for _, k = range keys {
	}
	ticket, err := token.SealMergeTicket(k, &margitv1.MergeTicket{
		SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "app", RepoId: repoID,
		PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA1", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2", OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA3",
		ForgeClientId: clientID, Deadline: timestamppb.New(deadline), RequestDigest: digest,
	}, time.Now())
	if err != nil {
		p.t.Fatal(err)
	}
	return p.openTicket(ticket)
}

// openTicket follows the forge's redirect with ticket and signs in.
func (p *registerPod) openTicket(ticket string) reply {
	p.t.Helper()
	return p.followApproval(p.srv.URL+"/-/review/merge?"+url.Values{"ticket": {ticket}}.Encode(), p.srv)
}

// The ticket, the login state, the access check, the client file and the confirmation fit
// together, and every refusal leaves neither a cookie nor an event.
func TestReviewMergeSignIn(t *testing.T) {
	p := mergePod(t)
	deadline := time.Now().Add(15 * time.Minute)
	const other = "01ARYZ6S41TSV4RRFFQ69G5FA9"
	for name, tc := range map[string]struct {
		repo, client string
		alice        func(*sessionPerson)
		want         int
	}{
		"other repository ID": {other, "web-1", nil, http.StatusNotFound},
		"unlisted client":     {p.repo, "web-2", nil, http.StatusNotFound},
		"no access":           {p.repo, "web-1", func(s *sessionPerson) { s.denied = true }, http.StatusNotFound},
		"suspended":           {p.repo, "web-1", func(s *sessionPerson) { s.suspended = true }, http.StatusForbidden},
		"no account":          {p.repo, "web-1", func(s *sessionPerson) { s.account = "" }, http.StatusForbidden},
	} {
		saved := *p.alice
		if tc.alice != nil {
			tc.alice(p.alice)
		}
		got := p.signInToMerge(tc.repo, tc.client, deadline)
		*p.alice = saved
		if got.status != tc.want || setsCookie(got, mergeCookie) || len(p.grants()) != 0 {
			t.Errorf("%s: %d with %v and grants %v, want %d and nothing else\n%s", name, got.status, got.cookies, p.grants(), tc.want, got.body)
		}
	}

	got := p.signInToMerge(p.repo, "web-1", deadline)
	if got.status != http.StatusSeeOther || got.location != "/-/review/merge/confirm" || replyCookie(got, mergeCookie) == nil || setsCookie(got, reviewCookie) {
		t.Fatalf("%d to %q with %v\n%s", got.status, got.location, got.cookies, got.body)
	}
	g := p.grants()
	if len(g) != 1 || !g[0].GetExpires().AsTime().Equal(deadline) || g[0].GetPurpose() != margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE {
		t.Errorf("grants %v, want one for a merge until %v", g, deadline)
	}
}

// An access check that succeeds too late is no decision, as for an approval.
func TestReviewMergeAccessTimeout(t *testing.T) {
	p, setup, cfg := reviewSetup(t)
	for took, want := range map[time.Duration]error{
		writeAccessTimeout - time.Nanosecond: nil,
		writeAccessTimeout:                   context.DeadlineExceeded,
	} {
		synctest.Test(t, func(t *testing.T) {
			guard := wal.NewGuard(slowReads{p.st, manifest.Key(p.repo), took}, signingtest.Verifier(t, fake.New(nil)))
			f := *setup
			f.useRepos(repoAccess{names.NewCache(p.st), guard, p.alice}, reviewForge, token.NewRevocationCache(p.st, time.Now), cfg.WAL)
			start := time.Now()
			err := mergeConfig(&f, nil, nil).CheckAccess(t.Context(), oidc.Claims{Subject: authn.HumanSubject(p.idp.URL, "alice"), Scopes: []string{"acme/app:write"}}, start,
				&margitv1.MergeTicket{Org: "acme", Repo: "app", RepoId: p.repo, PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA1", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2"})
			if !errors.Is(err, want) || time.Since(start) != took {
				t.Errorf("%v after %v, want %v after %v", err, time.Since(start), want, took)
			}
		})
	}
}

// A first sign-in for a merge binds alice and writes one grant, also if bob's first
// sign-in overtakes it.
func TestReviewMergeFirstSignIn(t *testing.T) {
	for name, wantIntents := range map[string]int{"first try": 1, "lost race": 2} {
		t.Run(name, func(t *testing.T) {
			h := newReviewHost(t, "alice")
			b := h.b
			if wantIntents == 2 {
				b = h.overtaken()
			}
			f, cfg := h.mergeSetup(b)
			h.serveMerges(f, cfg, "web-1")
			if h.binding("alice") != nil {
				t.Fatal("alice has an account before she signs in")
			}

			deadline := time.Now().Add(15 * time.Minute)
			got := h.signInToMerge(h.repo, "web-1", deadline)
			c := replyCookie(got, mergeCookie)
			if got.status != http.StatusSeeOther || c == nil {
				t.Fatalf("%d with %v\n%s", got.status, got.cookies, got.body)
			}
			mc, err := token.OpenMergeConfirmation(f.keys, c.Value, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			alice, binding := authn.HumanSubject(h.idp.URL, "alice"), h.binding("alice")

			var intents, won, grants int
			for _, e := range auditEvents(t, h.st) {
				if e.GetRequestId() != got.requestID {
					if e.GetReviewGrant() != nil || e.GetActor() == alice {
						t.Errorf("event %v of another request", e)
					}
					continue
				}
				if e.GetActor() != alice {
					t.Errorf("event %v, want alice as its actor", e)
				}
				if i := e.GetAccountDirectoryIntent(); i != nil {
					intents++
					if e.GetId() == binding.GetEventId() && i.GetAccountId() == binding.GetAccountId() {
						won++
					}
					continue
				}
				grants++
				if g := e.GetReviewGrant(); g.GetTokenId() != mc.GetTokenId() || g.GetSubject() != alice || !g.GetExpires().AsTime().Equal(deadline) ||
					g.GetPurpose() != margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE {
					t.Errorf("event %v, want the grant of token %s until %v", e, mc.GetTokenId(), deadline)
				}
			}
			if grants != 1 || intents != wantIntents || won != 1 {
				t.Errorf("%d grants, %d intents and %d of them for the binding %v, want 1, %d and 1", grants, intents, won, binding, wantIntents)
			}
			if bob := h.binding("bob"); (bob != nil) != (wantIntents == 2) {
				t.Errorf("binding of bob %v with %d intents", bob, wantIntents)
			}
		})
	}
}

// alice signs in with the forge's ticket and gets the page with the form of that merge.
// Every request checks her, her access, the forge client and the person in the digest
// again. Neither the page nor a refusal commits anything or writes another grant.
func TestReviewMergeConfirm(t *testing.T) {
	h := newReviewHost(t, "alice")
	var lacks authz.Action
	f, cfg := h.mergeSetup(h.b, func(c *storageapi.Config) {
		allowed := c.Authz
		c.Authz = authz.Func(func(ctx context.Context, by authn.Principal, act authz.Action, res authz.Resource) (bool, error) {
			if lacks != 0 && act == lacks {
				return false, nil
			}
			return allowed.Check(ctx, by, act, res)
		})
	})
	b := h.aliceMerge("web-1")
	digest, account := b.GetRequestDigest(), b.GetActorAccountId()
	suspended := false
	accepts := f.approvals.Accepts
	f.approvals.Accepts = func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
		id, ok, err := accepts(ctx, subject, issued)
		return id, ok && !suspended, err
	}
	h.serveMerges(f, cfg, "web-1")
	registered := h.read().Version

	deadline := time.Now().Add(15 * time.Minute)
	got := h.followTicket(h.repo, "web-1", deadline, digest)
	c := replyCookie(got, mergeCookie)
	if got.status != http.StatusSeeOther || c == nil {
		t.Fatalf("callback: %d with %v\n%s", got.status, got.cookies, got.body)
	}
	mc, err := token.OpenMergeConfirmation(f.keys, c.Value, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	page := func() reply { return h.get(h.srv.URL+got.location, c) }

	shown := page()
	form := approvalFields(shown)
	want := url.Values{
		"form_token": {mc.GetFormToken()}, "operation_id": {"01ARYZ6S41TSV4RRFFQ69G5FA3"}, "forge_client_id": {"web-1"},
		"request_digest": {fmt.Sprintf("%x", digest)}, "account_id": {account}, "marker": {sessionMarker},
		"repository_id": {h.repo}, "pull_request_id": {"01ARYZ6S41TSV4RRFFQ69G5FA1"}, "version_id": {"01ARYZ6S41TSV4RRFFQ69G5FA2"},
		"source_ref_raw": {"cmVmcy9oZWFkcy9kZXY="}, "target_ref_raw": {"cmVmcy9oZWFkcy9tYWlu"},
		"source_oid": {h.dev}, "target_oid": {h.main}, "merge_base": {h.main},
	}
	if shown.status != http.StatusOK || form.Encode() != want.Encode() || !strings.Contains(shown.body, "Merge this version") || len(shown.cookies) != 0 {
		t.Fatalf("page: %d with the form\n%v, want\n%v\n%s", shown.status, form, want, shown.body)
	}

	refused := func(name string, r reply, status int, text string) {
		t.Helper()
		if r.status != status || !strings.Contains(r.body, text) || strings.Contains(r.body, "<form") || len(r.cookies) != 0 {
			t.Errorf("%s: %d with %v, want %d with %q and no form\n%s", name, r.status, r.cookies, status, text, r.body)
		}
	}
	const noRepository = "no such repository"
	for name, act := range map[string]authz.Action{"no Read": authz.Read, "no Write": authz.Write, "no ReadSelf": authz.ReadSelf} {
		lacks = act
		refused(name, page(), http.StatusNotFound, noRepository)
	}
	lacks = 0
	suspended = true
	refused("suspended", page(), http.StatusForbidden, "account")
	suspended = false

	// carol follows the link that the forge made for alice.
	h.idp.subject = func(string) string { return "carol" }
	other := h.followTicket(h.repo, "web-1", deadline, digest)
	if other.status != http.StatusSeeOther {
		t.Fatalf("carol's callback: %d\n%s", other.status, other.body)
	}
	refused("another person", h.get(h.srv.URL+other.location, replyCookie(other, mergeCookie)), http.StatusOK, "requested for another account")

	if r := page(); r.status != http.StatusOK || r.body != shown.body {
		t.Errorf("page after the refusals: %d, want the first one\n%s", r.status, r.body)
	}
	h.serveMerges(f, cfg, "web-2")
	refused("forge client without the repository", page(), http.StatusNotFound, noRepository)

	// A new pod has no old copy of the revocations.
	if err := token.RevokeID(t.Context(), h.st, mc.GetTokenId(), time.Now()); err != nil {
		t.Fatal(err)
	}
	f.approvals.Revoked = token.NewRevocationCache(h.st, time.Now).Revoked
	h.serveMerges(f, cfg, "web-1")
	refused("revoked", page(), http.StatusBadRequest, "no valid sign-in")

	if h.read().Version != registered {
		t.Error("a page changed the manifest")
	}
	if g := h.grants(); len(g) != 2 {
		t.Errorf("grants %v, want one for each callback", g)
	}
}

// A deadline that token.SealMergeTicket refuses is the caller's error, not a failure of
// the server.
func TestReviewMergeTicketDeadline(t *testing.T) {
	h := newReviewHost(t, "alice")
	h.mergeSetup(h.b)
	b := h.aliceMerge("forge")
	before := h.read().Version
	for name, ahead := range map[string]time.Duration{"passed": -time.Minute, "too far ahead": token.MaxMergeDeadline + time.Minute} {
		ticket, err := h.askTicket(b, time.Now().Add(ahead))
		e, ok := errors.AsType[*client.Error](err)
		if ticket != "" || !ok || e.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: got a ticket: %t, %v, want 422", name, ticket != "", err)
		}
	}

	// The client drops storage's message, so this shows that only the deadline was wrong.
	if _, err := h.askTicket(b, time.Now().Add(15*time.Minute)); err != nil {
		t.Errorf("15 minutes ahead: %v, want a ticket", err)
	}
	if h.read().Version != before {
		t.Error("a request for a ticket changed the manifest")
	}
}

// The forge gets a ticket for alice's merge from storage's route. She follows it, signs
// in, reads the page and presses its button. The merge is hers, under the credential of
// the one grant. Pressing it again gives the first receipt.
func TestReviewMergeFlow(t *testing.T) {
	h := newReviewHost(t, "alice")
	f, cfg := h.mergeSetup(h.b)
	b := h.aliceMerge("forge")
	ticket, err := h.askTicket(b, time.Now().Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	h.serveMerges(f, cfg, "forge")

	callback := h.openTicket(ticket)
	c := replyCookie(callback, mergeCookie)
	if callback.status != http.StatusSeeOther || c == nil {
		t.Fatalf("callback: %d with %v\n%s", callback.status, callback.cookies, callback.body)
	}
	page := h.get(h.srv.URL+callback.location, c)
	form := approvalFields(page)
	if page.status != http.StatusOK || len(form) == 0 || h.target() != h.main {
		t.Fatalf("page: %d with main at %s\n%s", page.status, h.target(), page.body)
	}
	press := func(origin, site string) reply {
		req := newRequest(t, http.MethodPost, h.srv.URL+callback.location, form)
		req.Header.Set("Origin", origin)
		req.Header.Set("Sec-Fetch-Site", site)
		req.AddCookie(c)
		return send(t, h.srv, req)
	}
	before := h.read()
	if r := press(reviewForge, "cross-site"); r.status != http.StatusForbidden || h.read().Version != before.Version {
		t.Errorf("from the forge: %d, want 403 and no commit\n%s", r.status, r.body)
	}

	first := press("null", "same-origin")
	after := h.read()
	if first.status != http.StatusOK || !strings.Contains(first.body, "<h1>Merge committed</h1>") || len(first.cookies) != 0 ||
		h.target() != h.dev || after.Manifest.GetSeq() != before.Manifest.GetSeq()+1 {
		t.Fatalf("merge: %d with %v, main at %s and seq %d after %d\n%s", first.status, first.cookies, h.target(), after.Manifest.GetSeq(), before.Manifest.GetSeq(), first.body)
	}
	entries := after.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	g := h.grants()
	if len(g) != 1 || e.GetPush().GetMerge().GetOperationId() != b.GetOperationId() ||
		e.GetActor() != b.GetActorSubject() || e.GetActorAccountId() != b.GetActorAccountId() || e.GetActorTokenId() != g[0].GetTokenId() {
		t.Errorf("entry %v and grants %v, want alice's merge under her one grant", e, g)
	}

	if again := press("null", "same-origin"); again.status != http.StatusOK || again.body != first.body {
		t.Errorf("again: %d, want the first answer\n%s", again.status, again.body)
	}
	if r := h.get(h.srv.URL+callback.location, c); !strings.Contains(r.body, "already ended") || strings.Contains(r.body, "<form") {
		t.Errorf("page after the merge: %d\n%s", r.status, r.body)
	}
	if h.read().Version != after.Version || len(h.grants()) != 1 {
		t.Error("the second form or the page changed the manifest or wrote a grant")
	}
}

// main requires one approval, and the only one is by alice, who then merges carol's pull
// request in the browser. A reviewer may merge, and the approval still counts. See
// docs/adr/0092-browser-merge.md.
func TestReviewMergeByReviewer(t *testing.T) {
	h := newReviewHost(t, "alice")
	rec, next := tracingtest.Collector(t)
	f, cfg := h.mergeSetup(h.b, func(c *storageapi.Config) { c.Tracing = rec })
	b := h.aliceMerge("forge")

	admin, _ := accountToken(t, adminAccount, time.Now(), "acme/app:admin")
	put, err := http.NewRequestWithContext(t.Context(), http.MethodPut, h.srv.URL+"/-/api/v1/repos/acme/app/ref-policy", strings.NewReader(
		`{"revision": "", "rules": [{"ref_raw": "cmVmcy9oZWFkcy9tYWlu", "required_approvals": 1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	put.Header.Set("Authorization", "Bearer "+admin)
	put.Header.Set("Content-Type", "application/json")
	if r := send(t, h.srv, put); r.status != http.StatusOK {
		t.Fatalf("set the ref policy: %d %s", r.status, r.body)
	}

	approve := h.signInToApprove(h.srv)
	ac, _ := h.confirmed(approve)
	if r := h.submit(h.srv, ac, approvalFields(h.get(h.srv.URL+approve.location, ac))); r.status != http.StatusOK {
		t.Fatalf("approve: %d\n%s", r.status, r.body)
	}
	if got := h.approvals(); len(got) != 1 || got[0].GetActorAccountId() != b.GetActorAccountId() {
		t.Fatalf("approvals %v, want one by the account that merges", got)
	}
	before := h.read()
	review, err := reviewindex.EvaluateMerge(t.Context(), h.st, reviewindex.Tree{
		RepoID: h.repo, ManifestVersion: before.Manifest.GetSchemaVersion(), Review: before.Manifest.GetReview(),
	}, b, []string{h.dev})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := cfg.AccountStates.CountApprovals(t.Context(), review); err != nil || n != 1 {
		t.Fatalf("%d approvals count, %v, want 1", n, err)
	}

	ticket, err := h.askTicket(b, time.Now().Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	h.serveMerges(f, cfg, "forge")
	callback := h.openTicket(ticket)
	c := replyCookie(callback, mergeCookie)
	if callback.status != http.StatusSeeOther || c == nil {
		t.Fatalf("callback: %d with the cookie: %t", callback.status, c != nil)
	}
	page := h.get(h.srv.URL+callback.location, c)
	form, ok := submittedForm(page.body, callback.location, "Merge this version")
	if page.status != http.StatusOK || !ok || h.read().Version != before.Version {
		t.Fatalf("page: %d with the form to merge: %t, want one and no commit yet", page.status, ok)
	}
	req := newRequest(t, http.MethodPost, h.srv.URL+callback.location, form)
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(c)
	merged := send(t, h.srv, req)
	after := h.read().Manifest
	if merged.status != http.StatusOK || !strings.Contains(merged.body, "<h1>Merge committed</h1>") ||
		h.target() != h.dev || after.GetSeq() != before.Manifest.GetSeq()+1 {
		t.Fatalf("merge: %d with main at %s and seq %d after %d\n%s", merged.status, h.target(), after.GetSeq(), before.Manifest.GetSeq(), merged.body)
	}
	entries := after.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetPush().GetMerge().GetOperationId() != b.GetOperationId() || e.GetActor() != b.GetActorSubject() || e.GetActorAccountId() != b.GetActorAccountId() {
		t.Errorf("entry %v, want the reviewer's merge %s", e, b.GetOperationId())
	}
	if rules := after.GetRefPolicy().GetRules(); len(rules) != 1 || string(rules[0].GetRef()) != "refs/heads/main" || rules[0].GetRequiredApprovals() != 1 {
		t.Errorf("rules %v after the merge, want 1 required approval on main", rules)
	}
	for _, root := range []string{"approval", "merge"} {
		trace := string(next())
		for _, want := range []string{"margit-store", root, "committed", "wal.publish", "manifest.cas"} {
			if !strings.Contains(trace, want) {
				t.Errorf("%s trace missing %s", root, want)
			}
		}
	}
}
