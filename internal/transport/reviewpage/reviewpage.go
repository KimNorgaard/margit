// Package reviewpage renders the pages on which a person confirms an approval or a merge
// in the browser. See docs/adr/0091-browser-approval.md and docs/adr/0092-browser-merge.md.
package reviewpage

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// style keeps runs of spaces and wraps long lines, so a name or a line of the patch
// can't hide anything. Each line of the patch has a number, so the rest of a wrapped line
// can't pass for a line of its own. The security policy names the style's hash, so
// html/template must have nothing to change in it, such as a comment.
//
// The colors and sizes are those of internal/transport/webui/assets/style.css, which this
// page can't load from the forge.
const style = `:root{color-scheme:light dark;--bg:light-dark(#fff,#0f1829);--soft:light-dark(#f6f8fc,#152544);` +
	`--line:light-dark(#dce2ec,#2a3a58);--text:light-dark(#152544,#eef2f8);--muted:light-dark(#56627a,#a3b0c8);` +
	`--link:light-dark(#1f4f9c,#9cc0ff);--error:light-dark(#a32232,#ffa3ad)}` +
	`*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--text);font:14px/20px system-ui,sans-serif}` +
	`header{display:flex;align-items:center;gap:8px;min-height:48px;padding:0 24px;border-bottom:1px solid var(--line);background:var(--soft)}` +
	`.tag{padding:0 8px;font-size:12px;line-height:18px;font-weight:500;color:var(--muted);border:1px solid var(--line);border-radius:10px}` +
	`main{padding:16px 24px 48px}main>p{max-width:80ch}p{margin:12px 0}.error{color:var(--error)}` +
	`h1{margin:0;font-size:20px;line-height:28px;font-weight:600}h2{margin:0;padding:12px 0 0;font-size:16px;line-height:24px;font-weight:600}` +
	`a{color:var(--link);text-decoration:none}a:hover{text-decoration:underline}:focus-visible{outline:2px solid var(--link);outline-offset:2px;border-radius:3px}` +
	`table{width:100%;margin:12px 0;padding:8px 12px;border:1px solid var(--line);border-radius:6px;background:var(--soft)}` +
	`th{padding:0 16px 0 0;text-align:left;vertical-align:top;font-weight:400;color:var(--muted);white-space:nowrap}td{width:100%;padding:0}` +
	`code,pre{font:12px/20px ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;white-space:pre-wrap;overflow-wrap:anywhere}` +
	`pre{margin:12px 0;padding:8px 12px;border:1px solid var(--line);border-radius:6px;counter-reset:line}` +
	`pre span{display:block;position:relative;padding-left:8ch;counter-increment:line}` +
	`pre span::before{content:counter(line);position:absolute;left:0;color:var(--muted)}` +
	`button{min-height:32px;padding:0 12px;font:inherit;font-weight:500;color:var(--bg);background:var(--text);border:1px solid var(--text);border-radius:5px;cursor:pointer}` +
	`button:hover{opacity:.85}@media(max-width:600px){header,main{padding-inline:16px}}`

//go:embed page.html
var pageHTML string

var (
	page = template.Must(template.Must(template.New("page").Funcs(template.FuncMap{
		"escape":      func(s string) iter.Seq2[string, string] { return escape(s, plainInName) },
		"escapePatch": escapeLine,
		"lines":       strings.Lines,
		"reason":      reason,
	}).Parse(pageHTML)).New("style").Parse(style)).Lookup("page")

	policy = func() string {
		sum := sha256.Sum256([]byte(style))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	}()
)

// field is a hidden input of the form.
type field struct{ Name, Value string }

// action is what the form of a page does, in the words of the page.
type action struct {
	Title, Note, Verb, Button string

	// Instead says what to do if the page can't show the patch.
	Instead string

	// Path is where the form goes.
	Path string
}

var (
	approveAction = action{
		Title:   "Approve a pull request version",
		Note:    "The approval will be in its name.",
		Verb:    "approve",
		Button:  "Approve this version",
		Instead: "Read the patch with git, and approve the version through the Storage API.",
		Path:    "/-/review/confirm",
	}
	mergeAction = action{
		Title:   "Merge a pull request version",
		Note:    "If you confirm the merge, it will be in this account's name and move the target branch to the source commit.",
		Verb:    "merge",
		Button:  "Merge this version",
		Instead: "Read the patch with git. Once this merge has ended, you can merge the version through the Forge API if your forge offers that.",
		Path:    "/-/review/merge/confirm",
	}
)

