// Package signerkeystest registers real SSH keys in test account directories.
package signerkeystest

import (
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
)

// Issuer is the test account directory's issuer.
const Issuer = "https://idp.example"

// Signer owns one key. Reader is another pod, so a change made through Keys
// cannot invalidate the reader's cache.
type Signer struct {
	Directory    *accounts.Repository
	Keys, Reader *signerkeys.Repository
	Operator     wal.Actor
	AccountID    string
}

// Register creates an active account with a registered signing key.
func Register(t *testing.T, live, backup waltest.Store, key sshsig.Key) Signer {
	t.Helper()
	v := signingtest.Verifier(t, live)
	cfg := accounts.Config{
		DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 1,
		Issuer: Issuer, BrowserClientID: "browser", CLIClientID: "cli",
	}
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: backup, Verifier: v, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := accounts.NewV2(accounts.Options{Store: live, Signer: signingtest.Signer(), Verifier: v, Archive: archive, Config: cfg, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	op := wal.Actor{Subject: "serviceaccount:ops", TokenID: ulid.New(time.Now()), RequestID: ulid.New(time.Now())}
	if _, err := dir.Initialize(t.Context(), op); err != nil {
		t.Fatal(err)
	}
	alice, err := dir.GetOrBind(t.Context(), op, Issuer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	o := signerkeys.Options{
		Store: live, Signer: signingtest.Signer(), Verifier: v, DirectoryID: cfg.DirectoryID,
		Audit: audit.NewWriter(live, signingtest.Signer(), time.Now), Now: time.Now,
	}
	keys := signerkeys.New(o)
	if err := keys.Initialize(t.Context(), op); err != nil {
		t.Fatal(err)
	}
	if _, _, err := keys.Add(t.Context(), op, alice, key, "first"); err != nil {
		t.Fatal(err)
	}
	return Signer{dir, keys, signerkeys.New(o), op, alice}
}

// Suspend suspends the account without removing the key.
func (s Signer) Suspend(t *testing.T) {
	t.Helper()
	if _, err := accounts.NewAdministrator(s.Directory).Suspend(t.Context(), s.Operator, authn.HumanSubject(Issuer, "alice")); err != nil {
		t.Fatal(err)
	}
}

// GenerateKey returns a temporary RSA private key path for Git and its public key.
func GenerateKey(t *testing.T) (string, sshsig.Key) {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("git needs ssh-keygen to sign commits")
	}
	const name = "signer"
	dir := t.TempDir()
	gen := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "rsa", "-b", "2048", "-N", "", "-f", name)
	gen.Dir = dir
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	read := exec.CommandContext(t.Context(), "ssh-keygen", "-y", "-f", name)
	read.Dir = dir
	pub, err := read.Output()
	if err != nil {
		t.Fatal(err)
	}
	key, err := sshsig.ParseKey(string(pub))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, name), key
}
