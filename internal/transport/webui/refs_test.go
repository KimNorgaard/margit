package webui_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestBranchCommits(t *testing.T) {
	e := newAuthEnv(t)
	s := e.store.public
	s.refs["acme/app"] = []string{"refs/heads/a", "refs/heads/b", mainRef}
	s.tips = map[string]storageapiv1.Commit{
		"refs/heads/a": commit(5, "<b>second\u202e\n\nbody"), mainRef: commit(1, "first"),
	}
	_, body := get(t, e.pod(e.auth), "/acme/app/branches/")
	contains(t, body,
		`<bdi>a</bdi></a> <span class="last"><a href="/acme/app/commit/`+oid(5)+`"><bdi>&lt;b&gt;second�</bdi></a> <span title="`,
		`<bdi>b</bdi></a></li>`,
		`<span class="tag">Selected</span> <span class="last"><a href="/acme/app/commit/`+oid(1)+`"><bdi>first</bdi></a> <span title="`,
		"bidirectional control characters",
	)

	// Only text on the page counts for the notice.
	c := commit(1, "first")
	c.Author.Name = "x\u202ey"
	s.tips = map[string]storageapiv1.Commit{mainRef: c}
	if _, body := get(t, e.pod(e.auth), "/acme/app/branches/"); strings.Contains(body, "bidirectional") || !strings.Contains(body, "<bdi>first</bdi>") {
		t.Errorf("a name that isn't shown gives a notice:\n%s", body)
	}
}

// Storage that is too old or too busy for the commits still answers the refs.
func TestBranchesWithoutCommits(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		e := newAuthEnv(t)
		e.store.public.branchesStatus = status
		w, body := get(t, e.pod(e.auth), "/acme/app/branches/")
		if logged := strings.Contains(e.logs.String(), "read commits of branches"); w.Code != http.StatusOK || strings.Contains(body, `class="last"`) || logged != (status != http.StatusNotFound) {
			t.Errorf("branches answered with %d: page has status %d, logged: %v", status, w.Code, logged)
		}
		contains(t, body, "<bdi>feature/x</bdi>")
	}
}

func TestTaggers(t *testing.T) {
	s := newStorage()
	s.refs["acme/app"] = []string{mainRef, "refs/tags/v1", "refs/tags/v2"}
	s.taggers = map[string]storageapiv1.Signature{"refs/tags/v1": {Name: "<b>Eve", Time: time.Now().Add(-49 * time.Hour).Unix(), TzOffset: "+0000"}}
	_, body := get(t, start(t, s), "/acme/app/tags/")
	contains(t, body, `<bdi>v1</bdi></a> <span class="muted"><bdi>&lt;b&gt;Eve</bdi> · <span title="`, "2 days ago</span></span>")
	if strings.Count(body, " ago</span>") != 1 {
		t.Errorf("a lightweight tag has a tagger:\n%s", body)
	}
}
