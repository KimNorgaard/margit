package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/signerproof"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// noFingerprint is a valid fingerprint of no key.
var noFingerprint = "SHA256:" + strings.Repeat("A", 43)

// signerKeysArgs returns valid arguments of a signer-keys command, which reach
// for a store that isn't there, with extra appended.
func signerKeysArgs(t *testing.T, command string, extra ...string) []string {
	t.Helper()
	pin := formatPin(accounts.Config{
		DirectoryID: "01JF000000000000000000000D", Epoch: "01JF000000000000000000000E", StartGeneration: 1,
		Issuer: "https://idp.example.com", BrowserClientID: "browser", CLIClientID: "cli",
	})
	args := []string{
		"signer-keys", command, "-store=s3", "-bucket=live", "-s3-endpoint=http://127.0.0.1:1", "-signing-key-dir=" + keyDir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-pin-file=" + writeFile(t, "pin", pin),
	}
	switch command {
	case "init":
		args = append(args, "-confirm-fresh-install")
	case "restore":
		args = append(args, "-copy-file="+writeFile(t, "copy", "x"), "-copy-sha256="+strings.Repeat("a", 64), "-confirm-stopped-pods", "-removed-fingerprints="+noFingerprint+","+noFingerprint)
	}
	return append(args, extra...)
}

func TestSignerKeysUsage(t *testing.T) {
	isolate(t)
	for name, args := range map[string][]string{
		"no command":            {"signer-keys"},
		"unknown command":       {"signer-keys", "delete"},
		"login revoke":          signerKeysArgs(t, "revoke", noFingerprint),
		"login exempt":          signerKeysArgs(t, "exempt", noFingerprint),
		"unknown flag":          signerKeysArgs(t, "sign", "-force"),
		"argument":              signerKeysArgs(t, "sign", "x"),
		"no bucket":             signerKeysArgs(t, "sign", "-bucket="),
		"no key dir":            signerKeysArgs(t, "sign", "-signing-key-dir="),
		"no trusted keys":       signerKeysArgs(t, "sign", "-trusted-key-ids="),
		"no pin":                signerKeysArgs(t, "sign", "-pin-file="),
		"init unconfirmed":      signerKeysArgs(t, "init", "-confirm-fresh-install=false"),
		"sign confirms":         signerKeysArgs(t, "sign", "-confirm-fresh-install"),
		"restore without copy":  signerKeysArgs(t, "restore", "-copy-file="),
		"restore without sum":   signerKeysArgs(t, "restore", "-copy-sha256="),
		"short sum":             signerKeysArgs(t, "restore", "-copy-sha256=ab"),
		"long sum":              signerKeysArgs(t, "restore", "-copy-sha256="+strings.Repeat("a", 66)),
		"sum isn't hex":         signerKeysArgs(t, "restore", "-copy-sha256="+strings.Repeat("g", 64)),
		"pods may run":          signerKeysArgs(t, "restore", "-confirm-stopped-pods=false"),
		"nothing on removals":   signerKeysArgs(t, "restore", "-removed-fingerprints="),
		"removals contradicted": signerKeysArgs(t, "restore", "-confirm-none-removed"),
		"no prefix":             signerKeysArgs(t, "restore", "-removed-fingerprints="+strings.Repeat("A", 43)),
		"short fingerprint":     signerKeysArgs(t, "restore", "-removed-fingerprints=SHA256:AAAA"),
		"empty fingerprint":     signerKeysArgs(t, "restore", "-removed-fingerprints="+noFingerprint+","),
	} {
		if err := run(t.Context(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: run = %v, want errUsage", name, err)
		}
	}
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"untrusted key": {signerKeysArgs(t, "sign", "-trusted-key-ids="+strings.Repeat("a", 96)), "isn't in -trusted-key-ids"},
		"missing pin":   {signerKeysArgs(t, "sign", "-pin-file="+filepath.Join(t.TempDir(), "x")), "-pin-file"},
		"missing copy":  {signerKeysArgs(t, "restore", "-copy-file="+filepath.Join(t.TempDir(), "x")), "-copy-file"},
		"wrong sum":     {signerKeysArgs(t, "restore"), "another SHA-256 digest"},
	} {
		if err := run(t.Context(), tt.args, io.Discard, io.Discard); err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: run = %v, want %q", name, err, tt.want)
		}
	}

	c, err := parseSignerKeys("signer-keys", "restore", signerKeysArgs(t, "restore", "-removed-fingerprints=", "-confirm-none-removed")[2:], io.Discard)
	if err != nil || len(c.removed) != 0 {
		t.Errorf("nothing removed: %v, %v", c.removed, err)
	}
}

