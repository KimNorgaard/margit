package reviewpage_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const forgeClient = "web-client-1"

// mergePod is a pod that starts sign-ins for merges and has no repository, so a handler
// that looked anything up would panic.
type mergePod struct {
	*pod
	now time.Time

	// started counts the calls of Start, and startErr is what it returns, if set.
	started  int
	startErr error
}

func newMergePod(t *testing.T) *mergePod {
	t.Helper()
	key, err := token.NewKey(bytes.Repeat([]byte{7}, 48))
	if err != nil {
		t.Fatal(err)
	}
	p := &mergePod{pod: &pod{t: t, key: key}, now: time.Now().Truncate(time.Second)}
	clock := func() time.Time { return p.now }
	log := slog.New(slog.NewTextHandler(&p.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	provider, err := oidc.Discover(t.Context(), oidc.Config{
		Issuer: issuer, Algorithms: oidc.DefaultAlgorithms, Now: clock, HTTPClient: &http.Client{Transport: discovery{}},
		RevokedBefore: func(context.Context, string) (time.Time, bool, error) { return time.Time{}, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	client := oidc.HandlerConfig{
		Provider: provider, WebClientID: "web", Scopes: []string{"openid"}, PublicURL: publicURL, Now: clock, Log: log,
		SealMergeLogin: func(ls *margitv1.LoginState) (string, error) { return token.SealMergeLogin(key, ls, p.now) },
	}
	p.cfg = reviewpage.Config{
		ReadSlots: make(chan struct{}, 1), Origin: publicURL, Log: log,
		Merge: &reviewpage.MergeConfig{
			Open: func(s string) (*margitv1.MergeTicket, error) {
				return token.OpenMergeTicket(token.Keys{key.ID: key}, s, p.now)
			},
			Start: func(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error {
				p.started++
				if p.startErr != nil {
					return p.startErr
				}
				return oidc.StartMerge(client, w, r, mt)
			},
		},
	}
	return p
}

func (p *mergePod) ticket() *margitv1.MergeTicket {
	return &margitv1.MergeTicket{
		SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "web.app",
		RepoId: repoID, PullRequestId: pullID, VersionId: versionID, OperationId: opID,
		ForgeClientId: forgeClient, Deadline: timestamppb.New(p.now.Add(15 * time.Minute)), RequestDigest: bytes.Repeat([]byte{5}, 48),
	}
}

func (p *mergePod) seal(key token.Key) string {
	p.t.Helper()
	s, err := token.SealMergeTicket(key, p.ticket(), p.now)
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

// quiet checks that the log holds neither the ticket nor a value of it.
func (p *mergePod) quiet(ticket string) {
	p.t.Helper()
	secrets := []string{"acme", "web.app", repoID, pullID, versionID, opID, forgeClient}
	if ticket != "" {
		secrets = append(secrets, ticket)
	}
	for _, secret := range secrets {
		if strings.Contains(p.log.String(), secret) {
			p.t.Errorf("the log holds %q\n%s", secret, &p.log)
		}
	}
}

// The sign-in is bound to the ticket, and only the login cookie holds its values. No
// credential of the request changes that.
func TestMerge(t *testing.T) {
	p := newMergePod(t)
	ticket := p.seal(p.key)
	w := p.send("https://other.example/-/review/merge?ticket="+ticket, cookie+"="+p.confirmation(0, nil)+"; __Host-margit-login=x")
	loc, err := w.Result().Location()
	if err != nil || w.Code != http.StatusFound || loc.Host != "idp.example" || loc.Query().Get("redirect_uri") != publicURL+"/-/auth/callback" {
		t.Fatalf("status %d to %v, %v, want a redirect to the IdP", w.Code, loc, err)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers %v", w.Header())
	}
	for _, secret := range []string{ticket, "acme", repoID, pullID, versionID, opID, forgeClient} {
		if strings.Contains(loc.String(), secret) || strings.Contains(w.Body.String(), secret) {
			t.Errorf("the redirect holds %q", secret)
		}
	}
	p.quiet(ticket)

	set := w.Result().Cookies()
	if len(set) != 1 || set[0].Name != "__Host-margit-login" {
		t.Fatalf("cookies %v, want only the login state", set)
	}
	ls, err := token.OpenMergeLogin(token.Keys{p.key.ID: p.key}, set[0].Value, p.now)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(ls.GetMergeTicket(), p.ticket()) {
		t.Errorf("login state %v, want the ticket %v", ls, p.ticket())
	}
}

// The deadline ends a link, however often it was opened before.
func TestMergeDeadline(t *testing.T) {
	p := newMergePod(t)
	target := "/-/review/merge?ticket=" + p.seal(p.key)
	deadline := p.now.Add(15 * time.Minute)
	p.now = deadline.Add(-1)
	for range 2 {
		if w := p.send(target); w.Code != http.StatusFound {
			t.Errorf("before the deadline: %d\n%s", w.Code, w.Body)
		}
	}
	p.now = deadline
	refused(t, p.send(target), http.StatusBadRequest, "expired")
	if p.started != 2 {
		t.Errorf("%d sign-ins started, want 2", p.started)
	}
}

func TestMergeRefused(t *testing.T) {
	p := newMergePod(t)
	other, err := token.NewKey(bytes.Repeat([]byte{8}, 48))
	if err != nil {
		t.Fatal(err)
	}
	valid := p.seal(p.key)

	// The opener quotes the algorithm, which anybody can choose.
	quoted, err := proto.Marshal(&margitv1.SignedToken{Mac: &margitv1.Signature{Algorithm: "acme " + pullID, KeyId: p.key.ID}})
	if err != nil {
		t.Fatal(err)
	}
	const query, ticket = "doesn't hold one merge ticket", "isn't valid or has expired"
	for name, tc := range map[string]struct{ query, text string }{
		"no query":          {"", query},
		"empty":             {"ticket=", query},
		"two":               {"ticket=" + valid + "&ticket=" + valid, query},
		"unknown parameter": {"ticket=" + valid + "&next=https://evil.example", query},
		"other name":        {"Ticket=" + valid, query},
		"malformed":         {"ticket=" + valid + "&%zz", query},
		"semicolon":         {"ticket=" + valid + ";", query},
		"version":           {"org=acme&repo=web.app&repository_id=" + repoID + "&pull_request_id=" + pullID + "&version_id=" + versionID, query},

		"garbage":       {"ticket=garbage", ticket},
		"cut short":     {"ticket=" + valid[:len(valid)-2], ticket},
		"line break":    {"ticket=" + valid + "%0A", ticket},
		"too long":      {"ticket=" + strings.Repeat("A", 1025), ticket},
		"other key":     {"ticket=" + p.seal(other), ticket},
		"confirmation":  {"ticket=" + p.confirmation(0, nil), ticket},
		"quoted values": {"ticket=" + base64.RawURLEncoding.EncodeToString(quoted), ticket},
	} {
		t.Run(name, func(t *testing.T) {
			p.t = t
			p.log.Reset()
			w := p.send("/-/review/merge?" + tc.query)
			refused(t, w, http.StatusBadRequest, tc.text)
			if !strings.Contains(w.Body.String(), "<title>Merge ") || strings.Contains(w.Body.String(), "evil") {
				t.Errorf("not the page of a merge\n%s", w.Body)
			}
			q, _ := url.ParseQuery(tc.query)
			p.quiet(q.Get("ticket"))
		})
	}
	if p.started != 0 {
		t.Errorf("%d sign-ins started", p.started)
	}

	p.t, p.startErr = t, errors.New("boom")
	refused(t, p.send("/-/review/merge?ticket="+valid), http.StatusInternalServerError, "can't start")
	p.quiet(valid)
}

// Only a GET starts a sign-in. A HEAD would otherwise replace the login cookie of a sign-in
// in progress.
func TestMergeMethod(t *testing.T) {
	p := newMergePod(t)
	target := "/-/review/merge?ticket=" + p.seal(p.key)
	for _, m := range []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		w := httptest.NewRecorder()
		reviewpage.NewHandler(p.cfg).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), m, target, nil))
		refused(t, w, http.StatusMethodNotAllowed, "can't start")
		if allow := w.Header().Get("Allow"); allow != http.MethodGet {
			t.Errorf("%s: Allow %q, want GET", m, allow)
		}
	}
	if p.started != 0 {
		t.Errorf("%d sign-ins started", p.started)
	}
	p.quiet("")
}

// Without Merge neither route exists, also for a valid ticket or confirmation.
func TestMergeOff(t *testing.T) {
	p := newMergePod(t)
	targets := []string{"/-/review/merge?ticket=" + p.seal(p.key), "/-/review/merge/confirm"}
	p.cfg.Merge = nil
	for _, target := range targets {
		if w := p.send(target, mergeCookie+"="+p.mergeConfirmation(nil)); w.Code != http.StatusNotFound || len(w.Result().Cookies()) != 0 || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d with %v, want 404", target, w.Code, w.Header())
		}
	}
	if p.started != 0 {
		t.Errorf("%d sign-ins started", p.started)
	}
	p.quiet("")
}
