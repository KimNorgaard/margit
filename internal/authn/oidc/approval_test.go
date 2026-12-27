package oidc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// approvalEnv is a browserEnv whose callback completes sign-ins for approvals.
type approvalEnv struct {
	*browserEnv
	policy *fakePolicy
	store  *fake.Store

	// latest and accessErr are what LatestWithdrawal returns.
	latest    uint64
	accessErr error

	// asked holds the arguments of each call to LatestWithdrawal.
	asked []accessRequest
}

type accessRequest struct {
	claims   Claims
	issued   time.Time
	approval Approval
	// admitted and events count the admissions and audit events before the call.
	admitted, events int
}

func newApprovals(t *testing.T) *approvalEnv {
	t.Helper()
	e := &approvalEnv{browserEnv: newBrowser(t, nil), policy: &fakePolicy{}, store: fake.New(nil), latest: 7}
	e.provider.cfg.Accounts = e.policy
	var k token.Key
	for _, k = range e.keys {
	}
	aw := audit.NewWriter(e.store, signingtest.Signer(), clock)
	e.cfg.Approvals = &ApprovalConfig{
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenApprovalLogin(e.keys, s, *e.at.Load()) },
		LatestWithdrawal: func(_ context.Context, c Claims, issued time.Time, a Approval) (uint64, error) {
			e.asked = append(e.asked, accessRequest{c, issued, a, len(e.policy.admitted), len(e.grants(t))})
			return e.latest, e.accessErr
		},
		Issue: func(ctx context.Context, rc *margitv1.ReviewConfirmation) (string, string, error) {
			cookie, id, err := token.IssueConfirmation(ctx, aw, k, rc, now)
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			return cookie, id, err
		},
	}
	e.handler = requestid.Middleware(NewHandler(e.cfg))
	return e
}

// signIn starts a sign-in for approval() and returns the callback's reply.
func (e *approvalEnv) signIn(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	w, err := e.startApproval(t, approval())
	if err != nil {
		t.Fatal(err)
	}
	c, q := e.started(t, w)
	return e.finish(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
}

// finish is callback without the header checks, which don't apply to a redirect.
func (e *approvalEnv) finish(t *testing.T, c *http.Cookie, query string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/auth/callback?"+query, nil)
	r.AddCookie(c)
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r)
	return w
}

// eachSignIn runs test for an ordinary login and for a sign-in for an approval, each
// started in a new environment. test returns the error page of a callback that must fail
// before it has an ID token.
func eachSignIn(t *testing.T, test func(*testing.T, *browserEnv, *http.Cookie, url.Values) *httptest.ResponseRecorder) {
	t.Helper()
	t.Run("login", func(t *testing.T) {
		e := newBrowser(t, nil)
		c, q := e.login(t)
		test(t, e, c, q)
	})
	t.Run("approval", func(t *testing.T) {
		e := newApprovals(t)
		w, err := e.startApproval(t, approval())
		if err != nil {
			t.Fatal(err)
		}
		c, q := e.started(t, w)
		w = test(t, e.browserEnv, c, q)
		if confirmationCookie(w) != nil || len(e.policy.admitted)+len(e.asked)+len(e.grants(t)) != 0 {
			t.Errorf("%d admissions, %d access checks and %d grants, cookies %v, want none",
				len(e.policy.admitted), len(e.asked), len(e.grants(t)), w.Result().Cookies())
		}
		if body := w.Body.String(); !strings.Contains(body, "approval") || strings.Contains(body, "/-/auth/login") {
			t.Errorf("not the error page of an approval\n%s", body)
		}
	})
}

// grants returns the audit events, which must all be review grants.
func (e *approvalEnv) grants(t *testing.T) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	var out []*margitv1.AuditEvent
	for o, err := range e.store.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, ev, err := audit.Read(t.Context(), e.store, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		if ev.GetReviewGrant() == nil {
			t.Errorf("event %v isn't a review grant", ev)
		}
		out = append(out, ev)
	}
	return out
}

func confirmationCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-margit-review" {
			return c
		}
	}
	return nil
}

