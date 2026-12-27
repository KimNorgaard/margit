package oidc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func mergeTicket() *margitv1.MergeTicket {
	return &margitv1.MergeTicket{
		SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "app",
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
		OperationId:   "01JF0000000000000000000004",
		ForgeClientId: "web-1",
		Deadline:      timestamppb.New(now.Add(15 * time.Minute)),
		RequestDigest: make([]byte, 48),
	}
}

// longestMergeTicket is mergeTicket with names of the greatest length.
func longestMergeTicket() *margitv1.MergeTicket {
	mt := mergeTicket()
	mt.Org, mt.Repo, mt.ForgeClientId = strings.Repeat("o", 39), strings.Repeat("r", 100), strings.Repeat("c", 64)
	return mt
}

func (e *browserEnv) startMerge(t *testing.T, mt *margitv1.MergeTicket) (*httptest.ResponseRecorder, error) {
	t.Helper()
	w := httptest.NewRecorder()

	// The host of the request must not reach the redirect.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://other.example/", nil)
	return w, StartMerge(e.cfg, w, r, mt)
}

// The cookie holds the values of the ticket and the login that the IdP was asked for.
// Only the opener for merges takes it.
func TestStartMerge(t *testing.T) {
	e := newBrowser(t, nil)
	for name, mt := range map[string]*margitv1.MergeTicket{"usual": mergeTicket(), "longest": longestMergeTicket()} {
		w, err := e.startMerge(t, mt)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		c, q := e.started(t, w)
		if c.Name != loginCookie || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
			t.Errorf("%s: cookie %+v", name, c)
		}
		if q.Get("client_id") != "web" || q.Get("redirect_uri") != publicURL+"/-/auth/callback" || q.Get("code_challenge_method") != "S256" {
			t.Errorf("%s: query %v", name, q)
		}

		ls, err := token.OpenMergeLogin(e.keys, c.Value, now)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !proto.Equal(ls.GetMergeTicket(), mt) || !ls.GetExpiresAt().AsTime().Equal(now.Add(token.LoginLifetime)) {
			t.Errorf("%s: login state %v, want ticket %v", name, ls, mt)
		}
		sum := sha256.Sum256([]byte(ls.GetCodeVerifier()))
		if ls.GetState() != q.Get("state") || ls.GetNonce() != q.Get("nonce") || base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
			t.Errorf("%s: login state doesn't match the redirect %v", name, q)
		}
		for kind, open := range map[string]func(token.Keys, string, time.Time) (*margitv1.LoginState, error){
			"login": token.OpenLogin, "approval": token.OpenApprovalLogin,
		} {
			if _, err := open(e.keys, c.Value, now); !errors.Is(err, token.ErrInvalid) {
				t.Errorf("%s: opened as %s: %v", name, kind, err)
			}
		}
	}
}

// A sign-in that can't start sends no cookie and no redirect.
func TestStartMergeRefused(t *testing.T) {
	failed := errors.New("failed")
	for name, tc := range map[string]struct {
		setup func(*browserEnv, *margitv1.MergeTicket)
		want  error
	}{
		"invalid ticket":  {func(_ *browserEnv, mt *margitv1.MergeTicket) { mt.OperationId = "" }, token.ErrInvalid},
		"deadline passed": {func(_ *browserEnv, mt *margitv1.MergeTicket) { mt.Deadline = timestamppb.New(now) }, token.ErrInvalid},
		"seal":            {func(e *browserEnv, _ *margitv1.MergeTicket) { e.sealErr = failed }, failed},
		"closed provider": {func(e *browserEnv, _ *margitv1.MergeTicket) { *e.provider = *Closed(failed) }, failed},
	} {
		e, mt := newBrowser(t, nil), mergeTicket()
		tc.setup(e, mt)
		w, err := e.startMerge(t, mt)
		if !errors.Is(err, tc.want) || len(w.Header()) != 0 || w.Body.Len() != 0 {
			t.Errorf("%s: %v, headers %v, want %v and no reply", name, err, w.Header(), tc.want)
		}
	}
}

