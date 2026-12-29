package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// An edit starts with the text the forge returned after the intent check.
type editPathAnswer struct {
	path   *strings.Reader
	stderr *syncBuffer
}

func (a editPathAnswer) Read(p []byte) (int, error) {
	s := a.stderr.String()
	if a.path.Len() > 0 && (!strings.Contains(s, "current description: ") || !strings.HasSuffix(s, "Replacement file path: ")) {
		return 0, errors.New("asked for a path before showing the current description and prompt")
	}
	return a.path.Read(p)
}

func (c *commentCLI) readEdit(w http.ResponseWriter) {
	c.checks += "view "
	pr := pullChangeResult(2, "before\n\x1b[2J")
	pr["state"] = "open"
	switch c.fault {
	case "stale", "restored":
		// The same revision can name a different text after a restore.
		pr["description"] = "restored"
	case "later":
		pr = pullChangeResult(4, "later")
	case "revision limit":
		pr["description_revision"] = 2147483648
	case "wrong repo":
		pr["repository_id"] = activeEvent
	}
	v, ok := pr["version"].(map[string]any)
	if !ok {
		c.t.Error("fixture lacks version")
		return
	}
	v["outdated"] = false
	writeTestJSON(w, pr)
}

func pullChangeResult(revision float64, text string) map[string]any {
	pr := pullItem(pullID)
	pr["state"], pr["description"], pr["description_revision"], pr["description_edited_at"] = "closed", text, revision, forgeExpires
	return pr
}

func (c *commentCLI) answerPullChange(w http.ResponseWriter) {
	switch c.fault {
	case "opener":
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"message":"only the person who opened the pull request can edit its description"}`)
	case "revision":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the description has changed"}`)
	case "version":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"version_id is not the current version of the pull request"}`)
	case "later":
		writeTestJSON(w, pullChangeResult(4, "later"))
	default:
		writeTestJSON(w, pullChangeResult(3, ""))
	}
}

func TestPREditPath(t *testing.T) {
	for _, input := range []string{"\n", "draft", "draft\nanswer\n", strings.Repeat("x", 8192) + "\n"} {
		g := &globals{env: env{stdin: strings.NewReader(input)}}
		if path, err := g.replacementPath(t.Context()); err == nil || path != "" {
			t.Errorf("accepted invalid replacement path from %d bytes", len(input))
		}
	}
}

func TestPREditRetry(t *testing.T) {
	c := newCommentCLI(t)
	c.args = []string{prEdit, "acme/app", pullID}
	_, errs := c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)
	if c.checks != "caller repo intent view " || len(c.posts) != 1 || !strings.Contains(errs, `current description: "before\n\x1b[2J"`) ||
		!strings.Contains(errs, "current description revision: 2") || !strings.Contains(errs, "Edit this description?") {
		t.Fatalf("new edit: %q, %q, %v", c.checks, errs, c.posts)
	}
	checkPRJSON(t, c.posts[0].body, map[string]any{"description": commentText, "description_revision": 2.0})
	if err := os.Remove(filepath.Join(c.dir, "comment")); err != nil {
		t.Fatal(err)
	}
	out, errs := c.run(0, "later", agree, "retry", key, "--json")
	checkPRJSON(t, out, pullChangeResult(4, "later"))
	if c.checks != "caller repo intent view " || strings.Contains(errs, "Replacement file") || len(c.posts) != 2 || c.posts[1] != c.posts[0] ||
		!strings.Contains(errs, "current description revision: 4") || !strings.Contains(errs, `current description: "later"`) ||
		!strings.Contains(errs, "description revision: 2\nreplacement: "+strconv.QuoteToASCII(commentText)) {
		t.Errorf("replay: %q, %q, %v", c.checks, errs, c.posts)
	}
	c.removed(key)
}

func TestPREditStale(t *testing.T) {
	c := newCommentCLI(t)
	c.args = []string{prEdit, "acme/app", pullID}
	c.run(1, "denied", agree, c.args...)
	key := c.saved(prPending)
	for _, fault := range []string{"stale", ""} {
		_, errs := c.run(1, fault, agree, "retry", key)
		if !strings.Contains(errs, "stale intent") || !strings.Contains(errs, "outcome is unknown") || c.saved(prStopped) != key ||
			len(c.posts) != 2 || c.posts[0].intent != oldConsent || c.posts[1] != c.posts[0] || fault == "" && c.checks != "" {
			t.Fatalf("stale edit: %q, %q, %v", errs, c.checks, c.posts)
		}
	}
	if err := os.WriteFile(filepath.Join(c.dir, "comment"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, errs := c.run(0, "restored", agree, c.args...)
	if c.checks != "caller repo intent view " || !strings.Contains(errs, `current description: "restored"`) ||
		strings.Join(strings.Fields(out), " ") != "pull request: "+pullID+" version: "+approveVersion ||
		len(c.posts) != 3 || c.posts[2].key == key || c.posts[2].intent != newConsent {
		t.Fatalf("new edit: %q, %q, %v", out, errs, c.posts)
	}
	checkPRJSON(t, c.posts[2].body, map[string]any{"description": "", "description_revision": 2.0})
	c.removed(c.posts[2].key)
}

func TestPREditRefused(t *testing.T) {
	c := newCommentCLI(t)
	c.args = []string{prEdit, "acme/app", pullID}
	if _, errs := c.run(1, "wrong repo", agree, c.args...); strings.Contains(errs, "current description") || strings.Contains(errs, "Replacement file") || len(c.posts) != 0 {
		t.Fatalf("wrong repository: %q", errs)
	}
	_, errs := c.run(1, "revision limit", agree, c.args...)
	if !strings.Contains(errs, "current description revision: 2147483648") || strings.Contains(errs, "Replacement file") || len(c.posts) != 0 {
		t.Fatalf("uneditable revision: %q", errs)
	}
	for fault, reason := range map[string]string{"opener": "only the opener", "revision": "description has changed"} {
		_, errs := c.run(1, fault, agree, c.args...)
		if !strings.Contains(errs, reason) || strings.Contains(errs, "unknown") || len(c.posts) == 0 {
			t.Fatalf("%s: %q", fault, errs)
		}
		c.removed(c.posts[len(c.posts)-1].key)
	}
}

func TestPRClose(t *testing.T) {
	c := newCommentCLI(t)
	c.args = []string{prClose, "acme/app", pullID, approveVersion}
	_, errs := c.run(1, "version", agree, c.args...)
	if !strings.Contains(errs, "version has changed") || strings.Contains(errs, "unknown") || len(c.posts) != 1 {
		t.Fatalf("version conflict: %q", errs)
	}
	c.removed(c.posts[0].key)
	c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)
	c.run(1, "stale", agree, "retry", key)
	if c.saved(prStale) != key || len(c.posts) != 3 || c.posts[1].intent != oldConsent || c.posts[2] != c.posts[1] {
		t.Fatalf("stale close: %v", c.posts)
	}
	out, errs := c.run(0, "restored", agree, "retry", key, "--json")
	checkPRJSON(t, out, pullChangeResult(3, ""))
	want := commentPost{key, newConsent, `{"version_id":"` + approveVersion + `"}`}
	if !strings.Contains(errs, "Close this pull request?") || !strings.Contains(errs, "version: "+approveVersion) ||
		!strings.Contains(errs, "duplicate") || len(c.posts) != 4 || c.posts[3] != want {
		t.Errorf("reconfirmed close: %q, %v", errs, c.posts)
	}
	c.removed(key)
}
