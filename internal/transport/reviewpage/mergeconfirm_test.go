package reviewpage_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

const (
	mergeCookie  = "__Host-margit-review-merge"
	mergeConfirm = "/-/review/merge/confirm"
)

// newMergeConfirmPod is newPod with the page for a merge.
func newMergeConfirmPod(t *testing.T) *pod {
	t.Helper()
	p := newPod(t)
	p.cfg.Merge = &reviewpage.MergeConfig{
		Open: func(string) (*margitv1.MergeTicket, error) {
			t.Error("the page opened a ticket")
			return nil, errors.New("no ticket")
		},
		Start: func(http.ResponseWriter, *http.Request, *margitv1.MergeTicket) error {
			t.Error("the page started a sign-in")
			return nil
		},
		OpenConfirmation: func(v string) (*margitv1.MergeConfirmation, error) {
			return token.OpenMergeConfirmation(token.Keys{p.key.ID: p.key}, v, time.Now())
		},
		Covers: func(client, repo string) bool { return client == forgeClient && repo == repoID },
	}
	p.cfg.Merge.Merger.Admit = policy.New(p.cfg.Access.Authz)
	p.cfg.Merge.Merger.Refs = policy.RefChecker{}
	p.cfg.Merge.Merger.CountApprovals = func(_ context.Context, r reviewindex.MergeReview) (int, error) { return len(r.Approvals), nil }
	return p
}

// mergeBinding is bob's merge of the registered version, with its digest.
func (p *pod) mergeBinding() *margitv1.MergeBinding {
	b := &margitv1.MergeBinding{
		OperationId: opID, Marker: marker, ForgeClientId: forgeClient,
		RepoId: repoID, PullRequestId: pullID, VersionId: versionID,
		SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"),
		SourceOid: p.source, TargetOid: p.base, MergeBase: p.base,
		ActorAccountId: accountID, ActorSubject: subject,
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return b
}

// mergeConfirmation is the value of bob's cookie for his merge of the registered version.
// edit, if set, changes it before it is sealed.
func (p *pod) mergeConfirmation(edit func(*margitv1.MergeConfirmation)) string {
	p.t.Helper()
	now := time.Now()
	id := ulid.New(now)
	mc := &margitv1.MergeConfirmation{
		SchemaVersion: token.MergeConfirmationSchemaVersion,
		MergeTicket: &margitv1.MergeTicket{
			SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "web.app",
			RepoId: repoID, PullRequestId: pullID, VersionId: versionID, OperationId: opID, ForgeClientId: forgeClient,
			Deadline: timestamppb.New(now.Add(15 * time.Minute)), RequestDigest: p.mergeBinding().GetRequestDigest(),
		},
		Subject: subject, TokenId: id, IssuedAt: timestamppb.New(ulid.Time(id)),
		FormToken: base64.RawURLEncoding.EncodeToString(make([]byte, 32)), Scope: "acme/web.app:write",
	}
	if edit != nil {
		edit(mc)
	}
	v, err := token.SealMergeConfirmation(p.key, mc)
	if err != nil {
		p.t.Fatal(err)
	}
	return v
}

// refusedMerge is refused for a page that speaks only of a merge.
func refusedMerge(t *testing.T, w *httptest.ResponseRecorder, status int, text string) {
	t.Helper()
	refused(t, w, status, text)
	if b := w.Body.String(); !strings.Contains(b, "<title>Merge ") || strings.Contains(strings.ToLower(b), "approv") {
		t.Errorf("not the page of a merge\n%s", b)
	}
}

// The page shows what the merge cookie names, whatever other confirmation the browser
// has. It merges nothing and gives its read slot back.
func TestConfirmMerge(t *testing.T) {
	p := newMergeConfirmPod(t)
	approval := p.confirmation(0, func(rc *margitv1.ReviewConfirmation) { rc.VersionId = otherID })
	var w *httptest.ResponseRecorder
	p.unchanged(func() {
		w = p.send(mergeConfirm, "__Host-margit-login=x; "+cookie+"="+approval+"; "+mergeCookie+"="+p.mergeConfirmation(nil))
	})
	body := w.Body.String()
	if w.Code != http.StatusOK || len(p.cfg.ReadSlots) != 0 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("status %d, %d slots taken, cookies %v\n%s\n%s", w.Code, len(p.cfg.ReadSlots), w.Result().Cookies(), body, &p.log)
	}
	if strings.Contains(body, otherID) || !strings.Contains(body, "hello") || !strings.Contains(body, `<form action="`+mergeConfirm+`" method="post"`) {
		t.Errorf("want the patch and the form of the merge\n%s", body)
	}
	got := map[string]string{}
	for _, m := range input.FindAllStringSubmatch(body, -1) {
		got[m[1]] = html.UnescapeString(m[2])
	}
	for name, want := range map[string]string{
		"account_id": accountID, "operation_id": opID, "forge_client_id": forgeClient, "marker": marker, "version_id": versionID,
		"source_oid": p.source, "target_oid": p.base, "merge_base": p.base,
	} {
		if got[name] != want {
			t.Errorf("%s: %q, want %q", name, got[name], want)
		}
	}
	if d, err := hex.DecodeString(got["request_digest"]); err != nil || len(d) != 48 {
		t.Errorf("digest %q", got["request_digest"])
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "style-src 'sha256-") {
		t.Errorf("security policy %q, want that of the page", csp)
	}
}

