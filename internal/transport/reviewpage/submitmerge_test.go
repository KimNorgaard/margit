package reviewpage_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// mergeForm returns the fields of the merge page for the cookie value v.
func (p *pod) mergeForm(v string) url.Values {
	p.t.Helper()
	w := p.send(mergeConfirm, mergeCookie+"="+v)
	q := url.Values{}
	for _, m := range input.FindAllStringSubmatch(w.Body.String(), -1) {
		q.Set(m[1], html.UnescapeString(m[2]))
	}
	if len(q) == 0 {
		p.t.Fatalf("no form, status %d\n%s", w.Code, w.Body)
	}
	return q
}

func (p *pod) submitMerge(v string, form url.Values) *httptest.ResponseRecorder {
	p.t.Helper()
	return p.post(mergeConfirm, browserHeaders(), mergeCookie+"="+v, form.Encode())
}

// target returns the commit of the target branch.
func (p *pod) target() string {
	p.t.Helper()
	for _, r := range p.snapshot().Manifest.GetRefs() {
		if string(r.GetName()) == "refs/heads/main" {
			return r.GetOid()
		}
	}
	return ""
}

// ended checks that w is the page for a receipt with the given title and sequence.
func ended(t *testing.T, w *httptest.ResponseRecorder, title string, seq uint64) {
	t.Helper()
	b := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(b, "<h1>"+title+"</h1>") || !strings.Contains(b, fmt.Sprintf("as entry %d of", seq)) ||
		!strings.Contains(b, `<a href="`+forgeURL+"/acme/web.app/pulls/"+pullID+`">`) || strings.Contains(b, "<form") {
		t.Fatalf("status %d, want %q at %d\n%s", w.Code, title, seq, b)
	}
	if h := w.Header(); h.Get("Cache-Control") != "no-store" || h.Get("Content-Security-Policy") != "default-src 'none'; frame-ancestors 'none'" || h.Get("Set-Cookie") != "" {
		t.Errorf("headers %v", h)
	}
}

