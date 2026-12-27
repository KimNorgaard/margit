package reviewpage_test

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	forgeURL  = "https://forge.example"
	repoID    = "01JGREP0000000000000000000"
	pullID    = "01JGPVV0000000000000000000"
	versionID = "01JGVER0000000000000000000"
	opID      = "01JGPP00000000000000000000"
	accountID = "01JGACC0000000000000000000"
	tokenID   = "01JGTKN0000000000000000000"
	marker    = "initial-01JGMRK0000000000000000000"
	subject   = "oidc-0123456789abcdef0123456789abcdef:bob"
	formToken = "form-token"
)

var (
	sourceOID = strings.Repeat("a", 40)
	targetOID = strings.Repeat("b", 40)
	mergeBase = strings.Repeat("c", 40)
)

// data returns a confirmation and the data of a page with a form.
func data() (*margitv1.ReviewConfirmation, decide.ApprovalPage) {
	rc := &margitv1.ReviewConfirmation{
		Org: "acme", Repo: "web.app", RepoId: repoID, PullRequestId: pullID, VersionId: versionID,
		OperationId: opID, LatestWithdrawalSeq: 7, Subject: subject, TokenId: tokenID, FormToken: formToken,
	}
	return rc, decide.ApprovalPage{
		Reviewer: wal.Actor{Subject: subject, TokenID: tokenID, AccountID: accountID},
		Marker:   marker,
		Approval: &margitv1.Approve{
			PullRequestId: pullID, VersionId: versionID, SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"),
			SourceOid: sourceOID, TargetOid: targetOID, MergeBase: mergeBase, LatestWithdrawalSeq: 7,
		},
		Patch: &decide.ApprovalPatch{Text: "+hello\n"},
	}
}

func render(t *testing.T, rc *margitv1.ReviewConfirmation, p decide.ApprovalPage) (http.Header, string) {
	t.Helper()
	w := httptest.NewRecorder()
	if err := reviewpage.Write(w, forgeURL, rc, p); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK {
		t.Errorf("status %d", w.Code)
	}
	return w.Header(), w.Body.String()
}

var input = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)

// The page shows who approves what, and the form repeats every value that the approval
// binds.
func TestWrite(t *testing.T) {
	rc, p := data()

	// Git allows both, and a form can't send the first.
	p.Approval.SourceRef = []byte("refs/heads/caf\xe9")
	p.Approval.TargetRef = []byte("refs/heads/<b>\u202e")
	header, body := render(t, rc, p)
	for _, want := range []string{
		accountID, subject, "acme/web.app", repoID, pullID, versionID, sourceOID, targetOID, mergeBase,
		`refs/heads/caf<mark>\xe9</mark>`, `refs/heads/&lt;b&gt;<mark>\u202e</mark>`,
	} {
		if !strings.Contains(body, "<code>"+want+"</code>") {
			t.Errorf("the page doesn't show %q\n%s", want, body)
		}
	}
	if !strings.Contains(body, `<form action="/-/review/confirm" method="post"`) || strings.Count(body, "<form") != 1 {
		t.Errorf("want one form\n%s", body)
	}
	if want := `<a href="https://forge.example/acme/web.app/pulls/` + pullID + `">`; strings.Count(body, "href=") != 1 || !strings.Contains(body, want) {
		t.Errorf("want only the link %s\n%s", want, body)
	}

	got := map[string]string{}
	for _, m := range input.FindAllStringSubmatch(body, -1) {
		got[m[1]] = html.UnescapeString(m[2])
	}
	want := map[string]string{
		"form_token": formToken, "operation_id": opID, "account_id": accountID, "marker": marker,
		"repository_id": repoID, "pull_request_id": pullID, "version_id": versionID,
		"source_ref_raw": base64.StdEncoding.EncodeToString(p.Approval.GetSourceRef()),
		"target_ref_raw": base64.StdEncoding.EncodeToString(p.Approval.GetTargetRef()),
		"source_oid":     sourceOID, "target_oid": targetOID, "merge_base": mergeBase, "latest_withdrawal_seq": "7",
	}
	if !maps.Equal(got, want) || strings.Count(body, "<input") != len(want) {
		t.Errorf("fields %v, want %v", got, want)
	}

	_, rest, _ := strings.Cut(body, "<style>")
	style, _, _ := strings.Cut(rest, "</style>")
	sum := sha256.Sum256([]byte(style))
	for k, v := range map[string]string{
		"Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY",
		"Content-Security-Policy": "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'",
	} {
		if header.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, header.Get(k), v)
		}
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "src=") {
		t.Errorf("a script or an external asset\n%s", body)
	}
}

