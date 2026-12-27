package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const mergeCookie = "__Host-margit-review-merge"

// mergePod serves the start and the callback of a sign-in for a merge with the parts
// that serve would give them. Only this fixture turns them on.
func mergePod(t *testing.T) *registerPod {
	t.Helper()
	p, f, cfg := reviewSetup(t)
	p.serveMerges(f, cfg)
	return p
}

// serveMerges replaces p's server with one that also completes sign-ins for merges, with
// the setup and the configuration of another pod's handlers.
func (p *registerPod) serveMerges(f *authSetup, cfg storageapi.Config) {
	t := p.t
	t.Helper()
	provider, err := f.provider(t.Context(), token.NewRevocationCache(p.st, time.Now), p.idp.Client())
	if err != nil {
		t.Fatal(err)
	}
	clients, err := loadForgeClients(writeFile(t, "clients", fmt.Sprintf(
		`{"clients": [{"id": "web-1", "secret_sha384": ["%096x"], "repositories": [%q]}]}`, 1, p.repo)))
	if err != nil {
		t.Fatal(err)
	}
	hc := f.handlerConfig(provider, cfg.Audit, cfg.Log)
	hc.SealMergeLogin = func(ls *margitv1.LoginState) (string, error) { return token.SealMergeLogin(f.key, ls, time.Now()) }
	hc.Merges = mergeConfig(f, clients, cfg.Audit)
	mux := http.NewServeMux()
	mux.Handle("/-/auth/", oidc.NewHandler(hc))
	mux.Handle("/-/review/", reviewpage.NewHandler(reviewpage.Config{ReadSlots: cfg.ReadSlots, Origin: f.publicURL, Log: cfg.Log, Merge: &reviewpage.MergeConfig{
		Open: func(s string) (*margitv1.MergeTicket, error) { return token.OpenMergeTicket(f.keys, s, time.Now()) },
		Start: func(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error {
			return oidc.StartMerge(hc, w, r, mt)
		},
	}}))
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

// signInToMerge follows the link with a ticket for the repository and the client.
func (p *registerPod) signInToMerge(repoID, clientID string, deadline time.Time) reply {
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
		ForgeClientId: clientID, Deadline: timestamppb.New(deadline), RequestDigest: make([]byte, 48),
	}, time.Now())
	if err != nil {
		p.t.Fatal(err)
	}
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
			var f *authSetup
			var cfg storageapi.Config
			o := h.options(b, h.st, func(c *storageapi.Config) { cfg = *c })
			setup := o.setup
			o.setup = func(s *authSetup) {
				setup(s)
				f = s
			}
			policyPod(t, h.idp, h.st, o)
			h.serveMerges(f, cfg)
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