// The merge is bob's and holds the credential of the cookie. Sending the form again gives
// the first receipt, also when a new merge would be refused.
func TestSubmitMerge(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	mc, err := p.cfg.Merge.OpenConfirmation(v)
	if err != nil {
		t.Fatal(err)
	}
	form := p.mergeForm(v)
	seq := p.snapshot().Manifest.GetSeq() + 1
	first := p.submitMerge(v, form)
	ended(t, first, "Merge committed", seq)
	m := p.snapshot().Manifest
	_, e, err := wal.Read(t.Context(), p.s, signingtest.Verifier(t, fake.New(time.Now)), repoID, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	if m.GetSeq() != seq || p.target() != p.source || e.GetPush().GetMerge().GetOperationId() != opID ||
		e.GetActor() != subject || e.GetActorAccountId() != accountID || e.GetActorTokenId() != mc.GetTokenId() {
		t.Errorf("seq %d with entry %v, want bob's merge at %d", m.GetSeq(), e, seq)
	}

	p.unchanged(func() {
		w := p.submitMerge(v, form)
		ended(t, w, "Merge committed", seq)
		if w.Body.String() != first.Body.String() {
			t.Errorf("another answer than the first\n%s\n%s", w.Body, first.Body)
		}
	})
	if len(p.cfg.ReadSlots) != 0 {
		t.Error("a read slot is still taken")
	}
}

// The forge's cancellation commits first, so the page doesn't say that anything merged.
func TestSubmitMergeCanceled(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	form := p.mergeForm(v)
	forge := decide.Forge{ClientID: forgeClient, Authorize: func(context.Context) (string, error) { return forgeClient, nil }}
	got, err := p.cfg.Decider.CancelMerge(t.Context(), forge, otherID, repoID, p.mergeBinding())
	if err != nil {
		t.Fatal(err)
	}
	p.unchanged(func() {
		w := p.submitMerge(v, form)
		ended(t, w, "Merge canceled", got.Seq)
		if b := w.Body.String(); strings.Contains(b, "Storage merged") || !strings.Contains(b, "moved no branch") {
			t.Errorf("the answer doesn't tell the cancellation apart\n%s", b)
		}
	})
	if p.target() != p.base {
		t.Error("the target branch moved")
	}
}

// The merge commits, but the pod can't find that out. The page says so, and the same form
// then finds the receipt.
func TestSubmitMergeUnknownOutcome(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	form := p.mergeForm(v)
	seq := p.snapshot().Manifest.GetSeq() + 1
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
	w := p.submitMerge(v, form)
	refusedMerge(t, w, http.StatusServiceUnavailable, "still pending")
	if b := w.Body.String(); strings.Contains(b, "merged nothing") || !strings.Contains(b, "unknown whether") {
		t.Errorf("the answer claims an outcome\n%s", b)
	}
	if got := p.snapshot().Manifest.GetSeq(); got != seq {
		t.Fatalf("seq %d, want the merge at %d", got, seq)
	}
	p.cfg.Decider.WAL = p.cfg.Access.WAL
	p.unchanged(func() { ended(t, p.submitMerge(v, form), "Merge committed", seq) })
}

// The origin comes before the cookie, and the cookie before the form.
func TestSubmitMergeRequest(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	body := p.mergeForm(v).Encode()
	open, opened := p.cfg.Merge.OpenConfirmation, 0
	p.cfg.Merge.OpenConfirmation = func(v string) (*margitv1.MergeConfirmation, error) {
		opened++
		return open(v)
	}
	for name, h := range map[string]http.Header{
		"nothing":    {},
		"null alone": {"Origin": {"null"}},
		"forge":      {"Origin": {forgeURL}, "Sec-Fetch-Site": {"same-origin"}},
		"cross-site": {"Origin": {"null"}, "Sec-Fetch-Site": {"cross-site"}},
	} {
		t.Run(name, func(t *testing.T) {
			h.Set("Content-Type", formType)
			p.unchanged(func() {
				refusedMerge(t, p.post(mergeConfirm, h, mergeCookie+"="+v, body), http.StatusForbidden, "didn't come from the merge page")
			})
			if opened != 0 {
				t.Error("the cookie was opened")
			}
		})
	}
	for name, tc := range map[string]struct{ target, cookies string }{
		"no cookie":    {mergeConfirm, ""},
		"changed":      {mergeConfirm, mergeCookie + "=" + v[:len(v)-2]},
		"approval":     {mergeConfirm, mergeCookie + "=" + p.confirmation(0, nil)},
		"other cookie": {mergeConfirm, cookie + "=" + v},
		"two":          {mergeConfirm, mergeCookie + "=" + v + "; " + mergeCookie + "=" + v},
		"query":        {mergeConfirm + "?x=y", mergeCookie + "=" + v},
	} {
		t.Run(name, func(t *testing.T) {
			p.unchanged(func() {
				refusedMerge(t, p.post(tc.target, browserHeaders(), tc.cookies, body), http.StatusBadRequest, "no valid sign-in for a merge")
			})
		})
	}
}

// Every value has to be the one that the page of this cookie shows, and the access check
// doesn't run for another form.
func TestSubmitMergeForm(t *testing.T) {
	p := newMergeConfirmPod(t)
	v := p.mergeConfirmation(nil)
	form := p.mergeForm(v)
	valid := form.Encode()
	covers := p.cfg.Merge.Covers
	p.cfg.Merge.Covers = func(string, string) bool {
		t.Error("the forge client check ran")
		return false
	}
	bodies := map[string]string{
		"empty": "", "unknown field": valid + "&x=y",
		"too large":     strings.Replace(valid, "marker=", "marker="+strings.Repeat("y", 16<<10), 1),
		"approval form": p.form(p.confirmation(0, nil)).Encode(),
	}
	for name := range form {
		q := maps.Clone(form)
		q.Del(name)
		bodies["no "+name] = q.Encode()
		bodies["two of "+name] = valid + "&" + name + "=" + url.QueryEscape(form.Get(name))
	}
	commit := strings.Repeat("a", 40)
	for name, value := range map[string]string{
		"form_token": strings.Repeat("B", 43), "operation_id": otherID, "forge_client_id": "other",
		"request_digest": strings.Repeat("0", 96), "account_id": otherID, "marker": "initial-" + otherID,
		"repository_id": otherID, "pull_request_id": otherID, "version_id": otherID,
		"source_ref_raw": "cmVmcy9oZWFkcy9vdGhlcg==", "target_ref_raw": "cmVmcy9oZWFkcy9vdGhlcg==",
		"source_oid": commit, "target_oid": commit, "merge_base": commit,
	} {
		if !form.Has(name) {
			t.Fatalf("the form has no %s", name)
		}
		q := maps.Clone(form)
		q.Set(name, value)
		bodies["other "+name] = q.Encode()
	}
	refuse := func(v, body string, h http.Header) {
		t.Helper()
		p.unchanged(func() {
			refusedMerge(t, p.post(mergeConfirm, h, mergeCookie+"="+v, body), http.StatusBadRequest, "merged nothing")
		})
	}
	for name, body := range bodies {
		t.Run(name, func(*testing.T) { refuse(v, body, browserHeaders()) })
	}
	plain := browserHeaders()
	plain.Set("Content-Type", "text/plain")
	refuse(v, valid, plain)

	// A second tab has signed in again, so its cookie replaced the first one.
	refuse(p.mergeConfirmation(func(mc *margitv1.MergeConfirmation) { mc.FormToken = strings.Repeat("B", 42) + "A" }), valid, browserHeaders())

	p.cfg.Merge.Covers = covers
	ended(t, p.submitMerge(v, form), "Merge committed", p.snapshot().Manifest.GetSeq())
}

// Access, the forge client or the deadline can end before the request or after a lost CAS,
// and nothing commits then.
func TestSubmitMergeAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		lose   func(*pod)
		status int
		text   string
	}{
		"Write": {func(p *pod) { p.denied[authz.Write] = true }, http.StatusNotFound, "no such repository"},
		"forge client": {func(p *pod) {
			p.cfg.Merge.Covers = func(string, string) bool { return false }
		}, http.StatusNotFound, "no such repository"},
		"deadline": {func(p *pod) {
			p.cfg.Access.Now = func() time.Time { return time.Now().Add(15 * time.Minute) }
		}, http.StatusBadRequest, "no valid sign-in for a merge"},
		"revoked": {func(p *pod) {
			p.cfg.Access.Revoked = func(context.Context, *margitv1.AccessToken) (bool, error) { return true, nil }
		}, http.StatusBadRequest, "no valid sign-in for a merge"},
		"suspended": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return accountID, false, nil }
		}, http.StatusForbidden, "Your account can't merge with this sign-in.</p>"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMergeConfirmPod(t)
			v := p.mergeConfirmation(nil)
			form := p.mergeForm(v)

			// The handler copies cfg, so its checks go through this one.
			access, covers := p.cfg.Access, p.cfg.Merge.Covers
			p.cfg.Access.Now = func() time.Time { return access.Now() }
			p.cfg.Access.Revoked = func(ctx context.Context, at *margitv1.AccessToken) (bool, error) { return access.Revoked(ctx, at) }
			p.cfg.Access.Accepts = func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
				return access.Accepts(ctx, subject, issued)
			}
			p.cfg.Merge.Covers = func(client, repo string) bool { return covers(client, repo) }
			cas := 0
			p.cfg.Decider.WAL = p.writer(&hookStore{Store: p.s, before: func() {
				if cas++; cas == 1 {
					p.turnPublic()
					merge := *p.cfg.Merge
					other := &pod{denied: p.denied}
					other.cfg.Access, other.cfg.Merge = access, &merge
					merge.Covers = covers
					tc.lose(other)
					access, covers = other.cfg.Access, merge.Covers
				}
			}})
			refusedMerge(t, p.submitMerge(v, form), tc.status, tc.text)
			if cas != 1 || p.target() != p.base {
				t.Errorf("%d CASes with main at %s, want only the lost one", cas, p.target())
			}
			p.unchanged(func() { refusedMerge(t, p.submitMerge(v, form), tc.status, tc.text) })
			if cas != 1 {
				t.Errorf("%d CASes after access was lost", cas)
			}
		})
	}
}