// The three commands run against the bucket of a deployment.
func TestSignerKeysCommands(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	change := func(command string, c signerKeysConfig, backup []byte) (string, error) {
		var stderr strings.Builder
		err := b.changeSignerKeys(t.Context(), command, c, backup, &stderr)
		return stderr.String(), err
	}
	if _, err := change("sign", signerKeysConfig{}, nil); !errors.Is(err, signerkeys.ErrUnavailable) {
		t.Errorf("sign before init: %v", err)
	}
	if _, err := change("init", signerKeysConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := change("init", signerKeysConfig{}, nil); !errors.Is(err, signerkeys.ErrExists) || !strings.Contains(err.Error(), "never replaces") {
		t.Errorf("second init: %v", err)
	}
	k := sshsig.Key{Fingerprint: sshsig.Fingerprint{1}, Algorithm: ssh.KeyAlgoED25519}
	if _, _, err := b.signerKeys().Add(t.Context(), wal.Actor{Subject: "alice"}, b.config.Epoch, k, ""); err != nil {
		t.Fatal(err)
	}
	backup := stored(t, live, signerkeys.Key)
	if _, err := change("sign", signerKeysConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(stored(t, live, signerkeys.Key), backup) {
		t.Error("sign didn't write the object")
	}

	unknown := sshsig.Fingerprint{2}
	c := signerKeysConfig{sum: sha256.Sum256(backup), removed: []sshsig.Fingerprint{k.Fingerprint, unknown}}
	out, err := change("restore", c, backup)
	if err != nil || strings.Count(out, "\n") != 1 || !strings.Contains(out, unknown.String()) {
		t.Errorf("restore printed %q, %v, want only the fingerprint that the copy lacks", out, err)
	}
	got, err := b.signerKeys().ByAccount(t.Context(), b.config.Epoch)
	if err != nil || len(got) != 1 || got[0].GetRemovedAt() == nil {
		t.Errorf("after restore: %v, %v", got, err)
	}
	c.sum = sha256.Sum256(nil)
	if _, err := change("restore", c, backup); !errors.Is(err, signerkeys.ErrCorrupt) {
		t.Errorf("wrong sum: %v", err)
	}
}

func TestSSHLoginKeysUsage(t *testing.T) {
	isolate(t)
	args := func(command string, extra ...string) []string {
		a := signerKeysArgs(t, command, extra...)
		a[0] = "ssh-login-keys"
		return a
	}
	for name, a := range map[string][]string{
		"no command":          {"ssh-login-keys"},
		"no restore":          args("restore"),
		"no pin":              args("sign", "-pin-file="),
		"unconfirmed":         args("init", "-confirm-fresh-install=false"),
		"sign confirms":       args("sign", "-confirm-fresh-install"),
		"extra argument":      args("init", "extra"),
		"missing fingerprint": args("revoke"),
		"two fingerprints":    args("exempt", noFingerprint, noFingerprint),
		"list":                args("revoke", noFingerprint+","+noFingerprint),
		"no prefix":           args("exempt", strings.TrimPrefix(noFingerprint, "SHA256:")),
		"short":               args("revoke", "SHA256:AAAA"),
		"noncanonical":        args("exempt", noFingerprint+"\n"),
		"padded":              args("revoke", noFingerprint+"="),
	} {
		var stderr strings.Builder
		if err := run(t.Context(), a, io.Discard, &stderr); !errors.Is(err, errUsage) || !strings.Contains(stderr.String(), "ssh-login-keys") || strings.Contains(stderr.String(), "restore") {
			t.Errorf("%s: %v, usage %q", name, err, stderr.String())
		}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args("init", "-pin-file="+writeFile(t, "pin", "invalid")), "unchanged pin"},
		{args("sign", "-trusted-key-ids="+strings.Repeat("a", 96)), "isn't in -trusted-key-ids"},
		{args("revoke", "-trusted-key-ids="+strings.Repeat("a", 96), noFingerprint), "isn't in -trusted-key-ids"},
		{args("exempt", "-pin-file="+writeFile(t, "pin", "invalid"), noFingerprint), "unchanged pin"},
	} {
		if err := run(t.Context(), tc.args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: run = %v, want %q", tc.args[1], err, tc.want)
		}
	}
}

func TestSSHLoginKeysCommands(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	change := func(command string) error {
		c, err := parseSignerKeys("ssh-login-keys", command, signerKeysArgs(t, command)[2:], io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return b.changeSignerKeys(t.Context(), command, c, nil, io.Discard)
	}
	if !errors.Is(change("sign"), sshlogin.ErrDisabled) {
		t.Error("signed missing registry")
	}
	if err := change("init"); err != nil {
		t.Fatal(err)
	}
	if err := change("init"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("second init: %v", err)
	}
	id := b.config.DirectoryID
	b.config.DirectoryID = b.config.Epoch
	if !errors.Is(change("sign"), sshlogin.ErrDisabled) {
		t.Error("signed registry of another account directory")
	}
	b.config.DirectoryID = id
	down := errors.New("audit unavailable")
	live.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.Fail(down)})
	if !errors.Is(change("sign"), down) {
		t.Error("signed without audit")
	}
	if err := change("sign"); err != nil {
		t.Fatal(err)
	}
	keys, _, err := sshlogin.NewReader(live, b.verifier, id).Read(t.Context(), sshlogin.Command)
	if err != nil || keys.GetGeneration() != 2 || len(keys.GetKeys()) != 0 {
		t.Errorf("registry after re-signing: %v", err)
	}
}

