package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const refreshFrom = "01JF0000000000000000000002"

func newOpenCLI(t *testing.T, command string) *commentCLI {
	t.Helper()
	c := newCommentCLI(t)
	c.args = []string{command, "acme/app", "--title", pullTitle, "--source-ref", pullRef, "--target-ref", approveTarget}
	if command == prRefresh {
		c.args = []string{command, "acme/app", pullID, refreshFrom}
	}
	return c
}

func openResult(edited bool) map[string]any {
	pr := pullItem(pullID)
	pr["state"], pr["description"] = "open", ""
	if edited {
		pr["description"], pr["description_revision"], pr["description_edited_at"] = "changed since", 2.0, forgeExpires
	}
	return pr
}

func (c *commentCLI) answerOpenRefresh(w http.ResponseWriter) {
	switch c.fault {
	case "comparison":
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"message":"these branches can't be compared"}`)
	case "original":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"another login of this account started the request, and only that login can finish it"}`)
	case "registration":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"storage refused to register the version, so a new request needs a new Idempotency-Key"}`)
	case "superseded":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the pull request was closed, merged or refreshed before the new version was published"}`)
	case "version":
		c.answerPullChange(w)
	default:
		w.WriteHeader(201)
		writeTestJSON(w, openResult(c.fault == "edited"))
	}
}

func TestPROpen(t *testing.T) {
	c := newOpenCLI(t, prOpen)
	for _, args := range [][]string{c.args[:6], append(c.args, "--description-file", ""), append(c.args, "--source-ref", approveTarget)} {
		if _, errs := c.run(2, "", agree, args...); strings.Contains(errs, "to confirm") || len(c.posts) != 0 {
			t.Fatalf("invalid open: %q, %v", errs, c.posts)
		}
	}
	out, errs := c.run(0, "", agree, c.args...)
	if strings.Join(strings.Fields(out), " ") != "pull request: "+pullID+" version: "+approveVersion ||
		c.checks != "caller repo intent " || len(c.posts) != 1 || strings.Contains(errs, "pull request: ") || !strings.Contains(errs, `description: ""`) {
		t.Fatalf("open: %q, %q, %v", out, errs, c.posts)
	}
	checkPRJSON(t, c.posts[0].body, map[string]any{"title": pullTitle, "source_ref": pullRef, "target_ref": approveTarget})
	c.removed(c.posts[0].key)
}

func TestPROpenRetry(t *testing.T) {
	c := newOpenCLI(t, prOpen)
	path := filepath.Join(c.dir, "comment")
	c.run(1, "lost", agree, append(c.args, "--description-file", path)...)
	key := c.saved(prPending)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	out, errs := c.run(0, "edited", agree, "retry", key, "--json")
	checkPRJSON(t, out, openResult(true))
	if len(c.posts) != 2 || c.posts[0].key != key || c.posts[0].intent != oldConsent || c.posts[1] != c.posts[0] || strings.ContainsAny(errs, "\x1b\u202e") {
		t.Fatalf("open replay: %q, %v", errs, c.posts)
	}
	checkPRJSON(t, c.posts[0].body, map[string]any{"title": pullTitle, "source_ref": pullRef, "target_ref": approveTarget, "description": commentText})
	for _, s := range []string{
		"Open this pull request?", "title: " + strconv.QuoteToASCII(pullTitle),
		"source ref: " + strconv.QuoteToASCII(pullRef), "target ref: " + strconv.QuoteToASCII(approveTarget),
		"description: " + strconv.QuoteToASCII(commentText),
	} {
		if !strings.Contains(errs, s) {
			t.Errorf("missing %q in %q", s, errs)
		}
	}
	c.removed(key)
}

func TestPRRefresh(t *testing.T) {
	c := newOpenCLI(t, prRefresh)
	_, errs := c.run(1, "version", agree, c.args...)
	if !strings.Contains(errs, "version has changed") || strings.Contains(errs, "unknown") || len(c.posts) != 1 {
		t.Fatalf("version conflict: %q", errs)
	}
	c.removed(c.posts[0].key)
	out, errs := c.run(0, "", agree, append(c.args, "--json")...)
	checkPRJSON(t, out, openResult(false))
	if len(c.posts) != 2 || c.posts[1].body != `{"version_id":"`+refreshFrom+`"}` ||
		!strings.Contains(errs, "Refresh this pull request?") || !strings.Contains(errs, "pull request: "+pullID) || !strings.Contains(errs, "version: "+refreshFrom) {
		t.Fatalf("refresh: %q, %v", errs, c.posts)
	}
	c.removed(c.posts[1].key)
}

func TestPROpenRefreshRegistration(t *testing.T) {
	for _, tc := range []struct{ command, fault, reason string }{
		{prOpen, "registration", "registration refused"},
		{prRefresh, "registration", "registration refused"},
		{prRefresh, "superseded", "refresh superseded"},
	} {
		c := newOpenCLI(t, tc.command)
		_, errs := c.run(1, "comparison", agree, c.args...)
		key := c.saved(prPending)
		if !strings.Contains(errs, "outcome is unknown") {
			t.Fatalf("comparison: %q", errs)
		}
		_, errs = c.run(1, "original", agree, "retry", key)
		if !strings.Contains(errs, "original login") || !strings.Contains(errs, "outcome is unknown") || c.saved(prPending) != key {
			t.Fatalf("login: %q", errs)
		}
		// The refusal settles the key, even if reporting it on stderr fails.
		c.run(1, tc.fault, agree, "retry", key)
		if c.saved(prStopped) != key || len(c.posts) != 3 || c.posts[1] != c.posts[0] || c.posts[2] != c.posts[0] {
			t.Fatalf("%s: %v", tc.fault, c.posts)
		}
		out, errs := c.run(1, "", agree, "retry", key)
		if out != "" || !strings.Contains(errs, tc.reason) || !strings.Contains(errs, "restore") || strings.Contains(errs, "unknown") ||
			c.checks != "" || len(c.posts) != 3 {
			t.Fatalf("%s: %q, %q, %v", tc.fault, out, errs, c.posts)
		}
		c.removed(key)
	}
}