// Somebody else than the forge named sees the registered version and no form.
func TestConfirmMergeNoForm(t *testing.T) {
	p := newMergeConfirmPod(t)
	p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return otherID, true, nil }
	w := p.send(mergeConfirm, mergeCookie+"="+p.mergeConfirmation(nil))
	if b := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(b, "requested for another account") || !strings.Contains(b, p.source) || strings.Contains(b, "<form") {
		t.Errorf("status %d, want the reason and no form\n%s", w.Code, b)
	}
}

// Only a merge confirmation counts, and one that doesn't verify reaches no check. The two
// kinds of confirmation can't replace each other, also under the other's name.
func TestConfirmMergeCookie(t *testing.T) {
	p := newMergeConfirmPod(t)
	p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) {
		t.Error("the access check ran")
		return true, nil
	}
	p.cfg.Merge.Covers = func(string, string) bool {
		t.Error("the forge client check ran")
		return false
	}
	access, _, err := token.Issue(p.key, token.Claims{Subject: subject, Scopes: []string{"acme/web.app:write"}}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, err := token.NewKey(bytes.Repeat([]byte{8}, 48))
	if err != nil {
		t.Fatal(err)
	}
	valid := p.mergeConfirmation(nil)
	expired := p.mergeConfirmation(func(mc *margitv1.MergeConfirmation) {
		id := ulid.New(time.Now().Add(-10 * time.Minute))
		mc.TokenId, mc.IssuedAt, mc.MergeTicket.Deadline = id, timestamppb.New(ulid.Time(id)), timestamppb.Now()
	})

	// The opener quotes the algorithm, which anybody can choose.
	quoted, err := proto.Marshal(&margitv1.SignedToken{Mac: &margitv1.Signature{Algorithm: pullID, KeyId: p.key.ID}})
	if err != nil {
		t.Fatal(err)
	}
	key := p.key
	p.key = other
	otherKey := p.mergeConfirmation(nil)
	p.key = key
	for name, tc := range map[string]struct{ target, cookies string }{
		"none":              {mergeConfirm, ""},
		"garbage":           {mergeConfirm, mergeCookie + "=garbage"},
		"changed":           {mergeConfirm, mergeCookie + "=" + valid[:len(valid)-2]},
		"other key":         {mergeConfirm, mergeCookie + "=" + otherKey},
		"quoted values":     {mergeConfirm, mergeCookie + "=" + base64.RawURLEncoding.EncodeToString(quoted)},
		"past the deadline": {mergeConfirm, mergeCookie + "=" + expired},
		"access token":      {mergeConfirm, mergeCookie + "=" + access},
		"approval":          {mergeConfirm, mergeCookie + "=" + p.confirmation(0, nil)},
		"other cookie":      {mergeConfirm, cookie + "=" + valid},
		"two":               {mergeConfirm, mergeCookie + "=" + valid + "; " + mergeCookie + "=" + valid},
		"query":             {mergeConfirm + "?version_id=" + otherID, mergeCookie + "=" + valid},
		"empty query":       {mergeConfirm + "?", mergeCookie + "=" + valid},
	} {
		t.Run(name, func(t *testing.T) {
			p.log.Reset()
			refusedMerge(t, p.send(tc.target, tc.cookies), http.StatusBadRequest, "no valid sign-in for a merge")
			if tc.cookies != "" {
				sent, err := http.ParseCookie(tc.cookies)
				if err != nil {
					t.Fatal("the test sends a malformed Cookie header")
				}
				for _, c := range sent {
					// The message leaves out the value, which is a credential.
					if strings.Contains(p.log.String(), c.Value) {
						t.Errorf("the log holds the value of the cookie %s that was sent", c.Name)
					}
				}
			}
			for _, value := range []string{"acme", repoID, pullID, versionID, opID, forgeClient, subject} {
				if strings.Contains(p.log.String(), value) {
					t.Errorf("the log holds %q", value)
				}
			}
		})
	}
	refused(t, p.send("/-/review/confirm", cookie+"="+valid), http.StatusBadRequest, "no valid sign-in for an approval")
}

