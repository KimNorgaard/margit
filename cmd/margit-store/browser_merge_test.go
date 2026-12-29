package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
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

// mergeTicketRoute is storage's route for the ticket of a merge in acme/app.
const mergeTicketRoute = "/-/api/v1/repos/acme/app/review/merge-tickets"

// mergingForge is registeringForge with the merge form and the link to confirm. change
// edits the configuration last.
func mergingForge(t *testing.T, p *registerPod, db *sql.DB, csrfKey [32]byte, change ...func(*webui.Auth)) (http.Handler, *registerTransport) {
	t.Helper()
	credential := "forge:" + forgeSecret(7)
	merges := func(a *webui.Auth) {
		a.MergePull = func(ctx context.Context, c *client.Client, p webui.MergePost) error {
			return pulls.PostMerge(ctx, db, c, credential, pulls.MergePost(p))
		}
		a.MergeTicket = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
			return pulls.MergeTicket(ctx, db, c, credential, pulls.MergeContinuation(p))
		}
		a.MergeLink = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
			return pulls.MergeLink(ctx, db, c, pulls.MergeContinuation(p))
		}
	}
	return registeringForge(t, p, db, csrfKey, append([]func(*webui.Auth){merges}, change...)...)
}

// followMergeLink requests target as a browser does for a link on the forge's own page.
func followMergeLink(t *testing.T, forge http.Handler, target string, session *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(session)
	w := httptest.NewRecorder()
	forge.ServeHTTP(w, r)
	return w
}

// alice reserves a merge with the form on the forge's page, follows the link there through
// the ticket and storage's sign-in, and presses the button on storage's page. Only that
// button moves main, and only the receipt ends the merge in the forge's database. Neither
// form leaves its origin, which the form-action of both policies needs. No browser enforces
// the policies here. No failure prints a page, a ticket or the value of a cookie.
// See docs/adr/0092-browser-merge.md and docs/adr/0113-browser-merge-handoff.md.
func TestBrowserMergeRoundTrip(t *testing.T) {
	testBrowserMerge(t, false)
}

// While alice has storage's page open, an admin requires a check and one approval on main
// through the Storage API. Her merge of her own pull request then stops until the reporter
// has reported a success for the source commit and bob has approved the version on
// storage's page. carol pushed the commits, so only bob is independent.
// See docs/adr/0092-browser-merge.md and docs/adr/0098-required-status-checks.md.
func TestBrowserMergeRequiredCheck(t *testing.T) {
	testBrowserMerge(t, true)
}