// Nothing in the repository or the subject becomes markup or disappears.
func TestWriteHostileText(t *testing.T) {
	rc, p := data()
	rc.Subject = "oidc-x:</code>\r\n\u2066"
	p.Reviewer.Subject = rc.GetSubject()
	p.Patch = &decide.ApprovalPatch{
		Text:    "+</pre><script>alert(1)</script>\r\n+a\x00\x1b[8m\u200b\tb\u0085\u2028 \\r \ufffd\n+last\r",
		HasBidi: true,
		Binary:  []decide.BinaryFile{{Path: "<img>.bin"}, {Path: `"evil\u202e.bin"`, OldPath: "old  name.bin"}},
	}
	_, body := render(t, rc, p)
	for _, want := range []string{
		`<code>oidc-x:&lt;/code&gt;<mark>\r\n\u2066</mark></code>`,
		"<pre>\n<span>&#43;&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;<mark>\\r</mark>\n</span>" +
			"<span>&#43;a<mark>\\x00\\x1b</mark>[8m<mark>\\u200b\\t</mark>b<mark>\\u0085\\u2028</mark> \\r \ufffd\n</span><span>&#43;last<mark>\\r</mark></span></pre>",
		"<code>&lt;img&gt;.bin</code>",
		`<code>&#34;evil\u202e.bin&#34;</code>, renamed from <code>old  name.bin</code>`,
		"This patch has bidirectional control characters",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
	if i := strings.IndexAny(body, "\r\x00\x1b\u200b\u0085\u2028\u202e\u2066"); i >= 0 {
		t.Errorf("raw control character at %d", i)
	}
}

// Refs that differ never look the same, also if a browser hides a character or shows
// right-to-left letters in another order.
func TestWriteNames(t *testing.T) {
	for ref, want := range map[string]string{
		"refs/heads/main":       `refs/heads/main`,
		"refs/heads/main\ufe0f": `refs/heads/main<mark>\ufe0f</mark>`,
		"refs/heads/main\u3164": `refs/heads/main<mark>\u3164</mark>`,
		"refs/heads/\u05d0/1":   `refs/heads/<mark>\u05d0</mark>/1`,
		"refs/heads/1/\u05d0":   `refs/heads/1/<mark>\u05d0</mark>`,
		"refs/heads/\u00e9":     `refs/heads/<mark>\u00e9</mark>`,
		"refs/heads/e\u0301":    `refs/heads/e<mark>\u0301</mark>`,
		"refs/heads/\ufffd":     `refs/heads/<mark>\ufffd</mark>`,
		"refs/heads/\xff":       `refs/heads/<mark>\xff</mark>`,
		"refs/heads/\U000e0100": `refs/heads/<mark>\U000e0100</mark>`,
		`refs/heads/main\ufe0f`: `refs/heads/main<mark>\\</mark>ufe0f`,
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			rc, p := data()
			rc.Subject = "oidc-x:" + ref
			p.Reviewer.Subject = rc.GetSubject()
			p.Approval.SourceRef, p.Approval.TargetRef = []byte(ref), []byte(ref)
			_, body := render(t, rc, p)
			if strings.Count(body, "<td><code>"+want+"</code></td>") != 2 || !strings.Contains(body, "<code>oidc-x:"+want+"</code>") {
				t.Errorf("want both refs and the subject with %s\n%s", want, body)
			}
			if raw := base64.StdEncoding.EncodeToString([]byte(ref)); strings.Count(body, `value="`+html.EscapeString(raw)+`"`) != 2 {
				t.Errorf("want the bytes of both refs in the form\n%s", body)
			}
		})
	}
}

// Each line of the patch is a numbered row, and other text in it stays readable.
func TestWritePatchLines(t *testing.T) {
	rc, p := data()
	p.Patch = &decide.ApprovalPatch{Text: "+a" + strings.Repeat(" ", 200) + "- name: deploy\n\n+b\u2028- c\r- d\n" +
		"+bl\u00e5 \u05d0 C:\\x\ufe0f\u3164\u2800\U000e0100\n\\ No newline at end of file\n"}
	_, body := render(t, rc, p)
	want := "<pre>\n<span>&#43;a" + strings.Repeat(" ", 200) + "- name: deploy\n</span><span>\n</span>" +
		"<span>&#43;b<mark>\\u2028</mark>- c<mark>\\r</mark>- d\n</span>" +
		"<span>&#43;bl\u00e5 \u05d0 C:\\x<mark>\\ufe0f\\u3164\\u2800\\U000e0100</mark>\n</span>" +
		"<span>\\ No newline at end of file\n</span></pre>"
	if !strings.Contains(body, want) {
		t.Errorf("no %q in\n%s", want, body)
	}
	for _, rule := range []string{"pre span{display:block;", "counter-increment:line}", "pre span::before{content:counter(line);"} {
		if !strings.Contains(body, rule) {
			t.Errorf("no rule %q in\n%s", rule, body)
		}
	}
}

