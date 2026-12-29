package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func newMergeCLI(t *testing.T) *commentCLI {
	t.Helper()
	c := newCommentCLI(t)
	c.args = []string{prMerge, "acme/app", pullID, approveVersion}
	return c
}

func mergeResult(t *testing.T) map[string]any {
	t.Helper()
	pr := pullChangeResult(2, "updated")
	pr["state"], pr["independent_review_eligible"] = "merged", true
	v, ok := pr["version"].(map[string]any)
	if !ok {
		t.Error("fixture lacks version")
		return nil
	}
	v["merge_base_oid"] = v["target_oid"]
	return pr
}

func (c *commentCLI) answerMerge(w http.ResponseWriter) {
	switch c.fault {
	case "disabled":
		http.Error(w, "404 page not found", 404)
	case "awaiting":
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"message":"the merge is pending, so send the same request again later"}`)
	case "canceled":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"the merge was canceled, so a new merge needs a new Idempotency-Key"}`)
	case "pending":
		c.answerAssignment(w)
	case "unconfirmed":
		w.WriteHeader(409)
		_, _ = io.WriteString(w, `{"message":"storage doesn't confirm the registration of the version, so it can't be merged now"}`)
	case "unregistered":
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"message":"the version isn't registered in storage, so it can't be merged"}`)
	case "large":
		w.WriteHeader(422)
		_, _ = io.WriteString(w, `{"message":"the values of this merge are too large for storage"}`)
	default:
		writeTestJSON(w, mergeResult(c.t))
	}
}

func TestPRMergeRetry(t *testing.T) {
	c := newMergeCLI(t)
	out, errs := c.run(1, "disabled", agree, c.args...)
	key := c.saved(prPending)
	if out != "" || !strings.Contains(errs, "outcome is unknown") || !strings.Contains(errs, "move the target branch") ||
		!strings.Contains(errs, "pull request: "+pullID) || !strings.Contains(errs, "version: "+approveVersion) {
		t.Fatalf("disabled: %q, %q", out, errs)
	}
	out, errs = c.run(1, "awaiting", agree, "retry", key)
	if out != "" || !strings.Contains(errs, "outcome is unknown") || c.saved(prPending) != key {
		t.Fatalf("awaiting receipt: %q, %q", out, errs)
	}
	_, errs = c.run(1, "failed output", agree, "retry", key)
	if !strings.Contains(errs, "merge recorded") || strings.Contains(errs, "unknown") || c.saved(prPending) != key {
		t.Fatalf("failed output: %q", errs)
	}
	out, _ = c.run(0, "", agree, "retry", key, "--json")
	checkPRJSON(t, out, mergeResult(t))
	want := commentPost{key, oldConsent, `{"version_id":"` + approveVersion + `"}`}
	if len(c.posts) != 4 || c.posts[0] != want || c.posts[1] != want || c.posts[2] != want || c.posts[3] != want {
		t.Errorf("merge attempts: %v", c.posts)
	}
	c.removed(key)
}

func TestPRMergeCanceled(t *testing.T) {
	c := newMergeCLI(t)
	c.run(1, "awaiting", agree, c.args...)
	key := c.saved(prPending)
	// A failed report of the cancellation leaves only a local retry.
	c.run(1, "canceled", agree, "retry", key)
	if c.saved(prStopped) != key || len(c.posts) != 2 || c.posts[0] != c.posts[1] {
		t.Fatalf("cancel: %v", c.posts)
	}
	out, errs := c.run(1, "", agree, "retry", key)
	if out != "" || !strings.Contains(errs, "merge canceled") || !strings.Contains(errs, "restore") || strings.Contains(errs, "unknown") ||
		!strings.Contains(errs, "fresh confirmation and a new key") || c.checks != "" || len(c.posts) != 2 {
		t.Fatalf("cancel report: %q, %q, %v", out, errs, c.posts)
	}
	c.removed(key)
}

func TestPRMergeStale(t *testing.T) {
	c := newMergeCLI(t)
	c.run(1, "lost", agree, c.args...)
	key := c.saved(prPending)
	c.run(1, "stale", agree, "retry", key)
	if c.saved(prStale) != key || len(c.posts) != 2 || c.posts[0].intent != oldConsent || c.posts[1] != c.posts[0] {
		t.Fatalf("stale: %v", c.posts)
	}
	out, errs := c.run(0, "restored", agree, "retry", key)
	want := c.posts[0]
	want.intent = newConsent
	if strings.Join(strings.Fields(out), " ") != "pull request: "+pullID+" version: "+approveVersion ||
		!strings.Contains(errs, "duplicate") || !strings.Contains(errs, "move the target branch") ||
		c.checks != "caller repo intent " || len(c.posts) != 3 || c.posts[2] != want {
		t.Fatalf("reconfirmed: %q, %q, %v", out, errs, c.posts)
	}
	c.removed(key)
}

func TestPRMergeRefused(t *testing.T) {
	for _, tc := range []struct{ fault, reason string }{
		{"pending", "another merge is pending"},
		{"unconfirmed", "registration not confirmed"},
		{"reused", "idempotency key already used"},
		{"unregistered", "version is unregistered"},
		{"large", "merge is too large"},
	} {
		c := newMergeCLI(t)
		c.run(1, "lost", agree, c.args...)
		key := c.saved(prPending)
		for _, fault := range []string{tc.fault, ""} {
			out, errs := c.run(1, fault, agree, "retry", key)
			if out != "" || !strings.Contains(errs, tc.reason) || !strings.Contains(errs, "earlier outcome is unknown") ||
				!strings.Contains(errs, "fresh confirmation and a new key") ||
				c.saved(prStopped) != key || len(c.posts) != 2 || c.posts[0] != c.posts[1] || fault == "" && c.checks != "" {
				t.Fatalf("%s: %q, %q, %v", tc.fault, out, errs, c.posts)
			}
		}
	}
}