func TestApprovalCallback(t *testing.T) {
	e := newApprovals(t)
	iat := now.Add(-time.Minute)
	e.idClaims["iat"] = iat.Unix()
	w := e.signIn(t)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/-/review/confirm" || !cleared(w) {
		t.Fatalf("%d to %q, cleared %v\n%s", w.Code, w.Header().Get("Location"), cleared(w), w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers %v", w.Header())
	}
	c := confirmationCookie(w)
	if c == nil {
		t.Fatal("no confirmation cookie")
	}
	if c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != int(token.ConfirmationLifetime.Seconds()) {
		t.Errorf("cookie %+v", c)
	}
	if e.issued != 0 || strings.Contains(w.Body.String(), token.Prefix) {
		t.Errorf("issued %d access tokens, want none\n%s", e.issued, w.Body)
	}

	// The access check comes after admission and before the event.
	if len(e.asked) != 1 {
		t.Fatalf("%d access checks, want 1", len(e.asked))
	}
	got := e.asked[0]
	if got.claims.Subject != e.is.alice() || !slices.Equal(got.claims.Scopes, []string{"acme/*:write", "acme/app:read"}) ||
		!got.issued.Equal(iat) || got.approval != approval() || got.admitted != 1 || got.events != 0 {
		t.Errorf("access check %+v", got)
	}

	rc, err := token.OpenConfirmation(e.keys, c.Value, now)
	if err != nil {
		t.Fatal(err)
	}
	version := Approval{Org: rc.GetOrg(), Repo: rc.GetRepo(), RepoID: rc.GetRepoId(), PullRequestID: rc.GetPullRequestId(), VersionID: rc.GetVersionId()}
	if version != approval() || rc.GetSubject() != e.is.alice() || rc.GetLatestWithdrawalSeq() != 7 {
		t.Errorf("confirmation %v", rc)
	}
	if len(e.policy.issued) != 1 || !e.policy.issued[0].Equal(ulid.Time(rc.GetTokenId())) {
		t.Errorf("confirmed %v, want the time in %s", e.policy.issued, rc.GetTokenId())
	}

	es := e.grants(t)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	if g := es[0].GetReviewGrant(); g.GetTokenId() != rc.GetTokenId() || g.GetSubject() != rc.GetSubject() ||
		es[0].GetRequestId() != w.Header().Get(requestid.Header) || !ulid.Valid(es[0].GetRequestId()) {
		t.Errorf("event %v, want token %s in request %s", es[0], rc.GetTokenId(), w.Header().Get(requestid.Header))
	}
	b, err := proto.Marshal(es[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("alice@example.com")) {
		t.Error("the event holds the email claim")
	}
}

// An account directory can't hold a subject of 256 bytes, so admission ends that
// sign-in. TestAccountPolicyLongSubject in cmd/margit-store checks how. The confirmation
// can't hold a withdrawal at sequence 1, which always creates the repository.
func TestApprovalCallbackRefused(t *testing.T) {
	down := errors.New("store down")
	put := func(f fake.Fault) func(*approvalEnv) {
		return func(e *approvalEnv) { e.store.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: f}) }
	}
	admission := func(err error) func(*approvalEnv) {
		return func(e *approvalEnv) {
			e.idClaims["sub"] = strings.Repeat("a", 256)
			e.policy.admitErr = err
		}
	}
	access := func(err error) func(*approvalEnv) { return func(e *approvalEnv) { e.accessErr = err } }
	for name, tc := range map[string]struct {
		setup  func(*approvalEnv)
		status int
		// asked counts the access checks.
		asked int
	}{
		"no access":                 {access(fmt.Errorf("%w: hidden", ErrNoAccess)), http.StatusNotFound, 1},
		"account":                   {access(fmt.Errorf("%w: hidden", ErrRefused)), http.StatusForbidden, 1},
		"revoked":                   {access(fmt.Errorf("%w: hidden", ErrInvalid)), http.StatusBadRequest, 1},
		"access unknown":            {access(down), http.StatusInternalServerError, 1},
		"invalid ID token":          {func(e *approvalEnv) { e.idClaims["aud"] = "cli" }, http.StatusBadRequest, 0},
		"subject too long, refused": {admission(ErrRefused), http.StatusForbidden, 0},
		"subject too long, unbound": {admission(down), http.StatusInternalServerError, 0},
		"sealing fails":             {func(e *approvalEnv) { e.latest = 1 }, http.StatusBadRequest, 1},
		"audit fails":               {put(fake.Fail(down)), http.StatusInternalServerError, 1},
		"accounts off":              {func(e *approvalEnv) { e.provider.cfg.Accounts = nil }, http.StatusInternalServerError, 0},
		"closed provider": {func(e *approvalEnv) {
			// The sign-in began on a pod that was open.
			next := e.handler
			e.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				*e.provider = *Closed(down)
				next.ServeHTTP(w, r)
			})
		}, http.StatusInternalServerError, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newApprovals(t)
			tc.setup(e)
			w := e.signIn(t)
			if w.Code != tc.status || !cleared(w) || confirmationCookie(w) != nil || w.Header().Get("Location") != "" {
				t.Errorf("%d, cleared %v, headers %v, want %d without a confirmation", w.Code, cleared(w), w.Header(), tc.status)
			}
			pageHeaders(t, w)

			// The person wanted to approve, so the page doesn't send them to a login
			// that shows an access token.
			body := w.Body.String()
			if !strings.Contains(body, "approval") || strings.Contains(body, "/-/auth/login") || strings.Contains(body, "hidden") || strings.Contains(body, "alice") {
				t.Errorf("body %s", body)
			}
			if len(e.asked) != tc.asked || len(e.grants(t)) != 0 || len(e.policy.confirmed) != 0 || e.issued != 0 {
				t.Errorf("%d access checks, %d grants, %d confirmations and %d tokens, want %d checks and nothing else",
					len(e.asked), len(e.grants(t)), len(e.policy.confirmed), e.issued, tc.asked)
			}
		})
	}
}

