package webui

import (
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxDiffLines and maxDiffFiles bound the diff that is shown file by file,
	// because each line and each file has markup of its own. A larger one is
	// shown as one text.
	maxDiffLines = 20000
	maxDiffFiles = 1000

	// splitView is the value of the diff parameter for a split diff.
	splitView = "split"
)

// submodule matches the header lines that give a submodule's mode.
var submodule = regexp.MustCompile(`^(index|new file mode|new mode) .*\b160000$`)

// fileParams are the query parameters that select one changed file.
var fileParams = []string{"path", "old_path"}

// diff is a patch, file by file.
type diff struct {
	Files                []diffFile
	Tree                 fileTree
	Additions, Deletions int
}

// fileTree is a directory with changed files in it or below it. Name can hold
// several directories.
type fileTree struct {
	Name  branch
	Dirs  []fileTree
	Files []diffLink
}

// diffLink leads to the file with this ID on the same page.
type diffLink struct {
	ID   int
	Name branch
}

// diffFile is one file of a diff. Old is the name before a rename, or nil. URL
// is the page of the file after the change, or empty.
type diffFile struct {
	ID                   int
	Name                 branch
	Old                  *branch
	Status, URL          string
	Additions, Deletions int

	// Closed leaves the lines folded until the visitor opens them.
	Closed bool

	// Notes are git's remarks about the file, such as a new mode.
	Notes []string

	// Rows are the lines of the file. A page with a split diff has Pairs in
	// their place.
	Rows  []diffRow
	Pairs []diffPair

	// path is the raw name, and noBlob is set if no file has it after the
	// change.
	path   string
	noBlob bool
}

// diffRow is a line of a hunk with its numbers before and after the change,
// which are 0 where it has none. Kind is as in run.
type diffRow struct {
	Kind     string
	Old, New int
	Text     string
	HTML     template.HTML // Text with colors, or empty
}

// diffPair is a line of a split diff. Hunk is set on a hunk header, which has
// no sides.
type diffPair struct {
	Hunk        string
	Left, Right diffSide
}

type diffSide struct {
	Kind, Text string
	HTML       template.HTML // as in diffRow
	Number     int
}

// diffOptions is how the visitor chose to see diffs. Each URL is the same page
// with that one choice changed.
type diffOptions struct {
	Split, Wrap       bool
	SplitURL, WrapURL string
}

// readDiffOptions reads the choices from the URL.
func readDiffOptions(r *http.Request) diffOptions {
	q := r.URL.Query()
	o := diffOptions{Split: q.Get("diff") == splitView, Wrap: q.Get("wrap") == "1"}
	split, wrap := splitView, "1"
	if o.Split {
		split = ""
	}
	if o.Wrap {
		wrap = ""
	}
	o.SplitURL, o.WrapURL = viewURL(r, "diff", split), viewURL(r, "wrap", wrap)
	return o
}

// viewURL returns the URL of the same page with one parameter changed, or
// removed if value is "". It keeps only the values that a page with a diff
// knows, because the page of a pull request can have hundreds of these links.
func viewURL(r *http.Request, key, value string) string {
	q, next := r.URL.Query(), url.Values{}
	keep := []string{"commit", cursorParam}
	switch {
	case strings.HasSuffix(r.Pattern, "/changes"):
		keep = fileParams
	case strings.HasSuffix(r.Pattern, "/compare"):
		keep = []string{"base", "head"}
	}
	for _, k := range keep {
		if v := q.Get(k); v != "" {
			next.Set(k, v)
		}
	}
	for k, v := range map[string]string{"diff": splitView, "wrap": "1"} {
		if q.Get(k) == v {
			next.Set(k, v)
		}
	}
	next.Set(key, value)
	if value == "" {
		next.Del(key)
	}
	u := url.URL{Path: r.URL.Path, RawQuery: next.Encode()}
	return u.String()
}

