package oidc

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn/token"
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
	longest := mergeTicket()
	longest.Org, longest.Repo, longest.ForgeClientId = strings.Repeat("o", 39), strings.Repeat("r", 100), strings.Repeat("c", 64)
	for name, mt := range map[string]*margitv1.MergeTicket{"usual": mergeTicket(), "longest": longest} {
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

// No callback completes a sign-in for a merge yet, with approvals off or on. It redeems
// no code and issues nothing.
func TestMergeCallbackRefused(t *testing.T) {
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