func TestSSHLoginKeyRevocation(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	fp := sshsig.Fingerprint{0xff, 0xee}
	id := b.config.DirectoryID
	keys := &margitv1.SSHLoginKeys{
		SchemaVersion: 1, WriterToken: make([]byte, 16), DirectoryId: id, Epoch: b.config.Epoch, Generation: 1,
		Keys: []*margitv1.SSHLoginKey{{Fingerprint: fp[:], Algorithm: ssh.KeyAlgoED25519, AccountId: "01JF000000000000000000000A", EventId: "01JF000000000000000000000B"}},
	}
	data, err := sshlogin.Encode(t.Context(), b.signer, b.verifier, id, keys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := live.Put(t.Context(), sshlogin.Key, bytes.NewReader(data), int64(len(data)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	change := func(command, fingerprint string) error {
		t.Helper()
		c, err := parseSignerKeys("ssh-login-keys", command, signerKeysArgs(t, command, fingerprint)[2:], io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return b.changeSignerKeys(t.Context(), command, c, nil, io.Discard)
	}
	if change("exempt", fp.String()) == nil || change("revoke", noFingerprint) == nil {
		t.Fatal("exempted an active key or revoked a missing key")
	}
	// Lose both the write reply and the read-back. A new invocation should see the tombstone.
	live.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.DropResponse()})
	live.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Skip: 1, Times: 1, Fault: fake.DropResponse()})
	if err := change("revoke", fp.String()); !errors.Is(err, sshlogin.ErrUnknownOutcome) {
		t.Fatalf("lost reply: %v", err)
	}
	for _, command := range []string{"revoke", "exempt", "exempt", "revoke"} {
		if err := change(command, fp.String()); err != nil {
			t.Fatal(err)
		}
	}
	got, _, err := sshlogin.NewReader(live, b.verifier, id).Read(t.Context(), sshlogin.Command)
	if err != nil || got.GetGeneration() != 3 || len(got.GetKeys()) != 1 || !got.GetKeys()[0].GetRevoked() || !got.GetKeys()[0].GetExempt() {
		t.Fatalf("expected one revocation and one exemption: %v", err)
	}
}

// sshProof returns an SSH public key and its proof for srv and account.
func sshProof(t *testing.T, server, account string) (line, proof string) {
	t.Helper()
	priv := ed25519.NewKeyFromSeed(make([]byte, 32))
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	msg, err := signerproof.Message(server, account)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum512(msg)
	sig := ed25519.Sign(priv, append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{signerproof.Namespace, "", "sha512", digest[:]})...))
	b := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Version                              uint32
		PublicKey                            []byte
		Namespace, Reserved, Hash, Signature string
	}{1, pub.Marshal(), signerproof.Namespace, "", "sha512", string(ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: sig}))})...)
	return string(ssh.MarshalAuthorizedKey(pub)), "-----BEGIN SSH SIGNATURE-----\n" + base64.StdEncoding.EncodeToString(b) + "\n-----END SSH SIGNATURE-----\n"
}