// A lost reply to the audit write still gives one event and a cookie.
func TestApprovalCallbackAuditReplyLost(t *testing.T) {
	e := newApprovals(t)
	e.store.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.DropResponse()})
	if w := e.signIn(t); w.Code != http.StatusSeeOther || confirmationCookie(w) == nil || len(e.grants(t)) != 1 {
		t.Errorf("%d with %d grants\n%s", w.Code, len(e.grants(t)), w.Body)
	}
}

// Another state or an IdP error ends an approval as it ends a login, before the code
// is redeemed.
func TestApprovalCallbackNoRedeem(t *testing.T) {
	for query, clears := range map[string]bool{"code=c1&state=x": false, "error=access_denied&code=c1&state=": true} {
		e := newApprovals(t)
		w, err := e.startApproval(t, approval())
		if err != nil {
			t.Fatal(err)
		}
		c, q := e.started(t, w)
		w = e.finish(t, c, query+q.Get("state"))
		if w.Code != http.StatusBadRequest || cleared(w) != clears || e.posts.Load() != 0 || len(e.asked)+len(e.grants(t)) != 0 {
			t.Errorf("%s: %d, cleared %v, %d codes redeemed", query, w.Code, cleared(w), e.posts.Load())
		}
	}
}

// No callback completes a sign-in for a merge yet, with approvals off or on. It redeems
// no code and issues nothing.
func TestMergeCallbackRefused(t *testing.T) {
	approvals := newApprovals(t)
	for name, e := range map[string]*browserEnv{"approvals off": newBrowser(t, nil), "approvals on": approvals.browserEnv} {
		var k token.Key
		for _, k = range e.keys {
		}
		s, err := token.SealMergeLogin(k, &margitv1.LoginState{
			SchemaVersion: token.MergeLoginSchemaVersion, State: "s", Nonce: "n", CodeVerifier: "v",
			ExpiresAt: timestamppb.New(now.Add(token.LoginLifetime)),
			MergeTicket: &margitv1.MergeTicket{
				SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "app",
				RepoId:        "01JF0000000000000000000001",
				PullRequestId: "01JF0000000000000000000002",
				VersionId:     "01JF0000000000000000000003",
				OperationId:   "01JF0000000000000000000004",
				ForgeClientId: "web-1",
				Deadline:      timestamppb.New(now.Add(15 * time.Minute)),
				RequestDigest: make([]byte, 48),
			},
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		w := e.callback(t, &http.Cookie{Name: loginCookie, Value: s}, "code=c1&state=s")
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), token.Prefix) || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: %d, cookies %v\n%s", name, w.Code, w.Result().Cookies(), w.Body)
		}
		if !strings.Contains(e.log.String(), "login schema version 3") {
			t.Errorf("%s: refused for another reason\n%s", name, e.log.String())
		}
		if e.posts.Load() != 0 || e.issued != 0 {
			t.Errorf("%s: %d codes redeemed and %d issued tokens, want none", name, e.posts.Load(), e.issued)
		}
	}
	if len(approvals.policy.admitted)+len(approvals.asked)+len(approvals.grants(t)) != 0 {
		t.Errorf("%d admissions, %d access checks and %d grants, want none",
			len(approvals.policy.admitted), len(approvals.asked), len(approvals.grants(t)))
	}
}

// With approvals on, an ordinary login still ends in a token, and its error page still
// links to the login.
func TestOrdinaryLoginBesideApprovals(t *testing.T) {
	e := newApprovals(t)
	c, q := e.login(t)
	w := e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), token.Prefix) || confirmationCookie(w) != nil {
		t.Errorf("%d, cookies %v\n%s", w.Code, w.Result().Cookies(), w.Body)
	}
	if e.issued != 1 || len(e.asked)+len(e.grants(t)) != 0 {
		t.Errorf("%d tokens, %d access checks and %d grants, want one token only", e.issued, len(e.asked), len(e.grants(t)))
	}

	c, _ = e.login(t)
	if w := e.callback(t, c, "code=c1&state=other"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `href="/-/auth/login"`) {
		t.Errorf("%d\n%s", w.Code, w.Body)
	}
}