// Without Merges, the callback refuses a sign-in for a merge, with approvals off or on. It
// redeems no code and issues nothing.
func TestMergeCallbackOff(t *testing.T) {
	approvals := newApprovals(t)
	for name, e := range map[string]*browserEnv{"approvals off": newBrowser(t, nil), "approvals on": approvals.browserEnv} {
		w, err := e.startMerge(t, mergeTicket())
		if err != nil {
			t.Fatal(err)
		}
		c, q := e.started(t, w)
		w = e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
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

// mergeEnv is an approvalEnv whose callback also completes sign-ins for merges.
type mergeEnv struct {
	*approvalEnv

	// mergeErr is what CheckAccess returns, and uncovered is set if the forge client has
	// lost the repository.
	mergeErr  error
	uncovered bool

	// onAccess and onIssued run at the end of CheckAccess and Issue, and onLogged after
	// each log line.
	onAccess, onIssued, onLogged func()

	// checked holds the arguments of each call to CheckAccess.
	checked []mergeCheck
}

// hookedLog calls after when it has written a record.
type hookedLog struct {
	slog.Handler
	after func()
}

func (l hookedLog) Handle(ctx context.Context, r slog.Record) error {
	defer l.after()
	return l.Handler.Handle(ctx, r)
}

type mergeCheck struct {
	claims Claims
	issued time.Time
	ticket *margitv1.MergeTicket
	// admitted and events count the admissions and audit events before the call.
	admitted, events int
}

func newMerges(t *testing.T) *mergeEnv {
	t.Helper()
	e := &mergeEnv{approvalEnv: newApprovals(t), onAccess: func() {}, onIssued: func() {}, onLogged: func() {}}
	var k token.Key
	for _, k = range e.keys {
	}
	aw := audit.NewWriter(e.store, signingtest.Signer(), clock)
	e.cfg.Now = func() time.Time { return *e.at.Load() }
	e.cfg.Log = slog.New(hookedLog{e.cfg.Log.Handler(), func() { e.onLogged() }})
	e.cfg.Merges = &MergeConfig{
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenMergeLogin(e.keys, s, *e.at.Load()) },
		CheckAccess: func(_ context.Context, c Claims, issued time.Time, mt *margitv1.MergeTicket) error {
			e.checked = append(e.checked, mergeCheck{c, issued, mt, len(e.policy.admitted), len(e.grants(t))})
			e.onAccess()
			return e.mergeErr
		},
		Covers: func(clientID, repoID string) bool {
			return !e.uncovered && clientID == mergeTicket().GetForgeClientId() && repoID == mergeTicket().GetRepoId()
		},
		Issue: func(ctx context.Context, mt *margitv1.MergeTicket, subject string) (string, string, error) {
			cookie, id, err := token.IssueMergeConfirmation(ctx, aw, k, mt, subject, *e.at.Load())
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			e.onIssued()
			return cookie, id, err
		},
	}
	e.handler = requestid.Middleware(NewHandler(e.cfg))
	return e
}

// signIn starts a sign-in for mt and returns the callback's reply.
func (e *mergeEnv) signIn(t *testing.T, mt *margitv1.MergeTicket) *httptest.ResponseRecorder {
	t.Helper()
	w, err := e.startMerge(t, mt)
	if err != nil {
		t.Fatal(err)
	}
	c, q := e.started(t, w)
	return e.finish(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
}

// setClock returns a function that moves the pod's clock to at.
func (e *mergeEnv) setClock(at time.Time) func() { return func() { e.at.Store(&at) } }

// A sign-in 14 minutes after the reservation still ends at the ticket's deadline.
func TestMergeCallback(t *testing.T) {
	e := newMerges(t)
	iat := now.Add(-time.Minute)
	e.idClaims["iat"] = iat.Unix()
	mt := mergeTicket()
	mt.Deadline = timestamppb.New(now.Add(time.Minute + time.Millisecond))
	w := e.signIn(t, mt)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/-/review/merge/confirm" || !cleared(w) {
		t.Fatalf("%d to %q, cleared %v\n%s", w.Code, w.Header().Get("Location"), cleared(w), w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers %v", w.Header())
	}
	c := setCookie(w, "__Host-margit-review-merge")
	if c == nil || confirmationCookie(w) != nil {
		t.Fatalf("cookies %v, want only the confirmation of a merge", w.Result().Cookies())
	}
	if c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 61 {
		t.Errorf("cookie %+v", c)
	}
	if e.issued != 0 || len(e.asked) != 0 || strings.Contains(w.Body.String(), token.Prefix) {
		t.Errorf("%d access tokens and %d checks for an approval, want none\n%s", e.issued, len(e.asked), w.Body)
	}

	// The access check comes after admission and before the event.
	if len(e.checked) != 1 {
		t.Fatalf("%d access checks, want 1", len(e.checked))
	}
	got := e.checked[0]
	if got.claims.Subject != e.is.alice() || !got.issued.Equal(iat) || !proto.Equal(got.ticket, mt) || got.admitted != 1 || got.events != 0 {
		t.Errorf("access check %+v", got)
	}

	mc, err := token.OpenMergeConfirmation(e.keys, c.Value, now)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(mc.GetMergeTicket(), mt) || mc.GetSubject() != e.is.alice() {
		t.Errorf("confirmation %v", mc)
	}
	es := e.grants(t)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	g := es[0].GetReviewGrant()
	if g.GetTokenId() != mc.GetTokenId() || g.GetPurpose() != margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE || !proto.Equal(g.GetExpires(), mt.GetDeadline()) ||
		es[0].GetRequestId() != w.Header().Get(requestid.Header) || !ulid.Valid(es[0].GetRequestId()) {
		t.Errorf("event %v, want token %s until %v", es[0], mc.GetTokenId(), mt.GetDeadline().AsTime())
	}
	b, err := proto.Marshal(es[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("alice@example.com")) {
		t.Error("the event holds the email claim")
	}
}

// Both cookies of a sign-in with the longest names fit in a browser, which can drop one
// whose name and value are over 4096 bytes.
func TestMergeCallbackLongest(t *testing.T) {
	e, mt := newMerges(t), longestMergeTicket()
	e.cfg.Merges.Covers = func(clientID, repoID string) bool {
		return clientID == mt.GetForgeClientId() && repoID == mt.GetRepoId()
	}
	w, err := e.startMerge(t, mt)
	if err != nil {
		t.Fatal(err)
	}
	login, q := e.started(t, w)
	w = e.finish(t, login, "code=c1&state="+url.QueryEscape(q.Get("state")))
	c := setCookie(w, mergeCookie)
	if w.Code != http.StatusSeeOther || c == nil {
		t.Fatalf("%d with cookies %v\n%s", w.Code, w.Result().Cookies(), w.Body)
	}
	for _, c := range []*http.Cookie{login, c} {
		if n := len(c.Name) + len(c.Value); n > 4096 {
			t.Errorf("cookie %s has %d bytes", c.Name, n)
		}
	}
	mc, err := token.OpenMergeConfirmation(e.keys, c.Value, now)
	if err != nil || !proto.Equal(mc.GetMergeTicket(), mt) {
		t.Errorf("confirmation %v, %v, want ticket %v", mc, err, mt)
	}
	scope := mt.GetOrg() + "/" + mt.GetRepo() + ":write"
	if es := e.grants(t); len(es) != 1 || strings.Join(es[0].GetReviewGrant().GetScopes(), ",") != scope {
		t.Errorf("events %v, want one with scope %s", es, scope)
	}
}

func TestMergeCallbackRefused(t *testing.T) {
	down := errors.New("store down")
	deadline := mergeTicket().GetDeadline().AsTime()
	access := func(err error) func(*mergeEnv) { return func(e *mergeEnv) { e.mergeErr = err } }
	for name, tc := range map[string]struct {
		setup  func(*mergeEnv)
		status int
		// checked counts the access checks, and grants the events.
		checked, grants int
	}{
		"no access":        {access(fmt.Errorf("%w: hidden", ErrNoAccess)), http.StatusNotFound, 1, 0},
		"account":          {access(fmt.Errorf("%w: hidden", ErrRefused)), http.StatusForbidden, 1, 0},
		"revoked":          {access(fmt.Errorf("%w: hidden", ErrInvalid)), http.StatusBadRequest, 1, 0},
		"access unknown":   {access(down), http.StatusInternalServerError, 1, 0},
		"forge client":     {func(e *mergeEnv) { e.uncovered = true }, http.StatusNotFound, 1, 0},
		"invalid ID token": {func(e *mergeEnv) { e.idClaims["aud"] = "cli" }, http.StatusBadRequest, 0, 0},
		"not admitted":     {func(e *mergeEnv) { e.policy.admitErr = ErrRefused }, http.StatusForbidden, 0, 0},
		"accounts off":     {func(e *mergeEnv) { e.provider.cfg.Accounts = nil }, http.StatusInternalServerError, 0, 0},
		"audit fails": {func(e *mergeEnv) {
			e.store.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(down)})
		}, http.StatusInternalServerError, 1, 0},

		"deadline during the access check": {func(e *mergeEnv) { e.onAccess = e.setClock(deadline) }, http.StatusBadRequest, 1, 0},

		// The event is written by then, as before a refused account confirmation.
		"deadline during the audit write": {func(e *mergeEnv) { e.onIssued = e.setClock(deadline) }, http.StatusBadRequest, 1, 1},
		"deadline during the log write":   {func(e *mergeEnv) { e.onLogged = e.setClock(deadline) }, http.StatusBadRequest, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newMerges(t)
			tc.setup(e)
			w := e.signIn(t, mergeTicket())
			if w.Code != tc.status || !cleared(w) || len(w.Result().Cookies()) != 1 || w.Header().Get("Location") != "" {
				t.Errorf("%d, cleared %v, headers %v, want %d without a confirmation", w.Code, cleared(w), w.Header(), tc.status)
			}
			pageHeaders(t, w)
			body := w.Body.String()
			if !strings.Contains(body, "sign-in for the merge") || strings.Contains(body, "/-/auth/login") || strings.Contains(body, "hidden") || strings.Contains(body, "alice") {
				t.Errorf("body %s", body)
			}
			if len(e.checked) != tc.checked || len(e.grants(t)) != tc.grants || len(e.policy.confirmed) != tc.grants || e.issued != 0 {
				t.Errorf("%d access checks, %d grants, %d confirmations and %d tokens, want %d checks and %d grants",
					len(e.checked), len(e.grants(t)), len(e.policy.confirmed), e.issued, tc.checked, tc.grants)
			}
		})
	}
}