// bob may merge the version otherwise, and every refusal is an error page without a form.
func TestConfirmMergeRefused(t *testing.T) {
	const noRepository = "no such repository"
	accounts := func(ids ...string) func(*pod) {
		return func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) {
				id := ids[0]
				if len(ids) > 1 {
					ids = ids[1:]
				}
				return id, true, nil
			}
		}
	}
	revoked := func(is bool, err error) func(*pod) {
		return func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return is, err }
		}
	}
	for name, tc := range map[string]struct {
		change func(*pod)
		edit   func(*margitv1.MergeConfirmation)
		status int
		text   string
	}{
		"no Read":     {func(p *pod) { p.denied[authz.Read] = true }, nil, http.StatusNotFound, noRepository},
		"no Write":    {func(p *pod) { p.denied[authz.Write] = true }, nil, http.StatusNotFound, noRepository},
		"no ReadSelf": {func(p *pod) { p.denied[authz.ReadSelf] = true }, nil, http.StatusNotFound, noRepository},
		"no repository": {nil, func(mc *margitv1.MergeConfirmation) {
			mc.MergeTicket.Repo, mc.Scope = "gone", "acme/gone:write"
		}, http.StatusNotFound, noRepository},
		"other repository ID": {
			func(p *pod) { p.cfg.Merge.Covers = func(string, string) bool { return true } },
			func(mc *margitv1.MergeConfirmation) { mc.MergeTicket.RepoId = otherID }, http.StatusNotFound, noRepository,
		},
		"forge client without the repository": {func(p *pod) { p.cfg.Merge.Covers = func(string, string) bool { return false } }, nil, http.StatusNotFound, noRepository},
		"forge client removed after git": {func(p *pod) {
			calls := 0
			p.cfg.Merge.Covers = func(string, string) bool { calls++; return calls == 1 }
		}, nil, http.StatusNotFound, noRepository},
		"other pull request": {nil, func(mc *margitv1.MergeConfirmation) { mc.MergeTicket.PullRequestId = otherID }, http.StatusNotFound, "isn't registered"},
		"other version":      {nil, func(mc *margitv1.MergeConfirmation) { mc.MergeTicket.VersionId = otherID }, http.StatusNotFound, "isn't registered"},
		"revoked":            {revoked(true, nil), nil, http.StatusBadRequest, "no valid sign-in for a merge"},
		"deadline passed since": {func(p *pod) {
			p.cfg.Access.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }
		}, nil, http.StatusBadRequest, "no valid sign-in for a merge"},
		"suspended": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return accountID, false, nil }
		}, nil, http.StatusForbidden, "Your account can't merge"},
		"no account":              {accounts(""), nil, http.StatusForbidden, "wait 10 seconds and reload this page"},
		"other account after git": {accounts(accountID, otherID), nil, http.StatusForbidden, "Your account can't merge"},
		"no decision":             {revoked(false, errors.New("boom "+subject)), nil, http.StatusInternalServerError, "couldn't complete"},
		"timeout":                 {revoked(false, context.DeadlineExceeded), nil, http.StatusServiceUnavailable, "too long"},
		"no review": {func(p *pod) {
			p.cfg.Decider.WAL = wal.NewWriter(p.s, p.cfg.Access.Guard, signingtest.Signer(), time.Now)
		}, nil, http.StatusConflict, "Review isn't available"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMergeConfirmPod(t)
			if tc.change != nil {
				tc.change(p)
			}
			p.unchanged(func() {
				refusedMerge(t, p.send(mergeConfirm, mergeCookie+"="+p.mergeConfirmation(tc.edit)), tc.status, tc.text)
			})
			if len(p.cfg.ReadSlots) != 0 {
				t.Error("a read slot is still taken")
			}
		})
	}
}