// testBrowserMerge merges a pull request in the browser. With requireCheck, main gets its
// first ref policy after storage has shown the form to merge.
func testBrowserMerge(t *testing.T, requireCheck bool) {
	t.Helper()
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	h.idp.subject = func(string) string { return "alice" }

	// serve can't turn on browser merges yet, so mergeSetup adds the ticket route to one pod
	// and serveMerges the sign-in and the page to another.
	f, cfg := h.mergeSetup(h.b)
	credential := "forge:" + forgeSecret(7)
	api, storage := h.srv, client.New(h.srv.URL, nil, h.srv.Client())
	pr := h.openRegistered(db)
	pull := "/acme/app/pulls/" + pr.ID
	forge, sent := mergingForge(t, h.registerPod, db, [32]byte{2})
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
	follow := func(target string) *httptest.ResponseRecorder { return followMergeLink(t, forge, target, session) }

	// wantSent fails unless the forge has sent storage these POSTs to merge or for a ticket.
	wantSent := func(name string, want ...string) {
		t.Helper()
		if !slices.Equal(sent.merges, want) {
			t.Fatalf("%s: the forge sent %q, want %q", name, sent.merges, want)
		}
	}

	opened := page("open pull request")
	form, ok := submittedForm(opened, pull+"/merge", "Reserve merge")
	if !ok {
		t.Fatal("open pull request: no form to reserve a merge")
	}

	// The page has the link to approve only until the merge is reserved.
	approve := approveLink.FindStringSubmatch(opened)
	if approve == nil {
		t.Fatal("open pull request: no link to approve")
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

	handoff := checked("link", follow(link), http.StatusSeeOther)
	wantSent("link", mergeTicketRoute)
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

	press := func() reply {
		t.Helper()
		req := newRequest(t, http.MethodPost, h.srv.URL+callback.location, confirm)
		req.Header.Set("Origin", "null")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(c)
		return send(t, h.srv, req)
	}
	tickets := []string{mergeTicketRoute}
	if requireCheck {
		admin, _ := accountToken(t, adminAccount, time.Now(), "acme/app:admin")
		put, err := http.NewRequestWithContext(t.Context(), http.MethodPut, api.URL+"/-/api/v1/repos/acme/app/ref-policy", strings.NewReader(
			`{"revision": "", "rules": [{"ref_raw": "cmVmcy9oZWFkcy9tYWlu", "required_approvals": 1, "required_checks": [{"context": "ci/build", "reporter": "serviceaccount:ci"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		put.Header.Set("Authorization", "Bearer "+admin)
		put.Header.Set("Content-Type", "application/json")
		if r := send(t, api, put); r.status != http.StatusOK {
			t.Fatalf("set the ref policy: %d %s", r.status, r.body)
		}
		before = h.read()

		const (
			noCheck    = `"refs/heads/main" requires the check "ci/build", and "serviceaccount:ci" has reported no success for the source commit`
			noApproval = `"refs/heads/main" requires 1 approvals, and 0 count`
		)

		// blocked fails unless reason stops both the form that alice has and a new page.
		blocked := func(name, reason string) {
			t.Helper()
			if r := press(); r.status != http.StatusConflict || !strings.Contains(html.UnescapeString(r.body), reason) {
				t.Errorf("%s: confirm: %d, want 409 because %s", name, r.status, reason)
			}
			r := h.get(h.srv.URL+callback.location, c)
			if r.status != http.StatusOK || strings.Contains(r.body, "<form") || !strings.Contains(html.UnescapeString(r.body), reason) {
				t.Errorf("%s: storage's page: %d with a form: %t, want none because %s", name, r.status, strings.Contains(r.body, "<form"), reason)
			}
			unmerged(name)
		}
		ci, _ := accountToken(t, "serviceaccount:ci", time.Now(), "acme/app:check")
		succeed := func(id, commit string) {
			t.Helper()
			if _, err := storage.WithToken(ci).ReportCheck(t.Context(), "acme", "app", storageapiv1.CheckReport{
				RepositoryId: h.repo, Marker: sessionMarker, Commit: commit, Context: "ci/build", State: storageapiv1.CheckStateSuccess, Id: id, After: new(uint64),
			}); err != nil {
				t.Fatal(err)
			}
			before = h.read()
		}
		blocked("no result", noCheck)
		succeed("01ARYZ6S41TSV4RRFFQ69G5FC1", h.main)
		blocked("success for the target commit", noCheck)
		succeed("01ARYZ6S41TSV4RRFFQ69G5FC2", h.dev)
		blocked("success for the source commit", noApproval)

		// bob signs in to storage from the link and submits the form there.
		target, ok = strings.CutPrefix(html.UnescapeString(approve[1]), storageOrigin+"/")
		if !ok {
			t.Fatalf("link to approve: %q, want %s", withoutQuery(approve[1]), storageOrigin)
		}
		h.idp.subject = func(string) string { return "bob" }
		approval := h.followApproval(api.URL+"/"+target, api)
		h.idp.subject = func(string) string { return "alice" }
		ac, _ := h.confirmed(approval)
		if r := h.submit(api, ac, approvalFields(h.get(api.URL+approval.location, ac))); r.status != http.StatusOK {
			t.Fatalf("approve: %d", r.status)
		}
		bob := h.binding("bob").GetAccountId()
		if got := h.approvals(); pr.Opener.AccountID != account || bob == account || len(got) != 1 || got[0].GetActorAccountId() != bob ||
			got[0].GetApprove().GetPullRequestId() != pr.ID || got[0].GetApprove().GetVersionId() != pr.Version.ID {
			t.Fatalf("approvals %v, want only bob's of version %s, which alice opened", got, pr.Version.ID)
		}
		before = h.read()
		unmerged("approval")

		// alice follows the link again, which gives her a new ticket, sign-in and form.
		target, ok = strings.CutPrefix(checked("link after the approval", follow(link), http.StatusSeeOther).Result().Header.Get("Location"), storageOrigin)
		if !ok {
			t.Fatal("link after the approval: the redirect leaves storage's origin")
		}
		callback = h.followApproval(h.srv.URL+target, h.srv)
		if c = replyCookie(callback, mergeCookie); callback.status != http.StatusSeeOther || c == nil {
			t.Fatalf("callback after the approval: %d with the cookie: %t", callback.status, c != nil)
		}
		shown = h.get(h.srv.URL+callback.location, c)
		if confirm, ok = submittedForm(shown.body, callback.location, "Merge this version"); shown.status != http.StatusOK || !ok {
			t.Fatalf("storage's page after the approval: %d with the form to merge: %t", shown.status, ok)
		}
		unmerged("storage's page after the approval")
		tickets = append(tickets, mergeTicketRoute)
	}

	merged := press()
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
	wantSent("old link", tickets...)
}

// An operator restores the manifest from before alice reserved a merge, so storage has no
// receipt of it. The new pod has a restored- marker, and the new forge pod another CSRF
// key, as docs/recovery.md asks. Storage then refuses the ticket, and the cancellation
// after the deadline, and the pull request stays merging. The test doesn't rehearse the
// provider's confirmation. See docs/adr/0113-browser-merge-handoff.md.
func TestBrowserMergeRestoredWithoutReceipt(t *testing.T) {
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	h.idp.subject = func(string) string { return "alice" }
	h.srv.Close()
	h.mergeSetup(h.b)
	pr := h.openRegistered(db)
	pull := "/acme/app/pulls/" + pr.ID

	backup := h.read()
	o, err := h.st.Get(t.Context(), manifest.Key(h.repo), "")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := io.ReadAll(o.Body)
	_ = o.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	page := func(name string, forge http.Handler, session *http.Cookie) string {
		t.Helper()
		w := browse(t, forge, pull, nil, session)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: page %d, want 200", name, w.Code)
		}
		return w.Body.String()
	}
	link := func(name, body string) string {
		t.Helper()
		m := confirmMergeLink.FindStringSubmatch(body)
		if m == nil || !strings.Contains(body, `<span class="tag">Merging</span>`) {
			t.Fatalf("%s: has the link to confirm: %t, want it on a page that says Merging", name, m != nil)
		}
		return html.UnescapeString(m[1])
	}

	forge, sent := mergingForge(t, h.registerPod, db, [32]byte{2})
	session := signIn(t, forge, forge)
	form, ok := submittedForm(page("open pull request", forge, session), pull+"/merge", "Reserve merge")
	if !ok {
		t.Fatal("open pull request: no form to reserve a merge")
	}
	if w := browse(t, forge, pull+"/merge", form, session); w.Code != http.StatusSeeOther {
		t.Fatalf("reserve: %d, want 303", w.Code)
	}
	op, err := pulls.PendingBrowserMerge(t.Context(), db, h.repo, pr.ID, pulls.Actor{AccountID: h.binding("alice").GetAccountId(), Subject: authn.HumanSubject(h.idp.URL, "alice")})
	if err != nil {
		t.Fatal(err)
	}

	// The backup is of this same manifest, so only the restore can explain a later refusal.
	before := link("pending pull request", page("pending pull request", forge, session))
	if w := followMergeLink(t, forge, before, session); w.Code != http.StatusSeeOther || !slices.Equal(sent.merges, []string{mergeTicketRoute}) {
		t.Fatalf("link before the restore: %d after the requests %q, want 303 with a ticket", w.Code, sent.merges)
	}

	// The restore has to drop this tag.
	if _, err := h.moveTag("refs/tags/after-backup", "", h.main); err != nil {
		t.Fatal(err)
	}
	lost := h.read()
	if lost.Manifest.GetSeq() != backup.Manifest.GetSeq()+1 {
		t.Fatalf("seq %d after the tag, want %d", lost.Manifest.GetSeq(), backup.Manifest.GetSeq()+1)
	}

	h.srv.Close()
	if _, err := h.st.Put(t.Context(), manifest.Key(h.repo), bytes.NewReader(saved), int64(len(saved)), objectstore.IfMatch(lost.Version)); err != nil {
		t.Fatal(err)
	}
	h.mergeSetup(h.b, func(c *storageapi.Config) {
		c.WAL = wal.NewWriter(h.st, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{h.repo: "restored-01JF000000000000000000000N"})
	})
	forge, sent = mergingForge(t, h.registerPod, db, [32]byte{3})
	session = signIn(t, forge, forge)

	query := recoveryGuideSQL(t)
	unchanged := func(name string) {
		t.Helper()
		var merge, state string
		if err := db.QueryRowContext(t.Context(), query, h.repo, op.Binding.OperationId).Scan(&merge, &state); err != nil {
			t.Fatal(err)
		}
		if merge != "pending" || state != "merging" {
			t.Errorf("%s: the rows are %s %s, want pending merging", name, merge, state)
		}
		if h.read().Version != backup.Version || h.target() != h.main {
			t.Errorf("%s: the manifest isn't the restored one, with main at %s", name, h.target())
		}
	}

	// wantRefused fails unless the forge sent storage only these POSTs since the restore, and
	// storage refused all of them, the last because review is unavailable.
	wantRefused := func(name string, posts ...string) {
		t.Helper()
		if !slices.Equal(sent.merges, posts) || len(sent.refused) != len(posts) {
			t.Fatalf("%s: the forge sent %q with %d refusals, want %q, all refused", name, sent.merges, len(sent.refused), posts)
		}
		if got := sent.refused[len(posts)-1]; !strings.Contains(got, `"merge_refused"`) || !strings.Contains(got, "review is unavailable in this repository") {
			t.Errorf("%s: storage answered %s, want merge_refused because review is unavailable", name, got)
		}
	}
	unchanged("restore")

	after := link("restored pull request", page("restored pull request", forge, session))
	if w := followMergeLink(t, forge, after, session); w.Code != http.StatusConflict || w.Header().Get("Location") != "" {
		t.Errorf("link after the restore: %d with a redirect: %t, want 409 without one", w.Code, w.Header().Get("Location") != "")
	}
	wantRefused("ticket", mergeTicketRoute)
	unchanged("ticket")

	storage := client.New(h.srv.URL, nil, &http.Client{Transport: sent})
	recoverMerge := func(name, code string) {
		t.Helper()
		err := pulls.RecoverMerge(t.Context(), db, storage, "forge:"+forgeSecret(7), op)
		if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != code {
			t.Errorf("%s: recovery: %v, want %s", name, err, code)
		}
	}
	recoverMerge("before the deadline", client.CodeReceiptNotFound)
	wantRefused("before the deadline", mergeTicketRoute)

	if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	recoverMerge("after the deadline", client.CodeMergeRefused)
	wantRefused("after the deadline", mergeTicketRoute, "/-/api/v1/repos/acme/app/review/merge-cancellations")
	unchanged("after the deadline")
	if body := page("after the deadline", forge, session); !strings.Contains(body, `<span class="tag">Merging</span>`) || confirmMergeLink.MatchString(body) || strings.Contains(body, `action="`+pull+`/merge"`) {
		t.Error("after the deadline: want a page that says Merging, with neither the form nor the link")
	}
}
