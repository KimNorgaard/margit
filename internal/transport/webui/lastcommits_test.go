package webui_test

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestLastCommits(t *testing.T) {
	const key = "acme/app refs/heads/main src"
	now := time.Now().Unix()
	commit := func(n int, msg string, secs int64) storageapiv1.Commit {
		return storageapiv1.Commit{Oid: oid(n), Message: msg, Author: storageapiv1.Signature{Name: "A", Time: secs, TzOffset: "+0000"}}
	}
	entry := func(name string, n int) storageapiv1.LastCommitEntry {
		return storageapiv1.LastCommitEntry{Name: strings.ToValidUTF8(name, "\uFFFD"), NameRaw: []byte(name), CommitOid: oid(n)}
	}
	odd := file("b\xff", "100644", 1)
	odd.Name = "b\uFFFD"
	s := newStorage()
	s.trees[key] = storageapiv1.Tree{Oid: "t1", Entries: []storageapiv1.TreeEntry{
		dir("lib"), file("a", "100644", 1), odd, file("future", "100644", 1), file("early", "100644", 1), file("unknown", "100644", 1),
	}}
	full := storageapiv1.LastCommits{
		Oid:     "t1",
		Entries: []storageapiv1.LastCommitEntry{entry("future", 3), entry("lib", 1), entry("a", 1), entry("b\xff", 2), entry("early", 4)},
		Commits: []storageapiv1.Commit{
			commit(1, "Fix <b>\n\nBody", now-3*24*60*60-5), commit(2, "Old\u202e", now-400*24*60*60),
			commit(3, "Later", now+1000), commit(4, "Early", math.MinInt64),
		},
	}
	s.last = map[string]storageapiv1.LastCommits{key: full}
	h := start(t, s)
	const target = "/acme/app/tree/src"
	_, body := get(t, h, target)
	contains(t, body, "Last commit</th>",
		`<a href="/acme/app/commit/`+oid(1)+`"><bdi>Fix &lt;b&gt;</bdi></a></td>`, ">3 days ago</span>",
		"<bdi>Old\uFFFD</bdi>", ">1 year ago</span>",
		`<td class="last"></td><td class="age"></td>`)
	if n := strings.Count(body, "3 days ago"); n != 2 {
		t.Errorf("%d rows of the first commit, want 2:\n%s", n, body)
	}
	if strings.Contains(body, "Body") || strings.Contains(body, "just now") {
		t.Errorf("shows a message body, or an age for a time in the future:\n%s", body)
	}

	// Only text on the page counts for the notice about replaced characters.
	quiet := commit(1, "Plain", now)
	quiet.Author.Name = "A\u202e"
	s.last = map[string]storageapiv1.LastCommits{key: {Oid: "t1", Entries: full.Entries[1:2], Commits: []storageapiv1.Commit{quiet}}}
	if _, body := get(t, h, target); strings.Contains(body, "bidirectional") || !strings.Contains(body, "<bdi>Plain</bdi>") {
		t.Errorf("notice for a name that isn't shown:\n%s", body)
	}

	// The files are listed without the commits when storage has none, and when
	// a push changed the directory between the two calls.
	moved := full
	moved.Oid = "t2"
	for name, last := range map[string]map[string]storageapiv1.LastCommits{"failure": nil, "moved": {key: moved}} {
		s.last = last
		w, body := get(t, h, target)
		if w.Code != http.StatusOK || strings.Contains(body, "Last commit") || !strings.Contains(body, "<bdi>lib</bdi>") {
			t.Errorf("%s: status %d:\n%s", name, w.Code, body)
		}
	}
}
