package reviewpage_test

import (
	"bufio"
	"context"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const formType = "application/x-www-form-urlencoded"

// browserHeaders are those that a browser sends with the page's form.
func browserHeaders() http.Header {
	return http.Header{"Origin": {"null"}, "Sec-Fetch-Site": {"same-origin"}, "Content-Type": {formType}}
}

// form returns the fields of the page for the cookie value v.
func (p *pod) form(v string) url.Values {
	p.t.Helper()
	w := p.send("/-/review/confirm", cookie+"="+v)
	q := url.Values{}
	for _, m := range input.FindAllStringSubmatch(w.Body.String(), -1) {
		q.Set(m[1], html.UnescapeString(m[2]))
	}
	if len(q) == 0 {
		p.t.Fatalf("no form, status %d\n%s", w.Code, w.Body)
	}
	return q
}

// post sends body to a server, because a recorder has no read deadline.
func (p *pod) post(target string, h http.Header, cookies, body string) *httptest.ResponseRecorder {
	p.t.Helper()
	srv := httptest.NewServer(reviewpage.NewHandler(p.cfg))
	defer srv.Close()
	r, err := http.NewRequestWithContext(p.t.Context(), http.MethodPost, srv.URL+target, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	maps.Copy(r.Header, h)
	r.Header.Set("Cookie", cookies)
	resp, err := srv.Client().Do(r)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	w := httptest.NewRecorder()
	maps.Copy(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		p.t.Fatal(err)
	}
	return w
}

func (p *pod) submit(v string, form url.Values) *httptest.ResponseRecorder {
	p.t.Helper()
	return p.post("/-/review/confirm", browserHeaders(), cookie+"="+v, form.Encode())
}

func (p *pod) snapshot() manifest.Snapshot {
	p.t.Helper()
	snap, err := p.cfg.Access.Guard.Read(p.t.Context(), repoID)
	if err != nil {
		p.t.Fatal(err)
	}
	return snap
}

// unchanged fails the test if fn commits anything.
func (p *pod) unchanged(fn func()) {
	p.t.Helper()
	before := p.snapshot().Version
	fn()
	if p.snapshot().Version != before {
		p.t.Error("the manifest changed")
	}
}

// turnPublic is a commit by somebody else that changes neither branch.
func (p *pod) turnPublic() {
	p.t.Helper()
	if _, err := p.cfg.Access.WAL.SetVisibility(p.t.Context(), wal.Actor{}, repoID, p.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		p.t.Fatal(err)
	}
}

func approved(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Approval recorded") ||
		!strings.Contains(w.Body.String(), `<a href="`+forgeURL+"/acme/web.app/pulls/"+pullID+`">`) {
		t.Fatalf("status %d, want an approval\n%s", w.Code, w.Body)
	}

	// The same answer goes to a repeated request, after a withdrawal too.
	if b := w.Body.String(); strings.Contains(b, "It counts") || !strings.Contains(b, "doesn't show whether the approval still counts") {
		t.Errorf("the answer says more than that the approval was recorded\n%s", b)
	}
	if h := w.Header(); h.Get("Cache-Control") != "no-store" || h.Get("Content-Security-Policy") != "default-src 'none'; frame-ancestors 'none'" || h.Get("Set-Cookie") != "" {
		t.Errorf("headers %v", h)
	}
}

// The approval is bob's and holds the credential of the cookie. Sending the form again
// gives the first receipt, also when the page says that the approval counts already and
// after a withdrawal.
func TestSubmit(t *testing.T) {
	p := newPod(t)
	v := p.confirmation(0, nil)
	rc, err := p.cfg.Open(v)
	if err != nil {
		t.Fatal(err)
	}
	form := p.form(v)
	before := p.snapshot().Manifest.GetSeq()
	first := p.submit(v, form)
	approved(t, first)
	m := p.snapshot().Manifest
	_, e, err := wal.Read(t.Context(), p.s, signingtest.Verifier(t, fake.New(time.Now)), repoID, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	if a := e.GetApprove(); m.GetSeq() != before+1 || a.GetOperationId() != opID || a.GetVersionId() != versionID || a.GetSourceOid() != p.source || a.GetMergeBase() != p.base ||
		e.GetActorAccountId() != accountID || a.GetApproval().GetReviewerSubject() != subject || a.GetApproval().GetTokenId() != rc.GetTokenId() {
		t.Errorf("seq %d with entry %v, want bob's approval at %d", m.GetSeq(), e, before+1)
	}
	again := func(when string) {
		t.Helper()
		p.unchanged(func() {
			w := p.submit(v, form)
			approved(t, w)
			if w.Body.String() != first.Body.String() {
				t.Errorf("%s: another answer than the first\n%s\n%s", when, w.Body, first.Body)
			}
		})
	}
	if w := p.send("/-/review/confirm", cookie+"="+v); !strings.Contains(w.Body.String(), "already counts") || strings.Contains(w.Body.String(), "<form") {
		t.Errorf("the page after the approval\n%s", w.Body)
	}
	again("while the approval counts")

	bob := wal.Actor{Subject: subject, AccountID: accountID, TokenID: rc.GetTokenId()}
	if _, err := p.cfg.Access.WAL.Withdraw(t.Context(), bob, repoID, p.snapshot(), marker, &margitv1.Withdraw{
		OperationId: otherID, PullRequestId: pullID, VersionId: versionID, ReviewerAccountId: accountID,
	}); err != nil {
		t.Fatal(err)
	}
	again("after the withdrawal")

	// Another operation can't undo the withdrawal.
	next := p.confirmation(0, func(rc *margitv1.ReviewConfirmation) { rc.OperationId = tokenID })
	form.Set("operation_id", tokenID)
	p.unchanged(func() { refused(t, p.submit(next, form), http.StatusConflict, "approved nothing") })
	if len(p.cfg.ReadSlots) != 0 {
		t.Error("a read slot is still taken")
	}
}

// The approval commits, but the pod can't find that out. The writer retries any other
// failed read for a minute.
func TestSubmitUnknownOutcome(t *testing.T) {
	p := newPod(t)
	v := p.confirmation(0, nil)
	form := p.form(v)
	before := p.snapshot().Manifest.GetSeq()
	sent := false
	p.cfg.Decider.WAL = p.writer(&hookStore{Store: p.s, after: func() error {
		sent = true
		return objectstore.ErrUnknownOutcome
	}, get: func() error {
		if sent {
			return manifest.ErrSchemaVersion
		}
		return nil
	}})
	refused(t, p.submit(v, form), http.StatusServiceUnavailable, "unknown whether")
	if got := p.snapshot().Manifest.GetSeq(); got != before+1 {
		t.Fatalf("seq %d, want the approval at %d", got, before+1)
	}
	p.cfg.Decider.WAL = p.cfg.Access.WAL
	p.unchanged(func() { approved(t, p.submit(v, form)) })
}

// hookStore calls after behind each manifest CAS, before ahead of it and get ahead of
// each manifest read. An error replaces the result.
type hookStore struct {
	*fake.Store
	before     func()
	after, get func() error
}

func (h *hookStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != manifest.Key(repoID) {
		return h.Store.Put(ctx, key, body, size, cond)
	}
	if h.before != nil {
		h.before()
	}
	v, err := h.Store.Put(ctx, key, body, size, cond)
	if err == nil && h.after != nil {
		return "", h.after()
	}
	return v, err
}

func (h *hookStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == manifest.Key(repoID) && h.get != nil {
		if err := h.get(); err != nil {
			return nil, err
		}
	}
	return h.Store.Get(ctx, key, v)
}

func (p *pod) writer(s *hookStore) *wal.Writer {
	guard := wal.NewGuard(s, signingtest.Verifier(p.t, fake.New(time.Now)))
	return wal.NewWriter(s, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
}

// The rules of ADR 0075 apply before the cookie is opened.
func TestSubmitOrigin(t *testing.T) {
	p := newPod(t)
	v := p.confirmation(0, nil)
	form := p.form(v)
	opened := 0
	open := p.cfg.Open
	p.cfg.Open = func(v string) (*margitv1.ReviewConfirmation, error) {
		opened++
		return open(v)
	}
	for name, tc := range map[string]struct {
		origin, site []string
		ok           bool
	}{
		"nothing":                 {nil, nil, false},
		"null alone":              {[]string{"null"}, nil, false},
		"other":                   {[]string{"https://forge.example"}, nil, false},
		"other, same-origin":      {[]string{"https://forge.example"}, []string{"same-origin"}, false},
		"other scheme":            {[]string{"http://git.example"}, nil, false},
		"two":                     {[]string{publicURL, publicURL}, nil, false},
		"same-site":               {[]string{publicURL}, []string{"same-site"}, false},
		"cross-site, null":        {[]string{"null"}, []string{"cross-site"}, false},
		"none":                    {nil, []string{"none"}, false},
		"two sites":               {nil, []string{"same-origin", "same-origin"}, false},
		"exact":                   {[]string{publicURL}, nil, true},
		"same-origin":             {nil, []string{"same-origin"}, true},
		"null, same-origin":       {[]string{"null"}, []string{"same-origin"}, true},
		"exact and same-origin":   {[]string{publicURL}, []string{"same-origin"}, true},
		"empty origin, no header": {[]string{""}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			opened = 0
			h := http.Header{"Origin": tc.origin, "Sec-Fetch-Site": tc.site, "Content-Type": {formType}}
			w := p.post("/-/review/confirm", h, cookie+"="+v, form.Encode())
			if tc.ok {
				approved(t, w)
				return
			}
			refused(t, w, http.StatusForbidden, "didn't come from")
			if opened != 0 {
				t.Error("the cookie was opened")
			}
		})
	}
}

// Every value has to be the one that the page of this cookie shows.
func TestSubmitForm(t *testing.T) {
	p := newPod(t)
	v := p.confirmation(0, nil)
	form := p.form(v)
	valid := form.Encode()
	bodies := map[string]string{
		"empty": "", "unknown field": valid + "&x=y", "malformed": valid + "&%zz",

		// Without the limit, this is a form for another marker, which is 409.
		"too large": strings.Replace(valid, "marker=", "marker="+strings.Repeat("y", 16<<10), 1),
	}
	for name := range form {
		q := maps.Clone(form)
		q.Del(name)
		bodies["no "+name] = q.Encode()
		q.Set(name, "")
		bodies["empty "+name] = q.Encode()
		bodies["two of "+name] = valid + "&" + name + "=" + url.QueryEscape(form.Get(name))
	}
	for _, name := range []string{"operation_id", "account_id", "repository_id", "pull_request_id", "version_id"} {
		q := maps.Clone(form)
		q.Set(name, otherID)
		bodies["other "+name] = q.Encode()
	}
	for name, value := range map[string]string{
		"form_token": strings.Repeat("B", 43), "latest_withdrawal_seq": "7",
		"source_ref_raw": "x", "source_oid": "main", "target_oid": strings.Repeat("A", 40), "merge_base": "HEAD",
	} {
		q := maps.Clone(form)
		q.Set(name, value)
		bodies["bad "+name] = q.Encode()
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			p.unchanged(func() {
				refused(t, p.post("/-/review/confirm", browserHeaders(), cookie+"="+v, body), http.StatusBadRequest, "approved nothing")
			})
		})
	}
	t.Run("content type", func(t *testing.T) {
		h := browserHeaders()
		h.Set("Content-Type", "text/plain")
		p.unchanged(func() {
			refused(t, p.post("/-/review/confirm", h, cookie+"="+v, valid), http.StatusBadRequest, "approved nothing")
		})
	})

	// These have the right form, so only the registration tells them apart.
	for name, value := range map[string]string{
		"source_ref_raw": "cmVmcy9oZWFkcy9vdGhlcg==", "target_ref_raw": "cmVmcy9oZWFkcy9vdGhlcg==",
		"source_oid": strings.Repeat("a", 40), "target_oid": strings.Repeat("a", 40), "merge_base": strings.Repeat("a", 40),
		"marker": "initial-" + otherID,
	} {
		t.Run("other "+name, func(t *testing.T) {
			q := maps.Clone(form)
			q.Set(name, value)
			p.unchanged(func() { refused(t, p.submit(v, q), http.StatusConflict, "") })
		})
	}

	// A second tab has signed in again, so its cookie replaced the first one.
	t.Run("old tab", func(t *testing.T) {
		later := p.confirmation(0, func(rc *margitv1.ReviewConfirmation) {
			rc.FormToken = strings.Repeat("B", 42) + "A"
		})
		p.unchanged(func() { refused(t, p.submit(later, form), http.StatusBadRequest, "approved nothing") })
	})
	approved(t, p.submit(v, form))
}

func TestSubmitCookie(t *testing.T) {
	p := newPod(t)
	v := p.confirmation(0, nil)
	body := p.form(v).Encode()
	access, _, err := token.Issue(p.key, token.Claims{Subject: subject, Scopes: []string{"acme/web.app:write"}}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ target, cookies string }{
		"none":         {"/-/review/confirm", ""},
		"changed":      {"/-/review/confirm", cookie + "=" + v[:len(v)-2]},
		"expired":      {"/-/review/confirm", cookie + "=" + p.confirmation(token.ConfirmationLifetime, nil)},
		"access token": {"/-/review/confirm", cookie + "=" + access},
		"other cookie": {"/-/review/confirm", "__Host-margit-session=" + v},
		"two":          {"/-/review/confirm", cookie + "=" + v + "; " + cookie + "=" + v},
		"query":        {"/-/review/confirm?x=y", cookie + "=" + v},
		"empty query":  {"/-/review/confirm?", cookie + "=" + v},
	} {
		t.Run(name, func(t *testing.T) {
			h := browserHeaders()
			h.Set("Authorization", "Bearer "+access)
			p.unchanged(func() {
				refused(t, p.post(tc.target, h, tc.cookies, body), http.StatusBadRequest, "no valid sign-in")
			})
		})
	}
}

// Access that ends before the request or after a lost CAS ends the approval.
func TestSubmitAccess(t *testing.T) {
	deny := func(act authz.Action) func(*pod) { return func(p *pod) { p.denied[act] = true } }
	for name, tc := range map[string]struct {
		lose   func(*pod)
		status int
		text   string
	}{
		"Read":     {deny(authz.Read), http.StatusNotFound, "no such repository"},
		"Write":    {deny(authz.Write), http.StatusNotFound, "no such repository"},
		"ReadSelf": {deny(authz.ReadSelf), http.StatusNotFound, "no such repository"},
		"expired": {func(p *pod) {
			p.cfg.Access.Now = func() time.Time { return time.Now().Add(token.ConfirmationLifetime) }
		}, http.StatusBadRequest, "no valid sign-in"},
		"revoked": {func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return true, nil }
		}, http.StatusBadRequest, "no valid sign-in"},
		"suspended": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return accountID, false, nil }
		}, http.StatusForbidden, "Your account can't approve with this sign-in.</p>"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPod(t)
			v := p.confirmation(0, nil)
			form := p.form(v)

			// The handler copies cfg, so its checks go through this one.
			access := p.cfg.Access
			p.cfg.Access.Now = func() time.Time { return access.Now() }
			p.cfg.Access.Revoked = func(ctx context.Context, at *margitv1.AccessToken) (bool, error) { return access.Revoked(ctx, at) }
			p.cfg.Access.Accepts = func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
				return access.Accepts(ctx, subject, issued)
			}
			cas := 0
			p.cfg.Decider.WAL = p.writer(&hookStore{Store: p.s, before: func() {
				if cas++; cas == 1 {
					p.turnPublic()
					other := &pod{denied: p.denied}
					other.cfg.Access = access
					tc.lose(other)
					access = other.cfg.Access
				}
			}})
			refused(t, p.submit(v, form), tc.status, tc.text)
			if cas != 1 {
				t.Errorf("%d CASes, want only the lost one", cas)
			}

			// Now it is gone before the request.
			p.unchanged(func() { refused(t, p.submit(v, form), tc.status, tc.text) })
			if cas != 1 {
				t.Errorf("%d CASes after access was lost", cas)
			}
		})
	}
	t.Run("kept", func(t *testing.T) {
		p := newPod(t)
		v := p.confirmation(0, nil)
		form := p.form(v)
		cas := 0
		p.cfg.Decider.WAL = p.writer(&hookStore{Store: p.s, before: func() {
			if cas++; cas == 1 {
				p.turnPublic()
			}
		}})
		approved(t, p.submit(v, form))
		if cas != 2 {
			t.Errorf("%d CASes, want a retry", cas)
		}
	})
}

