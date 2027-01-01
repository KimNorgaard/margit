//go:build e2e

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/pkg/api/signerproof"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// writeSignerKeys runs every signer-keys command of bin, and adds and removes a
// key of alice through the Storage API. It binds alice to an account in the
// directory that pinFile pins. The restored copy is from before the removal. It
// stops p, whose accounts are off, and returns the flags for the last pod.
func (e *env) writeSignerKeys(bin string, p *pod, x *external, pinFile string) []string {
	e.Helper()
	command := func(name string, args ...string) {
		all := append([]string{"signer-keys", name, "-trusted-key-ids=" + e.trusted, "-pin-file=" + pinFile}, args...)
		output(e.T, bin, e.storeArgs(all...)...)
	}
	command("init", "-confirm-fresh-install")
	accountID, tok := e.addPerson(bin, x, pinFile, "alice")
	key := newSSHKey(e.T)
	x.secrets = append(x.secrets, tok, string(key.Seed()))

	p.stop(e.T)
	flags := append(x.serveArgs(), x.archiveArgs()...)
	flags = append(flags, "-account-pin-file="+pinFile)
	p = e.serve(bin, flags...)
	line, proof := sshProof(e.T, key, accountID)
	c := client.New("http://"+p.addr, func(context.Context) (string, error) { return tok, nil }, http.DefaultClient)
	k, err := c.AddSignerKey(e.Context(), storageapiv1.AddSignerKeyRequest{PublicKey: line, Title: "laptop", Proof: proof})
	if err != nil {
		e.Fatalf("add a signer key: %v", err)
	}
	backup := e.object(signerkeys.Key)
	if _, err := c.RemoveSignerKey(e.Context(), k.Fingerprint); err != nil {
		e.Fatalf("remove the signer key: %v", err)
	}
	command("sign")

	// A running pod would refuse the lower generation of the copy.
	p.stop(e.T)
	path := filepath.Join(e.TempDir(), "signer-keys")
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		e.Fatal(err)
	}
	sum := sha256.Sum256(backup)
	command("restore", "-copy-file="+path, "-copy-sha256="+hex.EncodeToString(sum[:]), "-removed-fingerprints="+k.Fingerprint, "-confirm-stopped-pods")
	return flags
}

func (e *env) sshFlags(x *external) []string {
	e.Helper()
	host := newSSHKey(e.T)
	block, err := ssh.MarshalPrivateKey(host, "test")
	if err != nil {
		e.Fatal(err)
	}
	key := string(pem.EncodeToMemory(block))
	x.secrets = append(x.secrets, key, string(host.Seed()))
	return []string{
		"-ssh-listen=127.0.0.1:0", "-ssh-login-forge-url=https://forge.example.com",
		"-ssh-user-signatures=ssh-ed25519", "-ssh-host-key=" + e.tempFile("host", key),
	}
}

func newSSHKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// sshProof returns the public key of key, and the proof that `ssh-keygen -Y sign`
// would make for the account on a pod of serve. ssh-keygen itself refuses to run
// for a user without a passwd entry, as in the container of `just golden`.
func sshProof(t *testing.T, key ed25519.PrivateKey, accountID string) (line, proof string) {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := signerproof.Message(publicURL, accountID)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum512(msg)
	sig, err := signer.Sign(rand.Reader, append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{signerproof.Namespace, "", "sha512", digest[:]})...))
	if err != nil {
		t.Fatal(err)
	}
	b := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Version                   uint32
		PublicKey                 []byte
		Namespace, Reserved, Hash string
		Signature                 []byte
	}{1, signer.PublicKey().Marshal(), signerproof.Namespace, "", "sha512", ssh.Marshal(sig)})...)
	return string(ssh.MarshalAuthorizedKey(signer.PublicKey())),
		"-----BEGIN SSH SIGNATURE-----\n" + base64.StdEncoding.EncodeToString(b) + "\n-----END SSH SIGNATURE-----\n"
}
