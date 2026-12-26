package markup

import (
	"strings"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/lexers"
	"golang.org/x/net/html"
)

func fileLexer(name string) chroma.Lexer { return lexers.Match(name) }

// safeHighlight highlights a code block of a Markdown text. A lexer that panics
// leaves only this block without color.
func safeHighlight(language, text string) (out string) {
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	if language == "" {
		return ""
	}
	return highlight(lexers.Get(language), text)
}

// highlight returns text as HTML with a span around each part that has a color.
// It returns "" if the lexer is nil or changes the text.
func highlight(l chroma.Lexer, text string) string {
	if l == nil {
		return ""
	}
	// Some lexers need a line break at the end, and add it.
	added := !strings.HasSuffix(text, "\n")
	if added {
		text += "\n"
	}
	tokens, err := l.Tokenise(text, chroma.WithEnsureLF(false))
	if err != nil {
		return ""
	}
	var b strings.Builder
	rest, class, run, colored := text, "", "", false

	// Neighbors with the same color share an element, but no element holds a line
	// break.
	flush := func() {
		for i, line := range strings.Split(run, "\n") {
			if i > 0 {
				b.WriteByte('\n')
			}
			switch {
			case class == "" || line == "":
				b.WriteString(html.EscapeString(line))
			default:
				colored = true
				b.WriteString(`<span class="` + class + `">` + html.EscapeString(line) + "</span>")
			}
		}
	}
	start := 0
	for t := range tokens {
		var ok bool
		if rest, ok = strings.CutPrefix(rest, t.Value); !ok {
			return ""
		}
		end := len(text) - len(rest)
		if c := classOf(t.Type); c != class {
			run = text[start : end-len(t.Value)]
			flush()
			class, start = c, end-len(t.Value)
		}
	}
	if rest != "" || !colored && class == "" {
		return ""
	}
	run = text[start:]
	flush()
	if added {
		return strings.TrimSuffix(b.String(), "\n")
	}
	return b.String()
}

// classOf returns the CSS class for a type of token, or "" for one without a
// color.
func classOf(t chroma.TokenType) string {
	switch {
	case t.InCategory(chroma.Keyword):
		return "k"
	case t.InCategory(chroma.Comment):
		return "c"
	case t.InSubCategory(chroma.LiteralString):
		return "s"
	case t.InSubCategory(chroma.LiteralNumber):
		return "m"
	case t == chroma.NameFunction, t == chroma.NameClass, t == chroma.NameTag, t == chroma.NameAttribute:
		return "f"
	}
	return ""
}
