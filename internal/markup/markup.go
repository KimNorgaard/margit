// Package markup turns untrusted Markdown and source code into HTML that is
// safe to put in a page of the web UI. A Renderer does the work in a child
// process, because neither of the parsers can be stopped. See
// docs/adr/0103-rendered-repository-text.md.
package markup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime/metrics"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

// Kind says what a text is.
type Kind string

const (
	// File is a Markdown file of a repository. It can hold HTML and relative
	// links.
	File Kind = "file"

	// Comment is Markdown that somebody wrote in margit. HTML in it is text.
	Comment Kind = "comment"

	// Code is source code.
	Code Kind = "code"
)

// Text is one text to render. Its strings are valid UTF-8.
type Text struct {
	Kind Kind   `json:"kind"`
	Text string `json:"text"`

	// Name is the path of a file in its repository. It picks the language of
	// code, and relative links in a Markdown file start from it.
	Name string `json:"name,omitempty"`

	// Repo is the URL path of the repository, and Ref the revision that relative
	// links lead to. Only a File has them.
	Repo string `json:"repo,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

// Result is the HTML of one text. Highlighted code has as many lines as the
// text, and no element spans two of them.
type Result struct {
	// HTML is empty for code in an unknown language, and if Failed is set.
	HTML string `json:"html,omitempty"`

	// Bidi is set if direction controls were replaced.
	Bidi bool `json:"bidi,omitempty"`

	// Failed is set if the text must be shown as it is.
	Failed bool `json:"failed,omitempty"`
}

// IsMarkdown reports whether a file with this name holds Markdown.
func IsMarkdown(name string) bool {
	return slices.Contains([]string{".md", ".markdown"}, strings.ToLower(path.Ext(name)))
}

const (
	// maxMemory is far below the limit that the kernel keeps, so that a child
	// normally ends by itself.
	maxMemory     = 128 << 20
	checkInterval = 5 * time.Millisecond
)

// The parent finds these texts in what the child writes to stderr.
var (
	errMemory = errors.New("markup: too much memory in use")
	errLimits = errors.New("markup: set limits")
)

// limit is replaced in tests that call Child, because its limits last as long as
// the process.
var limit = limitProcess

// Child renders the JSON array of texts that it reads from in, and writes one
// JSON line with a Result for each to out. It limits the whole process, and the
// caller must exit when it returns.
func Child(in io.Reader, out io.Writer) error {
	if err := limit(); err != nil {
		return fmt.Errorf("%w: %w", errLimits, err)
	}
	done := make(chan error, 1)
	go func() { done <- renderAll(in, out) }()
	tick := time.NewTicker(checkInterval)
	defer tick.Stop()
	sample := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
	for {
		select {
		case err := <-done:
			return err
		case <-tick.C:
			if metrics.Read(sample); sample[0].Value.Uint64() > maxMemory {
				return errMemory
			}
		}
	}
}

func renderAll(in io.Reader, out io.Writer) error {
	var texts []Text
	if err := json.NewDecoder(in).Decode(&texts); err != nil {
		return fmt.Errorf("markup: read texts: %w", err)
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	for _, t := range texts {
		if err := enc.Encode(render(t)); err != nil {
			return fmt.Errorf("markup: write result: %w", err)
		}
	}
	return nil
}

// render renders one text. A parser that panics fails only that text.
func render(t Text) (res Result) {
	defer func() {
		if recover() != nil {
			res = Result{Failed: true}
		}
	}()
	if t.Kind == Code {
		return Result{HTML: highlight(fileLexer(t.Name), t.Text)}
	}
	md := fileMarkdown
	if t.Kind != File {
		md = commentMarkdown
	}
	var b bytes.Buffer
	if err := md.Convert([]byte(t.Text), &b); err != nil {
		return Result{Failed: true}
	}
	out, bidi, err := filter(b.String(), t)
	if err != nil {
		return Result{Failed: true}
	}
	return Result{HTML: out, Bidi: bidi}
}

var (
	// The filter decides which HTML of a file stays.
	fileMarkdown    = newMarkdown(html.WithUnsafe())
	commentMarkdown = newMarkdown(renderer.WithNodeRenderers(util.Prioritized(htmlAsText{}, 100)))
)

func newMarkdown(opts ...renderer.Option) goldmark.Markdown {
	table := extension.NewTable(extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute))
	return goldmark.New(
		goldmark.WithExtensions(table, extension.Strikethrough, extension.Linkify, extension.TaskList),
		goldmark.WithRendererOptions(opts...),
	)
}

// htmlAsText shows the HTML in Markdown as it is written.
type htmlAsText struct{}

// RegisterFuncs implements renderer.NodeRenderer.
func (htmlAsText) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(ast.KindRawHTML, func(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if raw, ok := n.(*ast.RawHTML); ok && entering {
			_, _ = w.Write(util.EscapeHTML(raw.Segments.Value(src)))
		}
		return ast.WalkSkipChildren, nil
	})
	r.Register(ast.KindHTMLBlock, func(w util.BufWriter, src []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if block, ok := n.(*ast.HTMLBlock); ok && entering {
			_, _ = w.WriteString("<p>")
			_, _ = w.Write(util.EscapeHTML(block.Lines().Value(src)))
			if block.HasClosure() {
				_, _ = w.Write(util.EscapeHTML(block.ClosureLine.Value(src)))
			}
			_, _ = w.WriteString("</p>\n")
		}
		return ast.WalkContinue, nil
	})
}
