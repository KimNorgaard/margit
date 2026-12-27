package reviewpage_test

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
)

// mergeData returns a confirmation and the data of a merge page with a form. edit, if
// set, changes the binding before the forge computes its digest.
func mergeData(edit func(*margitv1.MergeBinding)) (*margitv1.MergeConfirmation, decide.MergePage) {
	b := &margitv1.MergeBinding{
		OperationId: opID, Marker: marker, ForgeClientId: forgeClient,
		RepoId: repoID, PullRequestId: pullID, VersionId: versionID,
		SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"),
		SourceOid: sourceOID, TargetOid: targetOID, MergeBase: mergeBase,
		ActorAccountId: accountID, ActorSubject: subject,
	}
	if edit != nil {
		edit(b)
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return &margitv1.MergeConfirmation{
		MergeTicket: &margitv1.MergeTicket{
			Org: "acme", Repo: "web.app", RepoId: repoID, PullRequestId: pullID, VersionId: versionID,
			OperationId: opID, ForgeClientId: forgeClient, RequestDigest: b.GetRequestDigest(),
		},
		Subject: subject, TokenId: tokenID, FormToken: formToken,
	}, decide.MergePage{
		By:      wal.Actor{Subject: subject, TokenID: tokenID, AccountID: accountID},
		Binding: b,
		Patch:   &decide.ApprovalPatch{Text: "+hello\n"},
	}
}

func renderMerge(t *testing.T, mc *margitv1.MergeConfirmation, p decide.MergePage) (http.Header, string) {
	t.Helper()
	w := httptest.NewRecorder()
	if err := reviewpage.WriteMerge(w, forgeURL, mc, p); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status %d", w.Code)
	}
	return w.Header(), w.Body.String()
}

// mergeNote has a condition, because a page without a form shows it too.
const mergeNote = "with this account. If you confirm the merge, it will be in this account&#39;s name and move the target branch to the source commit.</p>"

