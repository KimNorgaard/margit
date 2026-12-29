package main

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

const assignmentHandle = "-reviewer_7"

func assignmentCLI(t *testing.T, command string) *commentCLI {
	t.Helper()
	c := newCommentCLI(t)
	c.args = []string{command, "acme/app", pullID, "--", assignmentHandle}
	return c
}

func (c *commentCLI) checkAssignment(r *http.Request) {
	method, path := http.MethodPost, pullPath+"/"+pullID+"/reviewers"
	if c.args[0] == prUnassign {
		method, path = http.MethodDelete, path+"/"+assignmentHandle
	}
	if r.Method != method || r.RequestURI != path {
		c.t.Errorf("got %s %s, want %s %s", r.Method, r.RequestURI, method, path)
	}
}

func (c *commentCLI) answerAssignment(w http.ResponseWriter) {
	switch c.fault {
	case "missing":
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"message":"sensitive detail"}`)
	case "pending":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"a merge of the pull request is pending"}`)
	case "closed":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the pull request is closed"}`)
	case "merged":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the pull request is already merged"}`)
	case "unavailable":
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"message":"nobody with this handle can be assigned"}`)
	case "wrong":
		_, _ = io.WriteString(w, `{"handle":"private-reviewer"}`)
	default:
		if c.args[0] == prUnassign {
			w.WriteHeader(204)
			return
		}
		if c.fault != "already" {
			w.WriteHeader(201)
		}
		writeTestJSON(w, map[string]string{"handle": assignmentHandle})
	}
}

func TestPRAssignment(t *testing.T) {
	for _, tc := range []struct{ command, fault, question, label, body string }{
		{prAssign, "", "Assign this reviewer?", "assigned", `{"handle":"-reviewer_7"}`},
		{prAssign, "already", "Assign this reviewer?", "already assigned", `{"handle":"-reviewer_7"}`},
		{prUnassign, "", "Remove this reviewer?", "unassigned", "{}"},
	} {
		c := assignmentCLI(t, tc.command)
		out, errs := c.run(0, tc.fault, agree, c.args...)
		if out != tc.label+":  \"-reviewer_7\"\n" || !strings.Contains(errs, tc.question) || !strings.Contains(errs, `"-reviewer_7"`) ||
			c.checks != "caller repo intent " || len(c.posts) != 1 || c.posts[0].body != tc.body {
			t.Fatalf("%s: %q, %q, %v", tc.label, out, errs, c.posts)
		}
		c.removed(c.posts[0].key)
	}
}

func TestPRAssignmentRetry(t *testing.T) {
	for _, command := range []string{prAssign, prUnassign} {
		c := assignmentCLI(t, command)
		c.run(1, "lost", agree, c.args...)
		key := c.saved(prPending)
		c.run(1, "stale", agree, "retry", key)
		if len(c.posts) != 2 || c.posts[0].key != key || c.posts[0].intent != oldConsent || c.posts[1] != c.posts[0] || c.saved(prStale) != key {
			t.Fatalf("%s retry: %v", command, c.posts)
		}
		out, errs := c.run(0, "restored", agree, "retry", key, "--json")
		var result any
		if command == prAssign {
			result = map[string]any{"handle": assignmentHandle}
		}
		checkPRJSON(t, out, result)
		want := c.posts[0]
		want.intent = newConsent
		if !strings.Contains(errs, `"-reviewer_7"`) || !strings.Contains(errs, "outcome is unknown") || len(c.posts) != 3 || c.posts[2] != want {
			t.Errorf("%s reconfirmed: %q, %v", command, errs, c.posts)
		}
		c.removed(key)
	}
}

func TestPRAssignmentRefusals(t *testing.T) {
	for _, tc := range []struct{ command, pending, stop, reason string }{
		{prAssign, "pending", "closed", "pull request was closed"},
		{prUnassign, "pending", "merged", "pull request was merged"},
		{prUnassign, "missing", "closed", "pull request was closed"},
		{prAssign, "wrong", "unavailable", "reviewer unavailable"},
		{prUnassign, "wrong", "merged", "pull request was merged"},
	} {
		c := assignmentCLI(t, tc.command)
		out, errs := c.run(1, tc.pending, agree, c.args...)
		key := c.saved(prPending)
		if out != "" || strings.Contains(errs, "private-reviewer") || !strings.Contains(errs, "outcome is unknown") ||
			(tc.pending == "pending") != strings.Contains(errs, "merge is pending") {
			t.Fatalf("%s: %q, %q", tc.pending, out, errs)
		}
		for _, fault := range []string{tc.stop, ""} {
			out, errs = c.run(1, fault, agree, "retry", key)
			if out != "" || !strings.Contains(errs, tc.reason) || !strings.Contains(errs, "earlier outcome is unknown") ||
				c.saved(prStopped) != key || len(c.posts) != 2 || c.posts[1] != c.posts[0] || fault == "" && c.checks != "" {
				t.Fatalf("%s stopped: %q, %q, %v", tc.stop, out, errs, c.posts)
			}
		}
	}
}

func TestPRAssignmentInvalid(t *testing.T) {
	for _, command := range []string{prAssign, prUnassign} {
		c := assignmentCLI(t, command)
		for _, handle := range []string{"Alice", "a/b"} {
			out, errs := c.run(2, "", agree, command, "acme/app", pullID, handle)
			if files, err := filepath.Glob(c.path("*")); err != nil || len(files) != 0 || out != "" || strings.Contains(errs, "to confirm") || len(c.posts) != 0 {
				t.Errorf("%s %s: %q, %q, %q", command, handle, out, errs, c.checks)
			}
		}
	}
}