// A callback at the deadline redeems no code, and the instant before it still passes.
func TestMergeCallbackDeadline(t *testing.T) {
	for left, want := range map[time.Duration]int{0: http.StatusBadRequest, 1: http.StatusSeeOther} {
		e := newMerges(t)
		mt := mergeTicket()
		mt.Deadline = timestamppb.New(now.Add(time.Minute))
		w, err := e.startMerge(t, mt)
		if err != nil {
			t.Fatal(err)
		}
		c, q := e.started(t, w)
		e.setClock(mt.GetDeadline().AsTime().Add(-left))()
		w = e.finish(t, c, "code=c1&state="+url.QueryEscape(q.Get("state")))
		passed := want == http.StatusSeeOther
		if w.Code != want || (setCookie(w, mergeCookie) != nil) != passed || (e.posts.Load() == 1) != passed || (len(e.grants(t)) == 1) != passed {
			t.Errorf("%v left: %d, cookies %v, %d codes redeemed and %d grants", left, w.Code, w.Result().Cookies(), e.posts.Load(), len(e.grants(t)))
		}
		if passed && setCookie(w, mergeCookie).MaxAge != 1 {
			t.Errorf("Max-Age %d, want 1", setCookie(w, mergeCookie).MaxAge)
		}
	}
}