// A refusal gives its reason and claims nothing about another request. An error of a check
// is never taken for a receipt.
func TestSubmitMergeRefused(t *testing.T) {
	const nothing = "This request merged nothing"
	admit := func(err error) func(*pod) {
		return func(p *pod) {
			p.cfg.Merge.Merger.Admit = policy.New(authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
				return false, err
			}))
		}
	}
	for name, tc := range map[string]struct {
		change func(*pod)
		status int
		text   string
	}{
		"rule": {
			admit(fmt.Errorf("%w: refs/heads/\u05d0<b>\\u05d0", admission.ErrDenied)), http.StatusConflict,
			nothing + `. Reason: policy: authorize: admission: denied: refs/heads/<mark>\u05d0</mark><b><mark>\\</mark>u05d0.</p>`,
		},
		"no write access": {admit(nil), http.StatusNotFound, "There is no such repository, or you have no access to it.</p>"},
		"other account": {func(p *pod) {
			p.cfg.Access.Accepts = func(context.Context, string, time.Time) (string, bool, error) { return otherID, true, nil }
		}, http.StatusConflict, "requested for another account"},
		"operation reused": {admit(wal.ErrOperationReused), http.StatusConflict, "used for another merge"},
		"no room":          {admit(wal.ErrManifestTooLarge), http.StatusConflict, "no room"},
		"conflict":         {admit(wal.ErrConflict), http.StatusConflict, "kept changing"},
		"commit delay":     {admit(wal.ErrCommitDelay), http.StatusServiceUnavailable, "too long"},
		"ended":            {admit(decide.ErrMergeEnded), http.StatusInternalServerError, "couldn't complete"},
		"no decision":      {admit(errors.New("boom " + subject)), http.StatusInternalServerError, "couldn't complete"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newMergeConfirmPod(t)
			v := p.mergeConfirmation(nil)
			form := p.mergeForm(v)
			tc.change(p)
			p.unchanged(func() {
				w := p.submitMerge(v, form)
				refusedMerge(t, w, tc.status, tc.text)
				if b := w.Body.String(); strings.Contains(b, "<b>") || name == "rule" && !strings.Contains(b, `<mark>\u05d0</mark>&lt;b&gt;<mark>\\</mark>u05d0`) {
					t.Errorf("the ref isn't escaped and marked\n%s", b)
				}
			})
			if len(p.cfg.ReadSlots) != 0 {
				t.Error("a read slot is still taken")
			}
		})
	}
}

// A page that has no form can't be bypassed with one made by hand.
func TestSubmitMergePatchNotShown(t *testing.T) {
	p := newPodWith(t, "\xff\n")
	p.cfg.Merge = newMergeConfirmPod(t).cfg.Merge
	v := p.mergeConfirmation(nil)
	if w := p.send(mergeConfirm, mergeCookie+"="+v); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "<form") {
		t.Fatalf("status %d, want a page without a form\n%s", w.Code, w.Body)
	}
	b := p.mergeBinding()
	form := newMergeConfirmPodForm(t)
	form.Set("source_oid", b.GetSourceOid())
	form.Set("target_oid", b.GetTargetOid())
	form.Set("merge_base", b.GetMergeBase())
	form.Set("request_digest", fmt.Sprintf("%x", b.GetRequestDigest()))
	p.unchanged(func() { refusedMerge(t, p.submitMerge(v, form), http.StatusConflict, "can't show the patch") })
}

// newMergeConfirmPodForm returns the form of another pod's page for the same merge.
func newMergeConfirmPodForm(t *testing.T) url.Values {
	t.Helper()
	p := newMergeConfirmPod(t)
	return p.mergeForm(p.mergeConfirmation(nil))
}
