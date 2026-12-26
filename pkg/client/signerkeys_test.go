package client

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestSignerKeys(t *testing.T) {
	const (
		fingerprint = "SHA256:++++/////wAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		key         = `{"fingerprint":"` + fingerprint + `","algorithm":"ssh-ed25519","title":"laptop","added_at":"2026-01-02T03:04:05Z","removed_at":null}`
	)
	c, rec, _ := serve(t, http.StatusOK, `{"signer_keys":[`+key+`]}`, nil)
	l, err := c.ListSignerKeys(t.Context())
	if err != nil || len(l.SignerKeys) != 1 || l.SignerKeys[0].Fingerprint != fingerprint || rec.method != http.MethodGet || rec.path != signerKeysPath {
		t.Errorf("list: got %+v, %v from %s %s", l, err, rec.method, rec.path)
	}

	c, rec, _ = serve(t, http.StatusCreated, key, nil)
	k, err := c.AddSignerKey(t.Context(), storageapiv1.AddSignerKeyRequest{PublicKey: "a b", Title: "laptop", Proof: "p"})
	if err != nil || k.Title != "laptop" || rec.method != http.MethodPost || rec.path != signerKeysPath || !strings.Contains(rec.body, `"proof":"p"`) {
		t.Errorf("add: got %+v, %v from %s %s %s", k, err, rec.method, rec.path, rec.body)
	}

	c, rec, n := serve(t, http.StatusOK, key, nil)
	if _, err := c.RemoveSignerKey(t.Context(), fingerprint); err != nil || rec.method != http.MethodDelete || rec.path != signerKeysPath+"/----_____wAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Errorf("remove: %v from %s %s", err, rec.method, rec.path)
	}
	for _, bad := range []string{"", fingerprint[7:], "SHA256:", "SHA256:../../orgs", fingerprint + "A"} {
		if _, err := c.RemoveSignerKey(t.Context(), bad); !errors.Is(err, ErrName) {
			t.Errorf("remove %q: %v, want ErrName", bad, err)
		}
	}
	if n.Load() != 1 {
		t.Errorf("%d requests, want none for a malformed fingerprint", n.Load())
	}
}
