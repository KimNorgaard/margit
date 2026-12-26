package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	keyFingerprint = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	aliceKey       = `{"fingerprint":"` + keyFingerprint + `","algorithm":"ssh-ed25519","title":"lap\u001btop","added_at":"2026-12-23T12:01:00Z","removed_at":null}`
	removedKey     = `{"fingerprint":"` + keyFingerprint + `","algorithm":"ssh-ed25519","title":"old","added_at":"2026-12-23T12:01:00Z","removed_at":"2026-12-24T12:01:00Z"}`
)

func TestSignerKeyList(t *testing.T) {
	code, stdout, stderr, reqs := accountCLI(t, 200, `{"signer_keys":[`+aliceKey+`,`+removedKey+`]}`, "signer-key", "list")
	want := "FINGERPRINT                                         ALGORITHM    ADDED                 REMOVED               TITLE\n" +
		keyFingerprint + "  ssh-ed25519  2026-12-23T12:01:00Z                        laptop\n" +
		keyFingerprint + "  ssh-ed25519  2026-12-23T12:01:00Z  2026-12-24T12:01:00Z  old\n"
	if code != 0 || stdout != want || stderr != "" || len(reqs) != 1 || reqs[0] != "GET /-/api/v1/signer-keys " {
		t.Errorf("got %d\n%s%s%q", code, stdout, stderr, reqs)
	}
	if code, stdout, _, _ := accountCLI(t, 200, `{"signer_keys":[]}`, "signer-key", "list", "--json"); code != 0 || stdout != `{"signer_keys":[]}`+"\n" {
		t.Errorf("--json: %d, %q", code, stdout)
	}
	if code, _, stderr, _ := accountCLI(t, 503, `{"message":"signer keys are unavailable"}`, "signer-key", "list"); code != 1 || !strings.Contains(stderr, "signer keys are unavailable") {
		t.Errorf("503: %d, %q", code, stderr)
	}
}

func TestSignerKeyRemove(t *testing.T) {
	code, stdout, _, reqs := accountCLI(t, 200, removedKey, "signer-key", "remove", keyFingerprint)
	if code != 0 || !strings.Contains(stdout, "removed:      2026-12-24T12:01:00Z\n") || len(reqs) != 1 || reqs[0] != "DELETE /-/api/v1/signer-keys/"+strings.Repeat("A", 43)+" " {
		t.Errorf("got %d\n%s%q", code, stdout, reqs)
	}
	for _, f := range []string{"", strings.Repeat("A", 43), "SHA256:AAAA", "SHA256:../../caller", "MD5:" + strings.Repeat("A", 43)} {
		if code, _, _, reqs := accountCLI(t, 200, removedKey, "signer-key", "remove", f); code != 2 || len(reqs) != 0 {
			t.Errorf("%q: exit code %d after %q, want 2 and no request", f, code, reqs)
		}
	}
	if code, _, stderr, _ := accountCLI(t, 404, `{"message":"signer key not found"}`, "signer-key", "remove", keyFingerprint); code != 1 || !strings.Contains(stderr, "not found") {
		t.Errorf("404: %d, %q", code, stderr)
	}
}

// signerServer is a storage pod with one signed-in caller.
type signerServer struct {
	caller string
	added  []storageapiv1.AddSignerKeyRequest
}

func (s *signerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/-/api/v1/caller" {
		_, _ = w.Write([]byte(s.caller))
		return
	}
	var req storageapiv1.AddSignerKeyRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	s.added = append(s.added, req)
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(aliceKey))
}

func TestSignerKeyAdd(t *testing.T) {
	const caller = `{"subject":"` + aliceSubject + `","kind":"human","account_id":"` + aliceAccount + `"}`
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("the margit-store image has no ssh-keygen")
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "id key")
	if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "alice's laptop", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	s := &signerServer{caller: caller}
	srv := httptest.NewServer(s)
	defer srv.Close()
	vars := map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}

	for i, args := range [][]string{{key}, {key + ".pub"}, {key, "--title", "desk"}, {key, "--title", ""}} {
		code, stdout, stderr := runIn(t, dir, vars, append([]string{"signer-key", "add"}, args...)...)
		if code != 0 || !strings.Contains(stdout, keyFingerprint) || !strings.HasPrefix(stderr, "Everyone who is signed in") {
			t.Fatalf("%q: %d\n%s%s", args, code, stdout, stderr)
		}
		req := s.added[i]
		if want := []string{"alice's laptop", "alice's laptop", "desk", ""}[i]; req.Title != want || req.PublicKey != strings.TrimSpace(string(pub)) {
			t.Errorf("%q: title %q, want %q, key %q", args, req.Title, want, req.PublicKey)
		}

		// ssh-keygen accepts the proof for this server and account.
		sig := filepath.Join(dir, "proof.sig")
		if err := os.WriteFile(sig, []byte(req.Proof), 0o600); err != nil {
			t.Fatal(err)
		}
		check := exec.CommandContext(t.Context(), "ssh-keygen", "-Y", "check-novalidate", "-n", "margit-signer-key", "-s", sig)
		check.Stdin = strings.NewReader("margit-signer-key-v1\n" + srv.URL + "\n" + aliceAccount + "\n")
		if out, err := check.CombinedOutput(); err != nil {
			t.Errorf("%q: proof: %v: %s", args, err, out)
		}
	}

	// Nothing is added without an account, a public key or a private key.
	n := len(s.added)
	if err := os.WriteFile(filepath.Join(dir, "lone.pub"), pub, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.pub"), make([]byte, maxPublicKey+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for arg, want := range map[string]string{"missing": "public key", "big": "too large", "lone": "ssh-keygen"} {
		if code, _, stderr := runIn(t, dir, vars, "signer-key", "add", filepath.Join(dir, arg)); code != 1 || !strings.Contains(stderr, want) {
			t.Errorf("%s: %d, %q, want %q", arg, code, stderr, want)
		}
	}
	s.caller = `{"subject":"serviceaccount:ci","kind":"service","account_id":null}`
	if code, _, stderr := runIn(t, dir, vars, "signer-key", "add", key); code != 1 || !strings.Contains(stderr, "no account") {
		t.Errorf("no account: %d, %q", code, stderr)
	}
	if len(s.added) != n {
		t.Error("a refused key was sent")
	}
}
