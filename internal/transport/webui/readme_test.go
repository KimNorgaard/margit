package webui_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestReadme(t *testing.T) {
	const section = `<section class="readme"`
	key := "acme/app " + mainRef + " "
	for name, tt := range map[string]struct {
		entries []storageapiv1.TreeEntry
		blob    string
		status  int
		want    []string // nothing if the page has no README
	}{
		"escaped":   {entries: []storageapiv1.TreeEntry{file("README.md", "100644", 9)}, blob: "<script>\u202e", want: []string{"<pre><code>&lt;script&gt;\uFFFD</code></pre>", "bidirectional", `href="/acme/app/blob/README.md?ref=refs%2Fheads%2Fmain"`}},
		"preferred": {entries: []storageapiv1.TreeEntry{file("README", "100644", 9), file("Readme.md", "100644", 9)}, blob: "text", want: []string{">Readme.md</a></h2>"}},
		"binary":    {entries: []storageapiv1.TreeEntry{file("README", "100644", 9)}, blob: "a\x00", want: []string{"This is a binary file"}},
		"empty":     {entries: []storageapiv1.TreeEntry{file("README", "100644", 0)}, want: []string{"This file is empty."}},
		"failure":   {entries: []storageapiv1.TreeEntry{file("README", "100644", 9)}, status: http.StatusServiceUnavailable, want: []string{"<bdi>README</bdi>", "can&#39;t be read right now"}},
		"link":      {entries: []storageapiv1.TreeEntry{file("README.md", "120000", 9)}},
		"directory": {entries: []storageapiv1.TreeEntry{dir("README.md")}},
		"none":      {entries: []storageapiv1.TreeEntry{file("main.go", "100644", 9)}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStorage()
			s.trees[key] = storageapiv1.Tree{Entries: tt.entries}
			s.blobStatus = tt.status
			for _, e := range tt.entries {
				s.blobs[key+string(e.NameRaw)] = tt.blob
			}
			w, body := get(t, start(t, s), "/acme/app")
			if w.Code != http.StatusOK || strings.Contains(body, section) != (tt.want != nil) || strings.Contains(body, "<script") {
				t.Errorf("status %d:\n%s", w.Code, body)
			}
			contains(t, body, tt.want...)
			if tt.want == nil && len(s.requests) != 6 {
				t.Errorf("%d storage requests, want 6", len(s.requests))
			}
		})
	}

	// Every directory shows its own, and its links start there.
	s := newStorage()
	s.trees[key+"src/a b"] = storageapiv1.Tree{Entries: []storageapiv1.TreeEntry{file("README.md", "100644", 9)}}
	s.blobs[key+"src/a b/README.md"], s.blobs[key+"README.md"] = "nested", "root"
	h, f := startFormatted(t, s)
	_, body := get(t, h, "/acme/app/tree/src/a%20b")
	contains(t, body, section, "<i>nested</i>", `<h2 id="readme"><a href="/acme/app/blob/src/a%20b/README.md?ref=refs%2Fheads%2Fmain">README.md</a></h2>`)
	want := webui.Text{Kind: "file", Name: "src/a b/README.md", Text: "nested", Repo: "/acme/app", Ref: mainRef}
	if len(f.texts) != 1 || f.texts[0] != want {
		t.Errorf("formatted %+v", f.texts)
	}

	s.blobStatus = http.StatusServiceUnavailable
	_, body = get(t, h, "/acme/app/tree/src/a%20b")
	contains(t, body, `>README.md</a></h2>`, "can&#39;t be read right now")
	s.blobStatus = 0

	// A directory without one doesn't show the one above it.
	if _, body := get(t, h, "/acme/app/tree/src"); strings.Contains(body, section) || strings.Contains(body, "root") {
		t.Errorf("a directory shows the README of its parent:\n%s", body)
	}
}

// TestReadmeVisitorGone ends the request while the README is read, which is no
// failure of storage.
func TestReadmeVisitorGone(t *testing.T) {
	s := newStorage()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blob/") {
			cancel()
			<-r.Context().Done()
			return
		}
		s.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var logs bytes.Buffer
	h := webui.New(client.New(srv.URL, nil, srv.Client()), nil, nil, "", slog.New(slog.NewTextHandler(&logs, nil)))
	do(t, h, httptest.NewRequestWithContext(ctx, http.MethodGet, "/acme/app", nil))
	if ctx.Err() == nil || logs.Len() != 0 {
		t.Errorf("canceled: %v, logs %q", ctx.Err(), logs.String())
	}
}