// A lost reply to the audit write still gives one event and a cookie.
func TestMergeCallbackAuditReplyLost(t *testing.T) {
	e := newMerges(t)
	e.store.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.DropResponse()})
	if w := e.signIn(t, mergeTicket()); w.Code != http.StatusSeeOther || setCookie(w, mergeCookie) == nil || len(e.grants(t)) != 1 {
		t.Errorf("%d with %d grants\n%s", w.Code, len(e.grants(t)), w.Body)
	}
}

// With merges on, the two other sign-ins keep their own endings.
func TestOtherLoginsBesideMerges(t *testing.T) {
	e := newMerges(t)
	if w := e.approvalEnv.signIn(t); w.Code != http.StatusSeeOther || confirmationCookie(w) == nil || setCookie(w, mergeCookie) != nil {
		t.Errorf("approval: %d, cookies %v", w.Code, w.Result().Cookies())
	}
	c, q := e.login(t)
	if w := e.callback(t, c, "code=c1&state="+url.QueryEscape(q.Get("state"))); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), token.Prefix) || setCookie(w, mergeCookie) != nil {
		t.Errorf("login: %d, cookies %v", w.Code, w.Result().Cookies())
	}
	if len(e.checked) != 0 {
		t.Errorf("%d access checks for a merge, want none", len(e.checked))
	}
}