// A pod serves signer keys to people who signed in, from the account directory
// that it pins.
func TestServeSignerKeys(t *testing.T) {
	idp := newForgeIdP(t)
	b, live, _ := newServedDirectory(t, idp)
	id := bindAlice(t, b)
	srv := b.accountPod(t, idp, live, accounts.ModeRestricted, slog.New(slog.DiscardHandler))
	alice := authn.HumanSubject(idp.URL, "alice")
	tok, _ := accountToken(t, alice, time.Now(), "acme/app:write")
	as := func(tok string) *client.Client {
		return client.New(srv.URL, func(context.Context) (string, error) { return tok, nil }, srv.Client())
	}
	if _, err := as(tok).ListSignerKeys(t.Context()); status(err) != http.StatusServiceUnavailable {
		t.Errorf("before init: %v, want 503", err)
	}
	if err := b.signerKeys().Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
		t.Fatal(err)
	}

	c, err := parseFlags(oidcArgs(t, "http://127.0.0.1:1"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	line, proof := sshProof(t, c.oidc.publicURL, id)
	k, err := as(tok).AddSignerKey(t.Context(), storageapiv1.AddSignerKeyRequest{PublicKey: line, Title: "laptop", Proof: proof})
	if err != nil {
		t.Fatal(err)
	}
	if l, err := as(tok).ListSignerKeys(t.Context()); err != nil || len(l.SignerKeys) != 1 || l.SignerKeys[0].Fingerprint != k.Fingerprint {
		t.Errorf("list: %+v, %v", l, err)
	}

	// The token of a browser session only reads, and a service account has no
	// account.
	for name, token := range map[string]string{
		"session": func() string { s, _ := accountToken(t, alice, time.Now(), "acme/app:read"); return s }(),
		"service": func() string { s, _ := accountToken(t, "serviceaccount:ci", time.Now(), "acme/app:write"); return s }(),
	} {
		if _, err := as(token).RemoveSignerKey(t.Context(), k.Fingerprint); status(err) != http.StatusForbidden {
			t.Errorf("%s: %v, want 403", name, err)
		}
	}
	if k, err := as(tok).RemoveSignerKey(t.Context(), k.Fingerprint); err != nil || k.RemovedAt == nil {
		t.Errorf("remove: %+v, %v", k, err)
	}

	suspendAccount(t, b, live, id)
	if _, err := as(tok).ListSignerKeys(t.Context()); status(err) != http.StatusUnauthorized {
		t.Errorf("suspended: %v, want 401", err)
	}

	// A pod whose pin doesn't match refuses everyone.
	closed := policyPod(t, idp, live, podOptions{log: slog.New(slog.DiscardHandler), setup: (*authSetup).closeAccounts})
	req := newRequest(t, http.MethodGet, closed.URL+"/-/api/v1/signer-keys", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if got := send(t, closed, req); got.status != http.StatusInternalServerError {
		t.Errorf("closed: status %d, want 500", got.status)
	}
	if _, err := (closedAccounts{}).ActorAccount(t.Context(), wal.Actor{}); !errors.Is(err, errPinMismatch) {
		t.Errorf("closed: %v", err)
	}
}

func TestRequiredSSHAlgorithms(t *testing.T) {
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	const flag = "-required-ssh-algorithms="
	for _, args := range [][]string{
		{flag},
		{flag + ",ssh-ed25519"},
		{flag + "ssh-ed25519,"},
		{flag + "rsa-sha2-256,,ssh-ed25519"},
		{flag + "ssh-rsa"},
		{flag + "ssh-mldsa87-p384"},
		{flag + "ssh-ed25519,unknown"},
		{flag + "ssh-ed25519, rsa-sha2-256"},
		{flag + "ssh-ed25519,ssh-ed25519"},
		{flag + "ssh-ed25519", flag + "rsa-sha2-512"},
	} {
		if _, err := parseFlags(append(base, args...), io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: got %v, want usage error", args, err)
		}
	}

	for _, tc := range []struct {
		commit          string
		allowed, denied string
	}{
		{"rsa2048", "ssh-ed25519,rsa-sha2-512", "rsa-sha2-256"},
		{"mldsa44-ed25519", "ssh-mldsa44-ed25519", "ssh-ed25519"},
		{"ed25519", "ssh-ed25519", "ssh-mldsa44-ed25519"},
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "sshsig", "testdata", tc.commit+".commit"))
		if err != nil {
			t.Fatal(err)
		}
		key, format, err := sshsig.VerifyCommit(raw)
		if err != nil {
			t.Fatal(err)
		}
		s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
		setup := authSetup{repo: s.Directory, signerKeys: s.Reader}
		const ref = "refs/heads/main"
		pins := policy.SignerPins{ref: {key.Fingerprint: s.AccountID}}
		batch := []admission.CommitSignature{{Ref: ref, OID: tc.commit, Key: key, Format: format}}
		for _, list := range []string{"", tc.denied, tc.allowed} {
			args := base
			if list != "" {
				args = append(args, flag+list)
			}
			c, err := parseFlags(args, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			err = c.refChecker(&setup).Signers.Check(ctx, pins, batch)
			cancel()
			if list == tc.allowed && err != nil || list != tc.allowed && !errors.Is(err, admission.ErrDenied) {
				t.Errorf("format %q with list %q: got %v, want allowed only for %q", format, list, err, tc.allowed)
			}
		}
	}
}