// parseDiff splits git's patch into files and lines. It returns nil if the
// patch is over the limits, and then large is set, or isn't in git's format.
func (v *view) parseDiff(patch string) (d *diff, large bool) {
	if strings.Count(patch, "\n") > maxDiffLines {
		return nil, true
	}
	d = &diff{}
	var (
		head          []string // the lines of the current file before its first hunk
		pos           hunk
		before, after int
	)
	finish := func() bool {
		if head == nil {
			return true
		}
		f := &d.Files[len(d.Files)-1]
		if !v.describe(f, head) {
			return false
		}
		f.Closed = isGenerated(f.path) || f.Additions+f.Deletions > maxAutoLines
		d.Additions += f.Additions
		d.Deletions += f.Deletions
		return true
	}
	for line := range strings.Lines(patch) {
		kind := pos.kind(line)
		line = strings.TrimSuffix(line, "\n")
		if kind == kindMeta && strings.HasPrefix(line, "diff --git ") {
			if !finish() {
				return nil, false
			}
			if len(d.Files) == maxDiffFiles {
				return nil, true
			}
			d.Files = append(d.Files, diffFile{ID: len(d.Files) + 1})
			head = []string{line}
			continue
		}
		if head == nil {
			return nil, false
		}
		f := &d.Files[len(d.Files)-1]
		row := diffRow{Kind: kind, Text: line}
		switch kind {
		case kindHunk:
			before, after = hunkStart(line)
		case kindAdd:
			row.New = after
			after++
			f.Additions++
		case kindDel:
			row.Old = before
			before++
			f.Deletions++
		case "":
			row.Old, row.New = before, after
			before++
			after++
		case kindMeta:
			if len(f.Rows) == 0 {
				head = append(head, line)
				continue
			}
			// git's remark about a missing newline follows the line it is about.
			if !strings.HasPrefix(line, `\`) || f.Rows[len(f.Rows)-1].Kind == kindHunk {
				return nil, false
			}
		}
		f.Rows = append(f.Rows, row)
	}
	if head == nil || !finish() {
		return nil, false
	}
	if len(d.Files) == 1 {
		d.Files[0].Closed = false
	}
	d.Tree = v.fileTree(sortedFiles(d.Files), 0)
	v.color(d)
	return d, false
}

// hunkStart returns the first line numbers of a hunk header.
func hunkStart(line string) (before, after int) {
	number := func(s string) int {
		end := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' })
		n, err := strconv.Atoi(s[:max(end, 0)])
		if err != nil {
			return 0
		}
		return n
	}
	_, s, _ := strings.Cut(line, "-")
	_, t, _ := strings.Cut(s, "+")
	return number(s), number(t)
}

// describe sets what the lines before the first hunk say about f. It reports
// whether they name the file.
func (v *view) describe(f *diffFile, head []string) bool {
	var from, to, before, after string
	f.Status = "Modified"
	for _, line := range head[1:] {
		note := true
		switch {
		case strings.HasPrefix(line, "--- "):
			before, note = patchName(line[4:], "a/"), false
		case strings.HasPrefix(line, "+++ "):
			after, note = patchName(line[4:], "b/"), false
		case strings.HasPrefix(line, "rename from "):
			from, note = patchName(line[12:], ""), false
		case strings.HasPrefix(line, "rename to "):
			to, note = patchName(line[10:], ""), false
			f.Status = "Renamed"
		case strings.HasPrefix(line, "new file mode "):
			f.Status, note = "Added", line != "new file mode 100644"
		case strings.HasPrefix(line, "deleted file mode "):
			f.Status, f.noBlob, note = "Deleted", true, false
		case strings.HasPrefix(line, "index "):
			note = false
		}
		if submodule.MatchString(line) {
			f.noBlob = true
		}
		if note {
			f.Notes = append(f.Notes, line)
		}
	}
	switch {
	case to != "":
		f.path = to
	case after != "":
		f.path = after
	case before != "":
		f.path = before
	default:
		f.path = headerName(strings.TrimPrefix(head[0], "diff --git "))
	}
	if f.path == "" {
		return false
	}
	f.Name = v.fileName(f.path)
	if from != "" {
		name := v.fileName(from)
		f.Old = &name
	}
	return true
}

// headerName returns the name in the first line of a file, which git gives
// twice. Only that line names a binary or empty file, and one that changed only
// its mode. A renamed file has lines for its two names.
func headerName(s string) string {
	half := len(s) / 2
	if len(s)%2 == 0 || s[half] != ' ' {
		return ""
	}
	a, b := patchName(s[:half], "a/"), patchName(s[half+1:], "b/")
	if a != b {
		return ""
	}
	return a
}

// patchName returns the raw name that a patch gives as s after prefix, or "" for
// /dev/null and for anything else. git quotes a name with special bytes as C
// does, with octal escapes that Go reads too, and ends one that holds a space
// with a tab.
func patchName(s, prefix string) string {
	if strings.HasPrefix(s, `"`) {
		name, err := strconv.Unquote(s)
		if err != nil {
			return ""
		}
		s = name
	} else {
		s = strings.TrimSuffix(s, "\t")
	}
	name, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return ""
	}
	return name
}

// pairs puts the removed lines of a change beside the added ones.
func pairs(rows []diffRow) []diffPair {
	var (
		result []diffPair
		left   int // the first pair that still lacks a left side
		right  int // the first pair that still lacks a right side
		last   *diffSide
	)
	at := func(i int) *diffPair {
		if i == len(result) {
			result = append(result, diffPair{})
		}
		return &result[i]
	}
	for _, r := range rows {
		switch r.Kind {
		case kindDel:
			// A removed line after an added one starts another change.
			if right > left {
				left, right = len(result), len(result)
			}
			last = &at(left).Left
			*last = diffSide{r.Kind, r.Text, r.HTML, r.Old}
			left++
			continue
		case kindAdd:
			last = &at(right).Right
			*last = diffSide{r.Kind, r.Text, r.HTML, r.New}
			right++
			continue
		case kindMeta: // "\ No newline at end of file" is about the line before.
			if last != nil {
				last.Text += "\n" + r.Text
				if last.HTML != "" {
					last.HTML += template.HTML("\n" + template.HTMLEscapeString(r.Text)) // #nosec G203 -- The text is escaped.
				}
			}
			continue
		case kindHunk:
			result, last = append(result, diffPair{Hunk: r.Text}), nil
		default:
			result = append(result, diffPair{Left: diffSide{"", r.Text, r.HTML, r.Old}, Right: diffSide{"", r.Text, r.HTML, r.New}})
			last = &result[len(result)-1].Right
		}
		left, right = len(result), len(result)
	}
	return result
}

// sortedFiles returns the files in the order of their paths.
func sortedFiles(files []diffFile) []*diffFile {
	sorted := make([]*diffFile, len(files))
	for i := range files {
		sorted[i] = &files[i]
	}
	slices.SortStableFunc(sorted, func(a, b *diffFile) int { return strings.Compare(a.path, b.path) })
	return sorted
}

// fileTree returns the tree of the files, which are sorted by path and have the
// first skip bytes of it in common. A directory that holds only another one
// shares its row, so the tree has no more directories than files.
func (v *view) fileTree(files []*diffFile, skip int) fileTree {
	var t fileTree
	for len(files) > 0 {
		first := files[0].path
		name, _, isDir := strings.Cut(first[skip:], "/")
		if !isDir {
			t.Files = append(t.Files, diffLink{files[0].ID, v.fileName(name)})
			files = files[1:]
			continue
		}

		// The files of a directory follow each other, so what the first and the last
		// have in common, all of them have.
		dir := first[:skip+len(name)+1]
		n := 1
		for n < len(files) && strings.HasPrefix(files[n].path, dir) {
			n++
		}
		last := files[n-1].path
		end := len(dir)
		for i := end; i < min(len(first), len(last)) && first[i] == last[i]; i++ {
			if first[i] == '/' {
				end = i + 1
			}
		}
		sub := v.fileTree(files[:n], end)
		sub.Name = v.fileName(first[skip : end-1])
		t.Dirs = append(t.Dirs, sub)
		files = files[n:]
	}
	return t
}