// The page shows who merges what, can't be taken for the approval page, and its form
// repeats every value that the merge binds but the subject.
func TestWriteMerge(t *testing.T) {
	mc, p := mergeData(func(b *margitv1.MergeBinding) {
		b.SourceRef, b.TargetRef = []byte("refs/heads/caf\xe9"), []byte("refs/heads/<b>\u202e")
	})
	p.Patch = &decide.ApprovalPatch{Text: "+</pre><script>\u200b\n", HasBidi: true, Binary: []decide.BinaryFile{{Path: "<img>.bin"}}}
	header, body := renderMerge(t, mc, p)
	for _, want := range []string{
		"<title>Merge a pull request version - margit</title>", "<h1>Merge a pull request version</h1>",
		mergeNote, `<button type="submit">Merge this version</button>`,
		"<code>" + accountID + "</code>", "<code>" + subject + "</code>", "<code>acme/web.app</code>",
		"<code>" + repoID + "</code>", "<code>" + pullID + "</code>", "<code>" + versionID + "</code>",
		"<code>" + sourceOID + "</code>", "<code>" + targetOID + "</code>", "<code>" + mergeBase + "</code>",
		`<code>refs/heads/caf<mark>\xe9</mark></code>`, `<code>refs/heads/&lt;b&gt;<mark>\u202e</mark></code>`,
		`<span>&#43;&lt;/pre&gt;&lt;script&gt;<mark>\u200b</mark>`, "<code>&lt;img&gt;.bin</code>", "bidirectional control characters",
		`<a href="https://forge.example/acme/web.app/pulls/` + pullID + `">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if strings.Contains(strings.ToLower(body), "approv") {
		t.Errorf("the page speaks of an approval\n%s", body)
	}
	if !strings.Contains(body, `<form action="/-/review/merge/confirm" method="post"`) || strings.Count(body, "<form") != 1 {
		t.Errorf("want one form for the merge\n%s", body)
	}

	got := map[string]string{}
	for _, m := range input.FindAllStringSubmatch(body, -1) {
		got[m[1]] = html.UnescapeString(m[2])
	}
	want := map[string]string{
		"form_token": formToken, "operation_id": opID, "account_id": accountID, "marker": marker,
		"forge_client_id": forgeClient, "request_digest": hex.EncodeToString(p.Binding.GetRequestDigest()),
		"repository_id": repoID, "pull_request_id": pullID, "version_id": versionID,
		"source_ref_raw": base64.StdEncoding.EncodeToString(p.Binding.GetSourceRef()),
		"target_ref_raw": base64.StdEncoding.EncodeToString(p.Binding.GetTargetRef()),
		"source_oid":     sourceOID, "target_oid": targetOID, "merge_base": mergeBase,
	}
	if !maps.Equal(got, want) || strings.Count(body, "<input") != len(want) {
		t.Errorf("fields %v, want %v", got, want)
	}

	rc, a := data()
	if approval, _ := render(t, rc, a); !maps.EqualFunc(header, approval, func(x, y []string) bool { return strings.Join(x, "\n") == strings.Join(y, "\n") }) {
		t.Errorf("headers %v, want those of the approval page %v", header, approval)
	}
}

// A page with a refusal shows the version and the reason, and has no form.
func TestWriteMergeRefused(t *testing.T) {
	patch := &decide.ApprovalPatch{Text: "+hello\n"}
	for name, tc := range map[string]struct {
		refusal error
		patch   *decide.ApprovalPatch
		want    string
		wantAPI bool
	}{
		"other merge": {refusal: decide.ErrOtherMerge, patch: patch, want: "the merge was requested for another account or with other values"},
		"ended":       {refusal: decide.ErrMergeEnded, want: "this merge has already ended"},
		"reused":      {refusal: wal.ErrOperationReused, patch: patch, want: "the operation ID was used for another merge"},
		"stale":       {refusal: fmt.Errorf("%w: the version is stale", reviewindex.ErrMergeRefused), patch: patch, want: "merge refused: the version is stale"},
		"policy": {
			refusal: fmt.Errorf("decide: %w: the ref policy refuses the merge, because %q requires 1 approvals", admission.ErrDenied, "refs/heads/<b>"),
			patch:   patch, want: "denied: the ref policy refuses the merge, because &#34;refs/heads/&lt;b&gt;&#34; requires 1 approvals",
		},
		"patch too large": {refusal: fmt.Errorf("%w: it is larger than 1 MiB", decide.ErrPatchNotShown), want: "this page can&#39;t show the patch: it is larger than 1 MiB", wantAPI: true},
		"patch not UTF-8": {refusal: fmt.Errorf("%w: it isn't valid UTF-8", decide.ErrPatchNotShown), want: "this page can&#39;t show the patch: it isn&#39;t valid UTF-8", wantAPI: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			mc, p := mergeData(nil)
			if errors.Is(tc.refusal, decide.ErrOtherMerge) {
				// The registered commit isn't the one that the forge named.
				p.Binding.SourceOid = mergeBase
			}
			p.Refusal, p.Patch = tc.refusal, tc.patch
			_, body := renderMerge(t, mc, p)
			if !strings.Contains(body, "<strong>You can't merge this version on this page.</strong> Reason: "+tc.want+".</p>") {
				t.Errorf("no reason %q in\n%s", tc.want, body)
			}
			for _, s := range []string{"<form", "<input", "<button", formToken} {
				if strings.Contains(body, s) {
					t.Errorf("%q in\n%s", s, body)
				}
			}
			if !strings.Contains(body, p.Binding.GetSourceOid()) || strings.Contains(body, "<h2>Patch") != (tc.patch != nil) {
				t.Errorf("want the version, and the patch only if there is one\n%s", body)
			}
			if !strings.Contains(body, mergeNote) || strings.Contains(body, "will be in its name") {
				t.Errorf("want the merge in the account's name only if the person confirms it\n%s", body)
			}

			// The pull request is reserved until this merge ends, and a forge may not serve the route.
			const instead = "<p>Read the patch with git. Once this merge has ended, you can merge the version through the Forge API if your forge offers that.</p>"
			if strings.Contains(body, instead) != tc.wantAPI || strings.Contains(body, "Forge API") != tc.wantAPI {
				t.Errorf("points to the API, want %t\n%s", tc.wantAPI, body)
			}
		})
	}
}

// Data that can't make a correct page makes none, also with a refusal if it belongs to
// another confirmation.
func TestWriteMergeFails(t *testing.T) {
	type change func(*margitv1.MergeConfirmation, *decide.MergePage)
	const other = "01JGXXX0000000000000000000"
	fails := func(t *testing.T, change change, refusal error) {
		t.Helper()
		mc, p := mergeData(nil)
		p.Refusal = refusal
		change(mc, &p)
		w := httptest.NewRecorder()
		if err := reviewpage.WriteMerge(w, forgeURL, mc, p); err == nil || w.Body.Len() != 0 || len(w.Header()) != 0 {
			t.Errorf("%v with headers %v and\n%s\nwant only an error", err, w.Header(), w.Body)
		}
	}
	for name, change := range map[string]change{
		"no data":            func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { *p = decide.MergePage{} },
		"no ticket":          func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket = nil },
		"other repository":   func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket.RepoId = other },
		"other pull request": func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket.PullRequestId = other },
		"other version":      func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket.VersionId = other },
		"other operation":    func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket.OperationId = other },
		"other forge client": func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.MergeTicket.ForgeClientId = "other" },
		"other digest": func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) {
			mc.MergeTicket.RequestDigest = make([]byte, 48)
		},
		"other subject": func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.Subject = "oidc-x:eve" },
		"other token":   func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.TokenId = other },
		"other account": func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.By.AccountID = other },
		"other actor":   func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.ActorSubject = "oidc-x:eve" },
		"no form token": func(mc *margitv1.MergeConfirmation, _ *decide.MergePage) { mc.FormToken = "" },
		"no merge base": func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.MergeBase = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fails(t, change, nil)
			fails(t, change, decide.ErrMergeEnded)
		})
	}

	// The digest is that of the ticket, but not that of the values. Only ErrOtherMerge
	// explains that, and TestWriteMergeRefused has it.
	for name, change := range map[string]change{
		"another source ref":    func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.SourceRef = []byte("refs/heads/x") },
		"another target ref":    func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.TargetRef = []byte("refs/heads/x") },
		"another source commit": func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.SourceOid = mergeBase },
		"another target commit": func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.TargetOid = mergeBase },
		"another merge base":    func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.MergeBase = targetOID },
		"another marker":        func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Binding.Marker = "initial-" + other },
		"missing patch":         func(_ *margitv1.MergeConfirmation, p *decide.MergePage) { p.Patch = nil },
	} {
		t.Run("form with "+name, func(t *testing.T) {
			t.Parallel()
			fails(t, change, nil)
		})
	}
	t.Run("fails while rendered", func(t *testing.T) {
		t.Parallel()
		fails(t, func(*margitv1.MergeConfirmation, *decide.MergePage) {}, failingRefusal{errors.New("")})
	})
}