// A page that has no form can't be bypassed with one made by hand.
func TestSubmitPatchNotShown(t *testing.T) {
	for name, content := range map[string]string{"too large": strings.Repeat("0123456789abcde\n", 1<<16), "not UTF-8": "\xff\n"} {
		t.Run(name, func(t *testing.T) {
			v := newPod(t).confirmation(0, nil)
			p := newPodWith(t, content)
			if w := p.send("/-/review/confirm", cookie+"="+v); strings.Contains(w.Body.String(), "<form") || !strings.Contains(w.Body.String(), "Storage API") {
				t.Fatalf("want a page without a form\n%s", w.Body)
			}
			form := newPod(t).form(v)
			form.Set("source_oid", p.source)
			form.Set("target_oid", p.base)
			form.Set("merge_base", p.base)
			p.unchanged(func() { refused(t, p.submit(v, form), http.StatusConflict, "can't show the patch") })

			// The Storage API uses the same Decider without the page's rule.
			bob := wal.Actor{Subject: subject, AccountID: accountID, TokenID: tokenID}
			_, err := p.cfg.Decider.Approve(t.Context(), decide.Caller{Actor: bob, Authorize: func(context.Context, authz.Action) (wal.Actor, error) { return bob, nil }},
				repoID, decide.Target{RepositoryID: repoID, Marker: marker}, &margitv1.Approve{
					OperationId: opID, PullRequestId: pullID, VersionId: versionID,
					SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), SourceOid: p.source, TargetOid: p.base, MergeBase: p.base,
				})
			if err != nil {
				t.Errorf("approval without the page: %v", err)
			}
		})
	}
}

