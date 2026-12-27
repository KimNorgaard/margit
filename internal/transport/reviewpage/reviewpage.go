// Package reviewpage renders the page on which a person confirms an approval in the
// browser. See docs/adr/0091-browser-approval.md.
package reviewpage

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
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
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// style keeps runs of spaces and wraps long lines, so a name or a line of the patch
// can't hide anything. Each line of the patch has a number, so the rest of a wrapped line
// can't pass for a line of its own. The security policy names the style's hash, so
// html/template must have nothing to change in it, such as a comment.
const style = `body{font:14px/1.4 sans-serif;margin:1rem}h1{font-size:18px}h2{font-size:15px}` +
	`th{text-align:left;padding-right:1rem}code,pre{font:12px/1.4 monospace;white-space:pre-wrap;overflow-wrap:anywhere}` +
	`pre{border:1px solid;padding:.5rem;counter-reset:line}` +
	`pre span{display:block;position:relative;padding-left:8ch;counter-increment:line}` +
	`pre span::before{content:counter(line);position:absolute;left:0}`

//go:embed page.html
var pageHTML string

var (
	page = template.Must(template.Must(template.New("page").Funcs(template.FuncMap{
		"escape":      func(s string) iter.Seq2[string, string] { return escape(s, plainInName) },
		"escapePatch": escapeLine,
		"lines":       strings.Lines,
	}).Parse(pageHTML)).New("style").Parse(style)).Lookup("page")

	policy = func() string {
		sum := sha256.Sum256([]byte(style))
		return "default-src 'none'; style-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
			"'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	}()
)

// field is a hidden input of the form.
type field struct{ Name, Value string }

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
	if p.Refusal == nil && p.Patch == nil {
		return errors.New("reviewpage: no patch and no reason for it")
	}

	// A ref can hold bytes that aren't UTF-8, which a form can't send.
	fields := []field{
		{"form_token", rc.GetFormToken()},
		{"operation_id", rc.GetOperationId()},
		{"account_id", p.Reviewer.AccountID},
		{"marker", p.Marker},
		{repositoryIDName, rc.GetRepoId()},
		{pullRequestIDName, a.GetPullRequestId()},
		{versionIDName, a.GetVersionId()},
		{"source_ref_raw", base64.StdEncoding.EncodeToString(a.GetSourceRef())},
		{"target_ref_raw", base64.StdEncoding.EncodeToString(a.GetTargetRef())},
		{"source_oid", a.GetSourceOid()},
		{"target_oid", a.GetTargetOid()},
		{"merge_base", a.GetMergeBase()},
		{"latest_withdrawal_seq", strconv.FormatUint(a.GetLatestWithdrawalSeq(), 10)},
	}
	for _, f := range fields {
		if f.Value == "" {
			return fmt.Errorf("reviewpage: no value for %s", f.Name)
		}
	}

	var b bytes.Buffer
	err := page.Execute(&b, struct {
		decide.ApprovalPage
		Confirmation         *margitv1.ReviewConfirmation
		SourceRef, TargetRef string
		Fields               []field
		UseAPI               bool
		PullURL              string
	}{
		ApprovalPage: p,
		Confirmation: rc,
		SourceRef:    string(a.GetSourceRef()),
		TargetRef:    string(a.GetTargetRef()),
		Fields:       fields,
		UseAPI:       errors.Is(p.Refusal, decide.ErrPatchNotShown),
		PullURL:      pullURL(forgeURL, rc),
	})
	if err != nil {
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

// pullURL returns the forge's page of the pull request that rc names.
func pullURL(forgeURL string, rc *margitv1.ReviewConfirmation) string {
	return forgeURL + "/" + url.PathEscape(rc.GetOrg()) + "/" + url.PathEscape(rc.GetRepo()) +
		"/pulls/" + url.PathEscape(rc.GetPullRequestId())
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
