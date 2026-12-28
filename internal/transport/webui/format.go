package webui

import (
	"context"
	"html/template"
	"net/http"
	"path"
	"strings"
)

// The kinds of a Text.
const (
	textFile    = "file"    // a Markdown file
	textComment = "comment" // Markdown written in margit
	textCode    = "code"
)

// Text is a text to format. Name is the path of a file, which picks the language
// of code. Repo and Ref are where relative links in a file lead.
type Text struct{ Kind, Text, Name, Repo, Ref string }

// Formatted is the HTML of a Text. HTML is empty for code in an unknown language.
// Bidi is set if direction controls were replaced, and Failed if the text must be
// shown as it is.
type Formatted struct {
	HTML         string
	Bidi, Failed bool
}

// Formatter returns one result for each text of a page. Its HTML goes into the
// page as it is. route names the kind of page in the log.
type Formatter func(ctx context.Context, route string, texts []Text) []Formatted

// pendingText is a text of a page that isn't formatted yet, and what to do with
// its HTML.
type pendingText struct {
	Text
	set func(template.HTML)
}

// later has a text formatted together with the rest of the page. set isn't called
// if the text stays as it is.
func (v *view) later(t Text, set func(template.HTML)) {
	if t.Text != "" {
		v.pending = append(v.pending, pendingText{t, set})
	}
}

// format formats the texts of a page, and then finishes its diff or its wrapped lines.
func (h *handler) format(r *http.Request, v *view) {
	if h.formatter != nil && len(v.pending) > 0 {
		texts := make([]Text, len(v.pending))
		for i, p := range v.pending {
			texts[i] = p.Text
		}
		for i, f := range h.formatter(r.Context(), r.Pattern, texts) {
			v.HasBidi = v.HasBidi || f.Bidi
			v.Unformatted = v.Unformatted || f.Failed
			if f.HTML != "" {
				v.pending[i].set(template.HTML(themeMedia(theme(r), f.HTML))) // #nosec G203 -- The formatter returns only safe HTML (ADR 0103).
			}
		}
	}
	if v.Wrap {
		v.Wrapped = wrapLines(v.Text, v.Code)
	}
	if v.Diff != nil && v.DiffOptions.Split {
		for i := range v.Diff.Files {
			f := &v.Diff.Files[i]
			f.Pairs, f.Rows = pairs(f.Rows), nil
		}
	}
}

func isMarkdown(name string) bool {
	ext := strings.ToLower(path.Ext(name))
	return ext == ".md" || ext == ".markdown"
}

// color highlights the lines of a diff. Files that are folded come last, because
// they can use up the time.
func (v *view) color(d *diff) {
	for _, closed := range []bool{false, true} {
		for i := range d.Files {
			f := &d.Files[i]
			if f.Closed != closed {
				continue
			}
			start := 0
			for j, row := range f.Rows {
				if row.Kind == kindHunk {
					v.colorHunk(f.path, f.Rows[start:j])
					start = j + 1
				}
			}
			v.colorHunk(f.path, f.Rows[start:])
		}
	}
}

// colorHunk highlights the old and the new side of a hunk as two texts, because
// together they aren't valid code.
func (v *view) colorHunk(name string, rows []diffRow) {
	for _, side := range []string{kindAdd, kindDel} {
		var (
			lines   []*diffRow
			text    strings.Builder
			changed bool
		)
		for i := range rows {
			row := &rows[i]
			if row.Kind != side && row.Kind != "" || row.Text == "" {
				continue
			}
			changed = changed || row.Kind == side
			lines = append(lines, row)
			text.WriteString(row.Text[1:] + "\n")
		}
		if !changed {
			continue
		}
		v.later(Text{Kind: textCode, Name: name, Text: text.String()}, func(out template.HTML) {
			colored := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			if len(colored) != len(lines) {
				return
			}
			for i, row := range lines {
				// The first character is a space, + or -.
				row.HTML = template.HTML(row.Text[:1] + colored[i]) // #nosec G203 -- As in format, with one safe character before it.
			}
		})
	}
}