// The causes that the page must not tell apart get the same answer, headers included.
func TestConfirmMergeSame(t *testing.T) {
	send := func(change func(*pod), edit func(*margitv1.MergeConfirmation)) *httptest.ResponseRecorder {
		p := newMergeConfirmPod(t)
		change(p)
		return p.send(mergeConfirm, mergeCookie+"="+p.mergeConfirmation(edit))
	}
	account := func(id string, active bool) func(*pod) {
		return func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return id, active, nil }
		}
	}
	for name, answers := range map[string][]*httptest.ResponseRecorder{
		"repository": {
			send(func(*pod) {}, func(mc *margitv1.MergeConfirmation) { mc.MergeTicket.Repo, mc.Scope = "gone", "acme/gone:write" }),
			send(func(p *pod) { p.denied[authz.Write] = true }, nil),
			send(func(p *pod) { p.cfg.Merge.Covers = func(string, string) bool { return false } }, nil),
		},
		"account": {send(account("", true), nil), send(account(accountID, false), nil)},
	} {
		for _, w := range answers[1:] {
			if first := answers[0]; w.Code != first.Code || w.Body.String() != first.Body.String() || !maps.EqualFunc(w.Header(), first.Header(), slices.Equal) {
				t.Errorf("%s: %d %v %s\nand %d %v %s", name, w.Code, w.Header(), w.Body, first.Code, first.Header(), first.Body)
			}
		}
	}
}

// Git waits for the slots that fetches use, and runs none without one.
func TestConfirmMergeBusy(t *testing.T) {
	defer reviewpage.SetReadWait(10 * time.Millisecond)()
	p := newMergeConfirmPod(t)
	p.cfg.ReadSlots <- struct{}{}
	w := p.send(mergeConfirm, mergeCookie+"="+p.mergeConfirmation(nil))
	refusedMerge(t, w, http.StatusTooManyRequests, "busy")
	if w.Header().Get("Retry-After") != "10" || w.Header().Get("Connection") != "close" || len(p.cfg.ReadSlots) != 1 {
		t.Errorf("headers %v, %d slots taken", w.Header(), len(p.cfg.ReadSlots))
	}
}

// Every method but GET and POST is refused before the cookie is opened.
func TestConfirmMergeMethod(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	p.cfg.Merge.OpenConfirmation = func(string) (*margitv1.MergeConfirmation, error) {
		t.Error("the handler opened the confirmation")
		return nil, errors.New("not opened")
	}
	for _, m := range []string{http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		r := httptest.NewRequestWithContext(t.Context(), m, mergeConfirm, nil)
		r.Header.Set("Cookie", mergeCookie+"="+v)
		r.Header.Set("Origin", publicURL)
		w := httptest.NewRecorder()
		p.unchanged(func() { reviewpage.NewHandler(p.cfg).ServeHTTP(w, r) })
		refusedMerge(t, w, http.StatusMethodNotAllowed, "merged nothing")
		if allow := w.Header().Get("Allow"); allow != "GET, POST" {
			t.Errorf("%s: Allow %q, want GET, POST", m, allow)
		}
	}
}