// view is the data of page.html.
type view struct {
	action

	AccountID, Subject              string
	Org, Repo, RepoID               string
	PullRequestID, VersionID        string
	SourceRef, TargetRef            string
	SourceOID, TargetOID, MergeBase string

	Patch   *decide.ApprovalPatch
	Refusal error
	PullURL string

	// Only the form holds these. Fields has those that the other page's form lacks, and
	// render adds the rest.
	FormToken, OperationID, Marker string
	Fields                         []field
}

// UseAPI reports whether the page has to say what to do without the patch.
func (v view) UseAPI() bool { return errors.Is(v.Refusal, decide.ErrPatchNotShown) }

// Write replies with the page for p, which decide.Decider.ApprovalPage returned for the
// confirmation rc. forgeURL is the forge's origin without a trailing slash, and the link
// back leads there.
//
// The page has a form only if p has no Refusal. An error means that p doesn't belong to
// rc or can't be shown whole, and that nothing has been written to w.
func Write(w http.ResponseWriter, forgeURL string, rc *margitv1.ReviewConfirmation, p decide.ApprovalPage) error {
	a := p.Approval
	if a.GetPullRequestId() != rc.GetPullRequestId() || a.GetVersionId() != rc.GetVersionId() ||
		a.GetLatestWithdrawalSeq() != rc.GetLatestWithdrawalSeq() ||
		p.Reviewer.Subject != rc.GetSubject() || p.Reviewer.TokenID != rc.GetTokenId() {
		return errors.New("reviewpage: the data and the confirmation differ")
	}
	return render(w, view{
		action:    approveAction,
		AccountID: p.Reviewer.AccountID, Subject: p.Reviewer.Subject,
		Org: rc.GetOrg(), Repo: rc.GetRepo(), RepoID: rc.GetRepoId(),
		PullRequestID: a.GetPullRequestId(), VersionID: a.GetVersionId(),
		SourceRef: string(a.GetSourceRef()), TargetRef: string(a.GetTargetRef()),
		SourceOID: a.GetSourceOid(), TargetOID: a.GetTargetOid(), MergeBase: a.GetMergeBase(),
		Patch: p.Patch, Refusal: p.Refusal,
		FormToken: rc.GetFormToken(), OperationID: rc.GetOperationId(), Marker: p.Marker,
		Fields: []field{
			{"latest_withdrawal_seq", strconv.FormatUint(a.GetLatestWithdrawalSeq(), 10)},
		},
		PullURL: pullURL(forgeURL, rc.GetOrg(), rc.GetRepo(), rc.GetPullRequestId()),
	})
}

// WriteMerge is Write for the merge that mc confirms, with the page that
// decide.Merger.MergePage returned for it. It has a form only if p has no Refusal and the
// digest in the ticket is that of the values on the page.
func WriteMerge(w http.ResponseWriter, forgeURL string, mc *margitv1.MergeConfirmation, p decide.MergePage) error {
	b, t := p.Binding, mc.GetMergeTicket()
	if b.GetRepoId() != t.GetRepoId() || b.GetPullRequestId() != t.GetPullRequestId() || b.GetVersionId() != t.GetVersionId() ||
		b.GetOperationId() != t.GetOperationId() || b.GetForgeClientId() != t.GetForgeClientId() ||
		!bytes.Equal(b.GetRequestDigest(), t.GetRequestDigest()) ||
		b.GetActorAccountId() != p.By.AccountID || b.GetActorSubject() != p.By.Subject ||
		p.By.Subject != mc.GetSubject() || p.By.TokenID != mc.GetTokenId() {
		return errors.New("reviewpage: the data and the merge confirmation differ")
	}
	if p.Refusal == nil {
		if err := decide.CheckBinding(b, t.GetForgeClientId(), t.GetRepoId()); err != nil {
			return fmt.Errorf("reviewpage: %w", err)
		}
	}
	return render(w, view{
		action:    mergeAction,
		AccountID: p.By.AccountID, Subject: p.By.Subject,
		Org: t.GetOrg(), Repo: t.GetRepo(), RepoID: b.GetRepoId(),
		PullRequestID: b.GetPullRequestId(), VersionID: b.GetVersionId(),
		SourceRef: string(b.GetSourceRef()), TargetRef: string(b.GetTargetRef()),
		SourceOID: b.GetSourceOid(), TargetOID: b.GetTargetOid(), MergeBase: b.GetMergeBase(),
		Patch: p.Patch, Refusal: p.Refusal,
		FormToken: mc.GetFormToken(), OperationID: b.GetOperationId(), Marker: b.GetMarker(),
		Fields: []field{
			{"forge_client_id", b.GetForgeClientId()},
			{"request_digest", hex.EncodeToString(b.GetRequestDigest())},
		},
		PullURL: pullURL(forgeURL, t.GetOrg(), t.GetRepo(), t.GetPullRequestId()),
	})
}

