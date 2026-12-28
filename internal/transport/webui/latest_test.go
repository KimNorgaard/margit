package webui_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// The bar above a directory or a file has the last commit that changed it, and
// keeps the link to the history when that can't be read.
func TestLatestCommit(t *testing.T) {
	s := newStorage()
	commit := func(n int, msg string) storageapiv1.Commit {
		return storageapiv1.Commit{Oid: oid(n), Message: msg, Author: storageapiv1.Signature{Name: "A <b>", Time: time.Now().Unix() - 3*60*60 - 5, TzOffset: "+0000"}}
	}
	head := s.heads["acme/app "+mainRef]
	s.logs["acme/app "+head+" src"] = []storageapiv1.Commit{commit(7, "Move the parser\n\nBody"), commit(8, "Older")}
	s.logs["acme/app "+head+" README.md"] = []storageapiv1.Commit{commit(9, "Explain\u202e it")}
	h := start(t, s)
	for target, want := range map[string][]string{
		"/acme/app/tree/src":       {`<a href="/acme/app/commit/` + oid(7) + `"><bdi>Move the parser</bdi></a>`, "/acme/app/commits/src?ref=refs%2Fheads%2Fmain"},
		"/acme/app/blob/README.md": {"<bdi>Explain\uFFFD it</bdi>", "bidirectional", "/acme/app/commits/README.md?ref=refs%2Fheads%2Fmain&amp;view=blob"},
	} {
		_, body := get(t, h, target)
		contains(t, body, append(want, "<bdi>A &lt;b&gt;</bdi>", ">3 hours ago</span>")...)
		if strings.Contains(body, "Older") {
			t.Errorf("%s shows an older commit:\n%s", target, body)
		}
	}

	// The permalink has the commit that storage read the file from, or else the last one
	// that changed it, and keeps the page with the source of Markdown.
	for query, want := range map[string]string{"": `"`, "?plain=1": `&amp;plain=1"`} {
		_, body := get(t, h, "/acme/app/blob/README.md"+query)
		contains(t, body, `data-copy="/acme/app/blob/README.md?ref=`+oid(9)+want)
	}
	s.blobCommit = oid(4)
	_, body := get(t, h, "/acme/app/blob/README.md")
	contains(t, body, `data-copy="/acme/app/blob/README.md?ref=`+oid(4)+`"`)
	s.blobCommit = ""

	delete(s.heads, "acme/app "+mainRef)
	if _, body := get(t, h, "/acme/app/blob/README.md"); strings.Contains(body, "Permalink") {
		t.Errorf("a permalink without a commit:\n%s", body)
	}
	w, body := get(t, h, "/acme/app/tree/src")
	if w.Code != http.StatusOK || strings.Contains(body, "Move the parser") {
		t.Errorf("status %d:\n%s", w.Code, body)
	}
	contains(t, body, `<a href="/acme/app/commits/src?ref=refs%2Fheads%2Fmain"><svg`)
}