// White space that can change what a file does is visible, and the text of a file can't
// pass for it. The first column of a line belongs to Git.
func TestWritePatchSpace(t *testing.T) {
	for text, want := range map[string]string{
		"+a \\\n":      `<span>&#43;a \` + "\n</span>",
		"+a \\  \n":    `<span>&#43;a \<mark>\x20\x20</mark>` + "\n</span>",
		"+a\\x20\\t\n": `<span>&#43;a\x20\t` + "\n</span>",
		"+\t\tmake\n":  `<span>&#43;<mark>\t\t</mark>make` + "\n</span>",
		"+        a\n": "<span>&#43;        a\n</span>",
		"+a \t \n":     `<span>&#43;a <mark>\t</mark><mark>\x20</mark>` + "\n</span>",
		"+a \r\n":      `<span>&#43;a <mark>\r</mark>` + "\n</span>",
		"+ \n":         `<span>&#43;<mark>\x20</mark>` + "\n</span>",
		" \n":          "<span> \n</span>",
		"  \n":         `<span> <mark>\x20</mark>` + "\n</span>",
		"\n":           "<span>\n</span>",
		"rename to a ": `<span>rename to a<mark>\x20</mark></span>`,
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			rc, p := data()
			p.Patch = &decide.ApprovalPatch{Text: text}
			if _, body := render(t, rc, p); !strings.Contains(body, "<pre>\n"+want+"</pre>") {
				t.Errorf("no %q in\n%s", want, body)
			}
			if p.Patch.Text != text {
				t.Errorf("the patch changed to %q", p.Patch.Text)
			}
		})
	}
}

// A page with a refusal gives the reason and has no form.
func TestWriteRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal   error
		patch     *decide.ApprovalPatch
		wantPatch string
		wantAPI   bool
	}{
		"refused":       {refusal: fmt.Errorf("%w: the version is stale", reviewindex.ErrApprovalRefused), patch: &decide.ApprovalPatch{Text: "+hello\n"}, wantPatch: "&#43;hello"},
		"moved":         {refusal: fmt.Errorf("%w: a branch has moved", reviewindex.ErrApprovalRefused)},
		"approved":      {refusal: decide.ErrAlreadyApproved, patch: &decide.ApprovalPatch{}, wantPatch: "changes no files"},
		"patch unknown": {refusal: fmt.Errorf("%w: it is larger than 1 MiB", decide.ErrPatchNotShown), wantAPI: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rc, p := data()
			p.Refusal, p.Patch = tc.refusal, tc.patch
			_, body := render(t, rc, p)
			if !strings.Contains(body, "Reason: "+html.EscapeString(tc.refusal.Error())) {
				t.Errorf("no reason in\n%s", body)
			}
			if strings.Contains(body, "<form") || strings.Contains(body, "<input") || strings.Contains(body, "<button") || strings.Contains(body, formToken) {
				t.Errorf("a form in\n%s", body)
			}
			if !strings.Contains(body, sourceOID) || !strings.Contains(body, tc.wantPatch) || strings.Contains(body, "<h2>Patch") != (tc.patch != nil) {
				t.Errorf("want the version and the patch %q in\n%s", tc.wantPatch, body)
			}
			if strings.Contains(body, "Storage API") != tc.wantAPI {
				t.Errorf("points to the API, want %t\n%s", tc.wantAPI, body)
			}
		})
	}
}

// A version that changes no file can be approved.
func TestWriteEmptyPatch(t *testing.T) {
	rc, p := data()
	p.Patch = &decide.ApprovalPatch{}
	if _, body := render(t, rc, p); !strings.Contains(body, "changes no files") || !strings.Contains(body, "<form") {
		t.Errorf("want a form without a patch\n%s", body)
	}
}

type failingRefusal struct{ error }

func (failingRefusal) Error() string { panic("no message") }

// Data that can't make a correct page makes none.
func TestWriteFails(t *testing.T) {
	for name, change := range map[string]func(*margitv1.ReviewConfirmation, *decide.ApprovalPage){
		"no data":            func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { *p = decide.ApprovalPage{} },
		"no patch":           func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { p.Patch = nil },
		"other pull request": func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.PullRequestId = versionID },
		"other version":      func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.VersionId = pullID },
		"other withdrawal":   func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.LatestWithdrawalSeq = 0 },
		"other subject":      func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.Subject = "oidc-x:eve" },
		"other token":        func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.TokenId = opID },
		"no form token":      func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.FormToken = "" },
		"no operation":       func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.OperationId = "" },
		"no repository":      func(rc *margitv1.ReviewConfirmation, _ *decide.ApprovalPage) { rc.RepoId = "" },
		"no account":         func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { p.Reviewer.AccountID = "" },
		"no marker":          func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { p.Marker = "" },
		"no ref":             func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { p.Approval.TargetRef = nil },
		"no merge base":      func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) { p.Approval.MergeBase = "" },
		"fails while rendered": func(_ *margitv1.ReviewConfirmation, p *decide.ApprovalPage) {
			p.Refusal = failingRefusal{errors.New("")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rc, p := data()
			change(rc, &p)
			w := httptest.NewRecorder()
			if err := reviewpage.Write(w, forgeURL, rc, p); err == nil || w.Body.Len() != 0 || len(w.Header()) != 0 {
				t.Errorf("%v with headers %v and\n%s\nwant only an error", err, w.Header(), w.Body)
			}
		})
	}
}