// render replies with the page for v, and adds the values that the page shows to the
// fields of its form. After an error it has written nothing to w.
func render(w http.ResponseWriter, v view) error {
	if v.Refusal == nil && v.Patch == nil {
		return errors.New("reviewpage: no patch and no reason for it")
	}

	// A ref can hold bytes that aren't UTF-8, which a form can't send.
	v.Fields = append(v.Fields,
		field{formTokenName, v.FormToken},
		field{operationIDName, v.OperationID},
		field{markerName, v.Marker},
		field{accountIDName, v.AccountID},
		field{repositoryIDName, v.RepoID},
		field{pullRequestIDName, v.PullRequestID},
		field{versionIDName, v.VersionID},
		field{sourceRefName, base64.StdEncoding.EncodeToString([]byte(v.SourceRef))},
		field{targetRefName, base64.StdEncoding.EncodeToString([]byte(v.TargetRef))},
		field{sourceOIDName, v.SourceOID},
		field{targetOIDName, v.TargetOID},
		field{mergeBaseName, v.MergeBase},
	)
	for _, f := range v.Fields {
		if f.Value == "" {
			return fmt.Errorf("reviewpage: no value for %s", f.Name)
		}
	}

	var b bytes.Buffer
	if err := page.Execute(&b, v); err != nil {
		return fmt.Errorf("reviewpage: render: %w", err)
	}

	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Content-Security-Policy", policy)
	w.WriteHeader(http.StatusOK)
	_, _ = b.WriteTo(w)
	return nil
}

// reason returns the message of a refusal without the names of the packages it can start
// with.
func reason(err error) string {
	if errors.Is(err, wal.ErrOperationReused) {
		return "the operation ID was used for another merge"
	}
	return strings.TrimPrefix(strings.TrimPrefix(err.Error(), "decide: "), "admission: ")
}

// pullURL returns the forge's page of the pull request id.
func pullURL(forgeURL, org, repo, id string) string {
	return forgeURL + "/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + "/pulls/" + url.PathEscape(id)
}

// plainInName reports whether r is shown as it is in a ref or another name. Only ASCII
// is, because two names in other scripts can look the same, also when right-to-left
// letters change the order of their parts.
func plainInName(r rune) bool {
	return r < utf8.RuneSelf && r != '\\' && strconv.IsPrint(r)
}

// plainInPatch reports whether r is shown as it is in the patch. Go counts some
// invisible characters as printable, and U+2800 is the blank braille pattern.
func plainInPatch(r rune) bool {
	return r == '\n' || strconv.IsPrint(r) && r != '\u2800' &&
		!unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// escape splits s into pairs of text that is shown as it is and the Go escapes of the
// characters after it for which plain is false or that aren't UTF-8. The page marks up
// the escapes, so text that looks like one can't pass for it.
func escape(s string, plain func(rune) bool) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for s != "" {
			shown := prefix(s, plain, true)
			end := shown + prefix(s[shown:], plain, false)
			q := strconv.QuoteToASCII(s[shown:end])
			if !yield(s[:shown], q[1:len(q)-1]) {
				return
			}
			s = s[end:]
		}
	}
}

// escapeLine splits a line of the patch as escape does, and also escapes the spaces at
// its end.
func escapeLine(line string) iter.Seq2[string, string] {
	body, newline := strings.CutSuffix(line, "\n")
	shown := strings.TrimRight(body, " ")

	// Git starts an unchanged line with a space, also an empty one.
	if shown == "" && body != "" {
		shown = " "
	}
	return func(yield func(string, string) bool) {
		for text, escaped := range escape(shown, plainInPatch) {
			if !yield(text, escaped) {
				return
			}
		}
		if n := len(body) - len(shown); n > 0 && !yield("", strings.Repeat(`\x20`, n)) {
			return
		}
		if newline {
			yield("\n", "")
		}
	}
}

// prefix returns the length of the longest prefix of s in which every character can be
// shown as it is, or with shown false, in which none can.
func prefix(s string, plain func(rune) bool, shown bool) int {
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		valid := r != utf8.RuneError || n > 1
		if (valid && plain(r)) != shown {
			return i
		}
		i += n
	}
	return len(s)
}