// A refusal before the form doesn't wait for it, and a stalled form ends the request.
func TestSubmitStalledBody(t *testing.T) {
	defer reviewpage.SetFormWait(50 * time.Millisecond)()
	p := newMergeConfirmPod(t)
	srv := httptest.NewServer(reviewpage.NewHandler(p.cfg))
	defer srv.Close()
	v := p.confirmation(0, nil)
	for name, tc := range map[string]struct {
		target, headers string
		status          int
	}{
		"other origin": {"/-/review/confirm", "Origin: https://forge.example\r\n", http.StatusForbidden},
		"no cookie":    {"/-/review/confirm", "Origin: " + publicURL + "\r\n", http.StatusBadRequest},
		"stalled":      {"/-/review/confirm", "Origin: " + publicURL + "\r\nContent-Type: " + formType + "\r\nCookie: " + cookie + "=" + v + "\r\n", http.StatusBadRequest},
		"other route":  {"/-/review/approve", "", http.StatusMethodNotAllowed},

		"merge, other origin": {mergeConfirm, "Origin: https://forge.example\r\n", http.StatusForbidden},
		"merge, no cookie":    {mergeConfirm, "Origin: " + publicURL + "\r\n", http.StatusBadRequest},
		"merge, stalled":      {mergeConfirm, "Origin: " + publicURL + "\r\nContent-Type: " + formType + "\r\nCookie: " + mergeCookie + "=" + p.mergeConfirmation(nil) + "\r\n", http.StatusBadRequest},

		// ServeMux doesn't take these for the route, although the first has its decoded path.
		"escaped slash": {"/-/review%2Fconfirm", "", http.StatusNotFound},
		"double slash":  {"/-/review//confirm", "", http.StatusTemporaryRedirect},
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(conn, "POST "+tc.target+" HTTP/1.1\r\nHost: x\r\n"+tc.headers+"Content-Length: 5\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no answer before the body: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Errorf("status %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

// The first access check has a time limit too, although Approve hasn't started yet.
func TestSubmitSlowAccess(t *testing.T) {
	defer reviewpage.SetCheckWait(200 * time.Millisecond)()
	p := newPod(t)
	v := p.confirmation(0, nil)
	form := p.form(v)
	calls := 0
	p.cfg.Access.Revoked = func(ctx context.Context, _ *margitv1.AccessToken) (bool, error) {
		calls++
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(5 * time.Second):
			return false, nil
		}
	}
	p.unchanged(func() { refused(t, p.submit(v, form), http.StatusServiceUnavailable, "too long") })
	if calls != 1 {
		t.Errorf("%d access checks, want only the first", calls)
	}
}

// deadlineRecorder is a recorder for submit, which needs a read deadline.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *deadlineRecorder) SetReadDeadline(d time.Time) error {
	w.deadline = d
	return nil
}

// An expired deadline after EOF can cancel net/http's next request on the connection.
func TestRefusedFormDeadline(t *testing.T) {
	approval, merge := newPod(t), newMergeConfirmPod(t)
	for _, tc := range []struct {
		p             *pod
		path, cookies string
	}{
		{approval, "/-/review/confirm", cookie + "=" + approval.confirmation(0, nil)},
		{merge, mergeConfirm, mergeCookie + "=" + merge.mergeConfirmation(nil)},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader("incomplete=form"))
		maps.Copy(r.Header, browserHeaders())
		r.Header.Set("Cookie", tc.cookies)
		w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		reviewpage.NewHandler(tc.p.cfg).ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !w.deadline.IsZero() {
			t.Errorf("%s: status %d, read deadline %v, want 400 with no deadline", tc.path, w.Code, w.deadline)
		}
	}
}

// An access check that passes at the deadline is too late, even if the timer that ends
// its context hasn't run yet.
func TestSubmitAccessDeadline(t *testing.T) {
	for took, status := range map[time.Duration]int{
		time.Minute - time.Nanosecond: http.StatusOK,
		time.Minute:                   http.StatusServiceUnavailable,
	} {
		t.Run(took.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newPod(t)
				v := p.confirmation(0, nil)
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/-/review/confirm", strings.NewReader(p.form(v).Encode()))
				maps.Copy(r.Header, browserHeaders())
				r.Header.Set("Cookie", cookie+"="+v)
				calls := 0
				p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) {
					if calls++; calls == 1 {
						time.Sleep(took)
					}
					return false, nil
				}
				w := httptest.NewRecorder()
				before := p.snapshot().Version
				reviewpage.NewHandler(p.cfg).ServeHTTP(&deadlineRecorder{ResponseRecorder: w}, r)
				if status == http.StatusOK {
					approved(t, w)
					return
				}
				refused(t, w, status, "too long")
				if calls != 1 || p.snapshot().Version != before {
					t.Errorf("%d access checks, want only the first and no commit", calls)
				}
			})
		})
	}
}
