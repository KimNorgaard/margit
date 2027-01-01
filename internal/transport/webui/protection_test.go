package webui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	protectionPath = "/settings/branch-protection"
	policyRevision = "01JREVS0000000000000000000"
)

var pinnedKey = "SHA256:" + strings.Repeat("A", 43)

// unprotected are the texts that only a readable policy without rules may give.
var unprotected = []string{"has ever been set", "The stored policy has no rules"}

func refPolicy(rules ...storageapiv1.RefPolicyRule) storageapiv1.RefPolicy {
	p := storageapiv1.RefPolicy{Revision: new(policyRevision), Rules: rules}
	for _, r := range rules {
		if r.RequiredSshSigners != nil {
			p.SshSignersVersion = new(int64(1))
		}
	}
	return p
}

func protectRef(ref string, approvals uint64) storageapiv1.RefPolicyRule {
	shown := strings.ToValidUTF8(ref, "\uFFFD")
	return storageapiv1.RefPolicyRule{Ref: &shown, RefRaw: []byte(ref), RequiredApprovals: &approvals}
}

func pinnedRef() storageapiv1.RefPolicyRule {
	r := protectRef("refs/heads/signed", 0)
	r.RequiredSshSigners = &[]storageapiv1.RequiredSSHSigner{{AccountId: "01JACCT0000000000000000000", Fingerprint: pinnedKey}}
	return r
}

func TestBranchProtection(t *testing.T) {
	s := newStorage()
	checked := protectRef("refs/heads/<script>\xff", 0)
	checked.RequiredChecks = &[]storageapiv1.RequiredCheck{{Context: "<img src=x>", Reporter: "serviceaccount:ci"}}
	s.policies = map[string]storageapiv1.RefPolicy{"acme/app": refPolicy(checked, protectRef(mainRef, 2))}
	h := start(t, s)

	w, body := get(t, h, "/acme/app"+protectionPath)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d:\n%s", w.Code, body)
	}
	contains(
		t, body, policyRevision, mainRef, "<dd>2</dd>", "serviceaccount:ci", "&lt;img src=x&gt;",
		`&#34;refs/heads/&lt;script&gt;\xff&#34;`, "replaces the whole policy", "Create the branch before",
	)
	contains(t, repoTabs(body), `<a href="/acme/app`+protectionPath+`" aria-current="page">Settings</a>`)
	for _, bad := range []string{"<script", "<img src=x", "<form", "<button"} {
		if _, content, _ := strings.Cut(body, "<main>"); strings.Contains(content, bad) {
			t.Errorf("%q in:\n%s", bad, content)
		}
	}
	if len(s.requests) != 1 || s.requests[0].URL.Path != "/-/api/v1/repos/acme/app/ref-policy" {
		t.Errorf("%d storage requests, want only the policy's", len(s.requests))
	}

	if w, body := get(t, h, "/acme/empty"+protectionPath); w.Code != http.StatusOK || !strings.Contains(body, unprotected[0]) {
		t.Errorf("never set: status %d\n%s", w.Code, body)
	}
	if w, _ := do(t, h, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/acme/app"+protectionPath, nil)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", w.Code)
	}
}

// The class path keeps the browser from collapsing spaces in a row.
func TestBranchProtectionSpaces(t *testing.T) {
	s := newStorage()
	checked := protectRef(mainRef, 0)
	checked.RequiredChecks = &[]storageapiv1.RequiredCheck{{Context: "ci  build", Reporter: "serviceaccount:ci"}}
	s.policies = map[string]storageapiv1.RefPolicy{"acme/app": refPolicy(checked)}

	w, body := get(t, start(t, s), "/acme/app"+protectionPath)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d:\n%s", w.Code, body)
	}
	contains(t, body, `<bdi class="path">ci  build</bdi> <code class="path">&#34;ci  build&#34;</code>`)
}

func TestBranchProtectionErrors(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusForbidden:           http.StatusNotFound,
		http.StatusNotFound:            http.StatusNotFound,
		http.StatusTooManyRequests:     http.StatusServiceUnavailable,
		http.StatusServiceUnavailable:  http.StatusServiceUnavailable,
		http.StatusInternalServerError: http.StatusBadGateway,
	} {
		s := newStorage()
		s.policyStatus = status
		w, body := get(t, start(t, s), "/acme/app"+protectionPath)
		if w.Code != want {
			t.Errorf("storage %d: status %d, want %d", status, w.Code, want)
		}
		for _, bad := range append([]string{"storage detail"}, unprotected...) {
			if strings.Contains(body, bad) {
				t.Errorf("storage %d: %q in:\n%s", status, bad, body)
			}
		}
	}

	// A policy that the client can't read in full isn't shown as one without rules.
	s := newStorage()
	s.policies = map[string]storageapiv1.RefPolicy{"acme/app": {Rules: []storageapiv1.RefPolicyRule{}}}
	h := start(t, s)
	w, body := get(t, h, "/acme/app"+protectionPath)
	if w.Code != http.StatusBadGateway || strings.Contains(body, unprotected[0]) || strings.Contains(body, unprotected[1]) {
		t.Errorf("incomplete policy: status %d\n%s", w.Code, body)
	}

	_, missing := get(t, h, "/acme/missing")
	for _, target := range []string{"/acme/missing" + protectionPath, "/acme/secret" + protectionPath} {
		if w, body := get(t, h, target); w.Code != http.StatusNotFound || body != missing {
			t.Errorf("%s: status %d, want the page of a missing repository:\n%s", target, w.Code, body)
		}
	}
}

func TestBranchProtectionAccess(t *testing.T) {
	e := newAuthEnv(t)
	policies := map[string]storageapiv1.RefPolicy{
		"acme/app": refPolicy(pinnedRef()), "acme/secret": refPolicy(protectRef(mainRef, 1)),
	}
	e.store.public.policies, e.store.private.policies = policies, policies

	// A public repository hides only a pinned policy from visitors who aren't signed in.
	w, body := (browser{}).get(t, e.pods[0], "/acme/app"+protectionPath)
	if w.Code != http.StatusUnauthorized || strings.Contains(body, pinnedKey) {
		t.Errorf("anonymous, pinned: status %d\n%s", w.Code, body)
	}
	contains(t, body, "Sign-in required", "SSH signing keys", ">sign in</a>")
	w, body = (browser{}).get(t, e.pods[0], "/acme/secret"+protectionPath)
	if w.Code != http.StatusNotFound || strings.Contains(body, "SSH signing keys") {
		t.Errorf("anonymous, private: status %d\n%s", w.Code, body)
	}

	b := browser{}
	e.signIn(t, b)
	e.store.calls, e.store.public.requests = nil, nil
	for target, want := range map[string]string{"/acme/app": pinnedKey, "/acme/secret": "<dd>1</dd>"} {
		w, body := b.get(t, e.pods[0], target+protectionPath)
		if w.Code != http.StatusOK {
			t.Errorf("%s: status %d", target, w.Code)
		}
		contains(t, body, want)
	}
	for _, call := range e.store.calls {
		if call != "/-/sessions/token" {
			t.Errorf("session request %s, want only the read token", call)
		}
	}
	if n := len(e.store.public.requests); n != 0 {
		t.Errorf("%d anonymous requests", n)
	}

	e.store.tokenRevoked = true
	w, body = b.get(t, e.pods[0], "/acme/app"+protectionPath)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("revoked: status %d", w.Code)
	}
	contains(t, body, "Session ended")
}
