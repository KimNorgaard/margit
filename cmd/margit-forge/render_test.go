package main

import (
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/markup"
	"github.com/KimNorgaard/margit/internal/transport/webui"
)

// serve starts its own binary to format text, which is this one in a test.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == renderCommand {
		main()
		return
	}
	m.Run()
}

func TestFormatter(t *testing.T) {
	format := formatter(markup.NewRenderer(slog.New(slog.DiscardHandler), renderCommand))
	texts := []webui.Text{
		{Kind: "file", Name: "docs/a.md", Repo: "/acme/app", Ref: "main", Text: "[b](b.md)\u202e"},
		{Kind: "comment", Text: "<b>"},
		{Kind: "code", Name: "a.go", Text: "if"},
	}
	want := []webui.Formatted{
		{HTML: "<p><a href=\"/acme/app/blob/docs/b.md?ref=main\">b</a>\ufffd</p>\n", Bidi: true},
		{HTML: "<p>&lt;b&gt;</p>\n"},
		{HTML: `<span class="k">if</span>`},
	}
	// A slow machine can take longer than a page may.
	var got []webui.Formatted
	for range 20 {
		if got = format(t.Context(), "test", texts); slices.Equal(got, want) {
			return
		}
	}
	t.Errorf("got %+v, want %+v", got, want)
}
