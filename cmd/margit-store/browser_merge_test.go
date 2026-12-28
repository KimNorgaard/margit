package main

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

var confirmMergeLink = regexp.MustCompile(`<a href="([^"]+)">Confirm merge</a>`)

// submittedForm returns the hidden fields that a browser sends when someone presses button
// in the form of body that posts to path. It reports false unless body has one such form
// with that button.
func submittedForm(body, path, button string) (url.Values, bool) {
	form := regexp.MustCompile(`(?s)<form(?: class="[^"]*")? action="` + regexp.QuoteMeta(path) + `" method="post"[^>]*>(.*?)</form>`)
	m := form.FindAllStringSubmatch(body, -1)
	if len(m) != 1 || !strings.Contains(m[0][1], `<button type="submit">`+button+`</button>`) {
		return nil, false
	}
	return approvalFields(reply{body: m[0][1]}), true
}

// withoutQuery returns location without its query, which can hold a ticket.
func withoutQuery(location string) string {
	location, _, _ = strings.Cut(location, "?")
	return location
}

// alice reserves a merge with the form on the forge's page, follows the link there through
// the ticket and storage's sign-in, and presses the button on storage's page. Only that
// button moves main, and only the receipt ends the merge in the forge's database. Neither
// form leaves its origin, which the form-action of both policies needs. No browser enforces
// the policies here. No failure prints a page, a ticket or the value of a cookie.
// See docs/adr/0092-browser-merge.md and docs/adr/0113-browser-merge-handoff.md.
func TestBrowserMergeRoundTrip(t *testing.T) {
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	h.idp.subject = func(string) string { return "alice" }

	// serve can't turn on browser merges yet, so the test adds the ticket route to one pod
	// and the sign-in and the page to another.
	var f *authSetup
	var cfg storageapi.Config
	o := h.options(h.b, h.st, func(c *storageapi.Config) {
		c.SealMergeTicket = func(mt *margitv1.MergeTicket) (string, error) {
			return token.SealMergeTicket(f.key, mt, time.Now())
		}
		cfg = *c
	})
	setup := o.setup
	o.setup = func(s *authSetup) {
		setup(s)
		f = s
	}
	h.srv = policyPod(t, h.idp, h.st, o)
	credential := "forge:" + forgeSecret(7)
	storage := client.New(h.srv.URL, nil, h.srv.Client())
	pr := h.openRegistered(db)
	pull := "/acme/app/pulls/" + pr.ID
	forge, sent := registeringForge(t, h.registerPod, db, [32]byte{2}, func(a *webui.Auth) {
		a.MergePull = func(ctx context.Context, c *client.Client, p webui.MergePost) error {
			return pulls.PostMerge(ctx, db, c, credential, pulls.MergePost(p))
		}
		a.MergeTicket = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
			return pulls.MergeTicket(ctx, db, c, credential, pulls.MergeContinuation(p))
		}
		a.MergeLink = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
			return pulls.MergeLink(ctx, db, c, pulls.MergeContinuation(p))
		}
	})
	h.serveMerges(f, cfg, "forge")
	session := signIn(t, forge, forge)
	before := h.read()

	// checked fails unless w has the forge's production policy.
	checked := func(name string, w *httptest.ResponseRecorder, status int) *httptest.ResponseRecorder {
		t.Helper()
		const policy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

		// w.Header() also has what the handler changed after it sent the status.
		if got := w.Result().Header.Get("Content-Security-Policy"); w.Code != status || got != policy {
			t.Fatalf("%s: status %d with policy %q, want %d with %q", name, w.Code, got, status, policy)
		}
		return w
	}
	page := func(name string) string {
		t.Helper()
		return checked(name, browse(t, forge, pull, nil, session), http.StatusOK).Body.String()
	}
	follow := func(target string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.AddCookie(session)
		w := httptest.NewRecorder()
		forge.ServeHTTP(w, r)
		return w
	}

	// wantSent fails unless the forge has sent storage these POSTs to merge or for a ticket.
	wantSent := func(name string, want ...string) {
		t.Helper()
		if !slices.Equal(sent.merges, want) {
			t.Fatalf("%s: the forge sent %q, want %q", name, sent.merges, want)
		}
	}

	form, ok := submittedForm(page("open pull request"), pull+"/merge", "Reserve merge")
	if !ok {
		t.Fatal("open pull request: no form to reserve a merge")
	}
	reserved := checked("reserve", browse(t, forge, pull+"/merge", form, session), http.StatusSeeOther)
	if to := reserved.Result().Header.Get("Location"); to != pull {
		t.Fatalf("reserve: redirect to %q, with a query: %t, want %s", withoutQuery(to), strings.Contains(to, "?"), pull)
	}
	wantSent("reserve")
	alice, account := authn.HumanSubject(h.idp.URL, "alice"), h.binding("alice").GetAccountId()
	op, err := pulls.PendingBrowserMerge(t.Context(), db, h.repo, pr.ID, pulls.Actor{AccountID: account, Subject: alice})
	if err != nil {
		t.Fatal(err)
	}
	query := recoveryGuideSQL(t)
	wantStates := func(name, want string) {
		t.Helper()
		var merge, state string
		if err := db.QueryRowContext(t.Context(), query, h.repo, op.Binding.OperationId).Scan(&merge, &state); err != nil {
			t.Fatal(err)
		}
		if got := merge + " " + state; got != want {
			t.Errorf("%s: the rows are %q, want %q", name, got, want)
		}
	}

	// Recovery asks for a receipt too, and must leave a merge that nobody confirmed alone.
	unmerged := func(name string) {
		t.Helper()
		err := pulls.RecoverMerge(t.Context(), db, storage, credential, op)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != client.CodeReceiptNotFound {
			t.Errorf("%s: recovery: %v, want %s", name, err, client.CodeReceiptNotFound)
		}
		if h.read().Version != before.Version || h.target() != h.main {
			t.Errorf("%s: the manifest changed, with main at %s", name, h.target())
		}
		wantStates(name, "pending merging")
	}
	unmerged("reserve")

	pending := page("pending pull request")
	m := confirmMergeLink.FindStringSubmatch(pending)
	if m == nil || strings.Contains(pending, `action="`+pull+`/merge"`) || strings.Contains(pending, op.Binding.OperationId) {
		t.Fatalf("pending pull request: has the link to confirm: %t, want it, no merge form and no operation ID", m != nil)
	}
	link := html.UnescapeString(m[1])
	if !strings.HasPrefix(link, pull+"/merge/") {
		t.Fatalf("link to %q, want a path on the forge", withoutQuery(link))
	}
	wantSent("pending pull request")

	const ticketRequest = "/-/api/v1/repos/acme/app/review/merge-tickets"
	handoff := checked("link", follow(link), http.StatusSeeOther)
	wantSent("link", ticketRequest)
	header := handoff.Result().Header
	target, ok := strings.CutPrefix(header.Get("Location"), storageOrigin)
	if !ok || !strings.HasPrefix(target, "/-/review/merge?ticket=") || handoff.Body.Len() != 0 ||
		header.Get("Cache-Control") != "no-store" || header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("link: redirect to %q with Cache-Control %q, Referrer-Policy %q and a body of %d bytes, want storage's page with a ticket, no-store, no-referrer and no body",
			withoutQuery(header.Get("Location")), header.Get("Cache-Control"), header.Get("Referrer-Policy"), handoff.Body.Len())
	}
	unmerged("ticket")

	callback := h.followApproval(h.srv.URL+target, h.srv)
	c := replyCookie(callback, mergeCookie)
	if callback.status != http.StatusSeeOther || callback.location != "/-/review/merge/confirm" || c == nil {
		names := make([]string, 0, len(callback.cookies))
		for _, set := range callback.cookies {
			names = append(names, set.Name)
		}
		t.Fatalf("callback: %d to %q with the cookies %q, want 303 to the page with %s", callback.status, withoutQuery(callback.location), names, mergeCookie)
	}
	unmerged("sign-in to storage")

	shown := h.get(h.srv.URL+callback.location, c)
	confirm, ok := submittedForm(shown.body, callback.location, "Merge this version")
	if policy := shown.header.Get("Content-Security-Policy"); shown.status != http.StatusOK || !strings.Contains(policy, "form-action 'self';") || !ok {
		t.Fatalf("storage's page: %d with policy %q and the form to merge: %t, want one to its own origin", shown.status, policy, ok)
	}
	for field, want := range map[string]string{
		"operation_id": op.Binding.OperationId, "forge_client_id": "forge", "request_digest": op.Binding.RequestDigest, "account_id": account,
		"pull_request_id": pr.ID, "version_id": pr.Version.ID, "source_oid": h.dev, "target_oid": h.main, "merge_base": h.main,
	} {
		if got := confirm.Get(field); got != want {
			t.Errorf("storage's page: %s %q, want %q", field, got, want)
		}
	}
	unmerged("storage's page")

	req := newRequest(t, http.MethodPost, h.srv.URL+callback.location, confirm)
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(c)
	merged := send(t, h.srv, req)
	after := h.read()
	if merged.status != http.StatusOK || merged.location != "" || !strings.Contains(merged.body, "<h1>Merge committed</h1>") ||
		!strings.Contains(merged.body, `<a href="`+reviewForge+pull+`">`) || h.target() != h.dev || after.Manifest.GetSeq() != before.Manifest.GetSeq()+1 {
		t.Fatalf("confirm: %d to %q, main at %s and seq %d after %d, want one commit and a link back",
			merged.status, withoutQuery(merged.location), h.target(), after.Manifest.GetSeq(), before.Manifest.GetSeq())
	}
	entries := after.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetPush().GetMerge().GetOperationId() != op.Binding.OperationId || e.GetActor() != alice || e.GetActorAccountId() != account {
		t.Errorf("entry %v, want alice's merge %s", e, op.Binding.OperationId)
	}

	// Storage never calls the forge, so the merge stays pending there until recovery.
	wantStates("confirm", "pending merging")
	if err := pulls.RecoverMerge(t.Context(), db, storage, credential, op); err != nil {
		t.Fatal(err)
	}
	wantStates("recovery", "committed merged")
	if h.read().Version != after.Version {
		t.Error("recovery changed the manifest")
	}
	if done := page("merged pull request"); !strings.Contains(done, `<span class="tag">Merged</span>`) || confirmMergeLink.MatchString(done) || strings.Contains(done, `action="`+pull+`/merge"`) {
		t.Error("merged pull request: want its state and neither the form nor the link")
	}
	if to := checked("old link", follow(link), http.StatusNotFound).Result().Header.Get("Location"); to != "" {
		t.Errorf("old link: redirect to %q, want none", withoutQuery(to))
	}
	wantSent("old link", ticketRequest)
}
