package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
)

func TestPushCertFlags(t *testing.T) {
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	const file = "-push-cert-seed-file="
	const formats = "-push-cert-signatures="
	const allowed = formats + "rsa-sha2-512,ssh-mldsa44-ed25519"
	raw := strings.Repeat("\x00", 47) + "\n"
	seed := file + writeFile(t, "seed", raw)
	for _, args := range [][]string{
		{file},
		{seed},
		{allowed},
		{file, allowed},
		{seed, seed, allowed},
		{seed, allowed, allowed},
		{seed, formats},
		{seed, formats + "ssh-ed25519,"},
		{seed, formats + "ssh-rsa"},
		{seed, formats + "ssh-ed25519,ssh-ed25519"},
		{seed, formats + "ssh-mldsa87-p384"},
	} {
		if _, err := parseFlags(append(base, args...), io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: got %v, want usage error", args, err)
		}
	}
	for _, path := range []string{"missing", writeFile(t, "empty", ""), writeFile(t, "short", raw[:47]), writeFile(t, "long", raw+"\n")} {
		c := pushCertConfig{seedFile: path}
		if err := c.load(); err == nil || !strings.Contains(err.Error(), "-push-cert-seed-file") || c.seed != nil {
			t.Errorf("bad seed: %v", err)
		}
	}
	c, err := parseFlags(append(base, seed, allowed, "-required-ssh-algorithms=ssh-ed25519"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.pushCert.load(); err != nil || string(c.pushCert.seed) != raw || !slices.Equal(c.pushCert.formats, []string{"rsa-sha2-512", "ssh-mldsa44-ed25519"}) || !slices.Equal(c.requiredSSH, []string{"ssh-ed25519"}) {
		t.Fatalf("seed or format lists: %v", err)
	}
}

func TestPushCertSetup(t *testing.T) {
	st := fake.New(nil)
	key := sshsig.Key{Algorithm: "ssh-ed25519", Fingerprint: sshsig.Fingerprint{1}}
	s := signerkeystest.Register(t, st, fake.New(nil), key)
	f := authSetup{repo: s.Directory, signerKeys: s.Reader}
	checker := new(config).refChecker(&f).Signers
	pc := pushCertConfig{seed: make([]byte, 48), formats: []string{key.Algorithm}}
	var git smarthttp.Config
	pushCertConfig{}.configure(&git, &f, checker)
	pc.configure(&git, &authSetup{}, checker)
	if git.SignersReady != nil || git.OwnsSigner != nil || git.PushCertSeed != nil {
		t.Fatal("enabled without flags or an account directory")
	}
	pc.configure(&git, &f, checker)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if !git.SignersReady(ctx) || !git.OwnsSigner(ctx, s.AccountID, key) {
		t.Fatal("registered signer unavailable")
	}
	st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Fault: fake.Corrupt()})
	if git.SignersReady(ctx) || git.OwnsSigner(ctx, s.AccountID, key) {
		t.Fatal("trusted stale keys after registry failure")
	}
}

// Route the advertisement and the POST to separate pods with the same seed.
func TestPushCertificateGit(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("git needs ssh-keygen to sign a push")
	}
	h := emptyReviewHost(t)
	alice := bindAlice(t, h.b)
	pc := pushCertConfig{seed: bytes.Repeat([]byte{9}, 48), formats: []string{"ssh-ed25519"}}
	pod := func() http.Handler {
		var setup *authSetup
		var api storageapi.Config
		o := h.options(h.b, h.st)
		o.keep(&setup, &api)
		policyPod(t, h.idp, h.st, o)
		git := h.gitConfig(api)
		pc.configure(&git, setup, new(config).refChecker(setup).Signers)
		return smarthttp.New(git)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", pod())
	mux.Handle("POST /", pod())
	srv := httptest.NewServer(requestid.Middleware(mux))
	defer srv.Close()
	remote := srv.URL + "/acme/app.git"
	subject := authn.HumanSubject(h.idp.URL, "alice")
	tok, _ := accountToken(t, subject, time.Now(), "acme/app:write")
	g := gitWorkdir(t, tok)
	signer, encoded := sshTestSigner(t)
	g.must("init", "-q", "-b", "main")
	g.must("config", "gpg.format", "ssh")
	g.must("config", "user.signingkey", writeFile(t, "key", encoded))
	g.must("commit", "-q", "--allow-empty", "-m", "first")
	before := h.read()
	if _, err := g.run("push", "--signed", remote, "main"); err == nil || h.read().Version != before.Version {
		t.Fatal("signed push without a registry")
	}
	key := sshsig.Key{Algorithm: "ssh-ed25519", Fingerprint: sha256.Sum256(signer.PublicKey().Marshal())}
	check := func(updates int, signed bool) {
		t.Helper()
		entries := h.read().Manifest.GetEntries()
		_, entry, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
		if err != nil {
			t.Fatal(err)
		}
		c := entry.GetPush().GetCertificate()
		if len(entry.GetPush().GetUpdates()) != updates || entry.GetActorAccountId() != alice || entry.GetActor() != subject {
			t.Fatal("missing updates or wrong attribution")
		}
		if (c != nil) != signed || signed && (c.GetSignatureFormat() != key.Algorithm || !bytes.Equal(c.GetFingerprint(), key.Fingerprint[:])) {
			t.Fatalf("wrong certificate, signed = %t", signed)
		}
	}
	g.must("config", "push.gpgSign", "if-asked")
	g.must("push", remote, "HEAD:refs/heads/fallback")
	check(1, false)
	keys := h.b.signerKeys()
	if err := keys.Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := keys.Add(t.Context(), wal.Actor{Subject: subject, AccountID: alice}, alice, key, "push"); err != nil {
		t.Fatal(err)
	}
	g.must("commit", "-q", "--allow-empty", "-m", "next")
	g.must("push", "--signed", "--atomic", remote, "main", "HEAD:refs/heads/topic")
	check(2, true)
	g.must("push", remote, ":refs/heads/topic")
	check(1, true)
	g.must("push", "--no-signed", remote, "HEAD:refs/heads/topic")
	check(1, false)
}
