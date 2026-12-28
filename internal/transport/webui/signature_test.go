package webui_test

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const signerID = "01JF000000000000000000000A"

func result(state storageapiv1.SignatureResultState, account string) storageapiv1.SignatureResult {
	r := storageapiv1.SignatureResult{State: state}
	if state == "verified" || state == "unknown_key" {
		fingerprint, algorithm := "SHA256:key", "ssh-ed25519"
		r.Fingerprint, r.Algorithm = &fingerprint, &algorithm
	}
	if account != "" {
		r.AccountId = &account
	}
	return r
}

func signed(c storageapiv1.Commit, state storageapiv1.SignatureResultState, account string) storageapiv1.Commit {
	r := result(state, account)
	c.Signature = &r
	return c
}

var label = regexp.MustCompile(`<button type="button" class="tag signature[^>]* popovertarget="([^"]*)">([^<]*)</button>\n<div class="popover" id="([^"]*)"`)

// labels returns the labels on a page in order, and checks that each opens its
// own popover.
func labels(t *testing.T, body string) string {
	t.Helper()
	found := label.FindAllStringSubmatch(body, -1)
	got, seen := make([]string, 0, len(found)), map[string]bool{}
	for _, m := range found {
		if m[1] != m[3] || seen[m[1]] {
			t.Errorf("a label for %q is followed by the popover %q", m[1], m[3])
		}
		seen[m[1]] = true
		got = append(got, m[2])
	}
	if n := strings.Count(body, " popovertarget="); n != len(got) {
		t.Errorf("%d labels, want %d", n, len(got))
	}
	return strings.Join(got, ", ")
}

// signedLog has a commit in every state.
func signedLog(account string) []storageapiv1.Commit {
	return []storageapiv1.Commit{
		signed(commit(1, "one"), "verified", account), signed(commit(2, "two"), "unknown_key", ""), signed(commit(3, "three"), "invalid", ""),
		signed(commit(4, "four"), "unsupported", ""), signed(commit(5, "five"), "unavailable", ""), signed(commit(6, "six"), "none", ""),
		signed(commit(7, "seven"), "a new state", ""), commit(8, "eight"),
	}
}

func TestSignatureLabels(t *testing.T) {
	s := newStorage()
	log := signedLog("")
	s.logs["acme/app "+oid(1)+" "] = log
	for _, c := range log {
		s.commits[c.Oid] = c
	}
	s.refs["acme/app"] = []string{mainRef, "refs/tags/v1", "refs/tags/v2", "refs/tags/v3", "refs/tags/v4"}
	s.tagResults = map[string]storageapiv1.SignatureResult{
		"refs/tags/v2": result("verified", ""), "refs/tags/v3": result("invalid", ""), "refs/tags/v4": result("unavailable", ""),
	}
	h := start(t, s)

	_, body := get(t, h, "/acme/app/commits/")
	if got := labels(t, body); got != "Signed, Unverified, Unverified, Unverified" {
		t.Errorf("history: %s", got)
	}
	contains(t, body, "<code>SHA256:key</code>", "<dd>ssh-ed25519</dd>", "The author isn't checked")
	if strings.Contains(body, "Signed by") || strings.Contains(body, "couldn&#39;t be checked") {
		t.Error("the history names a signer to an anonymous visitor or mentions an unavailable result")
	}

	_, body = get(t, h, "/acme/app/tags/")
	if got := labels(t, body); got != "Signed, Unverified" {
		t.Errorf("tags: %s", got)
	}
	contains(t, body, "isn&#39;t valid for this tag", "The tagger isn't checked")

	for i, want := range []string{
		"is registered to an account", "isn&#39;t registered", "isn&#39;t valid for this commit", "isn&#39;t supported",
		"<dt>Signature</dt><dd>The signature couldn&#39;t be checked.</dd>", "", "<dt>Signature</dt><dd>The signature couldn&#39;t be checked.</dd>", "",
	} {
		_, body := get(t, h, "/acme/app/commit/"+log[i].Oid)
		contains(t, body, want)
		if shown := strings.Contains(body, "<dt>Signature</dt>"); shown != (want != "") {
			t.Errorf("commit %d shows a signature: %v", i+1, shown)
		}
	}
}

// Storage that is too old or too busy for the tags still answers the refs.
func TestTagsWithoutSignatures(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		e := newAuthEnv(t)
		e.store.public.tagsStatus = status
		w, body := get(t, e.pod(e.auth), "/acme/app/tags/")
		if logged := strings.Contains(e.logs.String(), "read refs with their details"); w.Code != http.StatusOK || labels(t, body) != "" || logged != (status != http.StatusNotFound) {
			t.Errorf("tags answered with %d: page has status %d, logged: %v", status, w.Code, logged)
		}
		contains(t, body, "<bdi>v1</bdi>")
	}
}

func TestSignerHandles(t *testing.T) {
	e := newAuthEnv(t)
	s := e.store.private
	s.logs["acme/secret "+oid(1)+" "] = append(signedLog(signerID), signed(commit(9, "nine"), "verified", signerID), signed(commit(10, "ten"), "verified", "01JF000000000000000000000B"),
		signed(commit(11, "eleven"), "invalid", signerID))
	s.commits[oid(1)] = signedLog(signerID)[0]
	s.tagResults = map[string]storageapiv1.SignatureResult{"refs/tags/private-tag": result("verified", signerID)}
	var asked []string
	var fail error
	e.auth.LookupProfiles = func(_ context.Context, ids []string) (map[string]string, error) {
		asked = slices.Clone(ids)
		return map[string]string{signerID: "eve"}, fail
	}
	review := newReview()
	review.Changes.Commits[1] = signed(review.Changes.Commits[1], "verified", signerID)
	var err error
	p := newPullStore()
	p.details.VersionID = versionID
	e.auth.ReadReview = readReview(review, &err)
	pod, b := e.pullPod(p), browser{}
	e.signIn(t, b)

	for path, want := range map[string]string{
		"/acme/secret/commits/":         "Verified · eve, Unverified, Unverified, Unverified, Verified · eve, Signed, Unverified",
		"/acme/secret/tags/":            "Verified · eve",
		"/acme/secret/commit/" + oid(1): "Verified · eve",
		reviewPath:                      "Verified · eve",
	} {
		_, body := b.get(t, pod, path)
		if got := labels(t, body); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
		contains(t, body, "<dt>Signed by</dt><dd>eve</dd>")
		if strings.Contains(body, signerID) {
			t.Errorf("%s shows an account ID", path)
		}
	}
	_, _ = b.get(t, pod, "/acme/secret/commits/")
	if len(asked) != 2 {
		t.Errorf("asked for the handles of %v, want each account once", asked)
	}

	// Without the database, the page stays and only the handle is missing.
	fail = errors.New("database step failed")
	w, body := b.get(t, pod, "/acme/secret/tags/")
	if got := labels(t, body); w.Code != http.StatusOK || got != "Signed" || !strings.Contains(e.logs.String(), "handles of signers") {
		t.Errorf("during an outage: status %d, %s", w.Code, got)
	}

	// An anonymous visitor's page never asks.
	asked, fail = nil, nil
	e.store.public.logs["acme/app "+oid(1)+" "] = signedLog(signerID)
	_, body = get(t, pod, "/acme/app/commits/")
	if got := labels(t, body); !strings.HasPrefix(got, "Signed, ") || asked != nil {
		t.Errorf("anonymous: %s, asked for %v", got, asked)
	}
}
