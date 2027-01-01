package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/ulid"
)

func TestSSHLoginRestore(t *testing.T) {
	isolate(t)
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	if err := b.changeSignerKeys(t.Context(), initCommand, signerKeysConfig{login: true, fresh: true}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	backup := stored(t, live, sshlogin.Key)
	dir := t.TempDir()
	args := signerKeysArgs(t, signCommand,
		"-copy-file="+writeFile(t, "backup", string(backup)), fmt.Sprintf("-copy-sha256=%x", sha256.Sum256(backup)),
		"-confirm-stopped-pods", "-confirm-latest-epoch", "-confirm-complete-audit", "-audit-dir="+dir)[2:]
	for _, arg := range []string{"-copy-file=", "-copy-sha256=", "-confirm-stopped-pods=false", "-audit-dir=", "-confirm-latest-epoch=false", "-confirm-stale-epoch=bad", "-confirm-complete-audit=false", "-confirm-none-removed", "-revoked-key-ids=" + trustedIDs(t)[0]} {
		if _, err := parseSignerKeys(sshLoginKeys, restoreCommand, append(args, arg), io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("accepted %s: %v", arg, err)
		}
	}
	epoch := ulid.New(time.Now())
	c, err := parseSignerKeys(sshLoginKeys, restoreCommand, args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	run := func() error { return b.changeSignerKeys(t.Context(), restoreCommand, c, backup, io.Discard) }
	if run() == nil {
		t.Fatal("used the live audit log instead of independent evidence")
	}
	var id string
	var raw []byte
	for entry, err := range live.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		id = strings.TrimPrefix(entry.Key, audit.Prefix)
		raw = stored(t, live, entry.Key)
	}
	path := filepath.Join(dir, id)
	if err := os.Symlink(writeFile(t, "outside", string(raw)), path); err != nil {
		t.Fatal(err)
	}
	if err := run(); !errors.Is(err, errAuditFile) || !strings.Contains(err.Error(), id) || strings.Contains(err.Error(), dir) {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Clone(raw)
	tampered[len(tampered)-1] ^= 1
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(); !errors.Is(err, signing.ErrSignature) || !strings.Contains(err.Error(), id) {
		t.Fatalf("damaged signed event: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Never silently skip a second unreadable or misnamed file.
	for _, name := range []string{"extra", ulid.New(time.Now())} {
		other := filepath.Join(dir, name)
		if err := os.WriteFile(other, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		err := run()
		if err == nil || strings.Contains(err.Error(), "extra") || strings.Contains(err.Error(), id) ||
			ulid.Valid(name) && (!errors.Is(err, audit.ErrCorrupt) || !strings.Contains(err.Error(), name)) {
			t.Fatalf("wrong audit file name: %v", err)
		}
		if err := os.Remove(other); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(backup, stored(t, live, sshlogin.Key)) || countKeys(t, live, audit.Prefix) != 1 {
		t.Fatal("wrote before verifying all evidence")
	}
	stale, err := parseSignerKeys(sshLoginKeys, restoreCommand, append(args, "-confirm-stale-epoch="+epoch), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if b.changeSignerKeys(t.Context(), restoreCommand, stale, backup, io.Discard) == nil {
		t.Fatal("ignored stale epoch confirmation")
	}
	// A restore can outlast a single verification deadline.
	synctest.Test(t, func(t *testing.T) {
		live.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.Delay(55 * time.Second)})
		live.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.Delay(6 * time.Second)})
		if err := b.changeSignerKeys(t.Context(), restoreCommand, c, backup, io.Discard); err != nil {
			t.Fatal(err)
		}
	})
	got, _, err := sshlogin.NewReader(live, b.verifier, b.config.DirectoryID).Read(t.Context(), sshlogin.Command)
	if err != nil || got.GetGeneration() != 2 || countKeys(t, live, audit.Prefix) != 2 {
		t.Fatalf("restore: %v", err)
	}
}

func TestSSHLoginEvidence(t *testing.T) {
	live := fake.New(nil)
	b, _ := newBootstrap(t, live)
	if err := b.changeSignerKeys(t.Context(), initCommand, signerKeysConfig{login: true, fresh: true}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var path string
	for entry, err := range live.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(dir, strings.TrimPrefix(entry.Key, audit.Prefix))
		if err := os.WriteFile(path, stored(t, live, entry.Key), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	events := auditFiles{root}.events(t.Context(), signing.NewVerifier(live, trustedIDs(t), nil))
	read := func() error {
		for _, err := range events {
			if err != nil {
				return err
			}
		}
		return nil
	}
	live.Add(fake.Rule{Op: fake.OpGet, Key: signing.KeySetKey, Times: 1, Fault: fake.Fail(errors.New("private URL"))})
	if err := read(); err == nil || !strings.Contains(err.Error(), "signing keys") || !strings.Contains(err.Error(), filepath.Base(path)) || strings.Contains(err.Error(), "private") {
		t.Fatalf("key store outage: %v", err)
	}
	for range 2 {
		if err := read(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if read() == nil {
		t.Fatal("accepted changed evidence on a second pass")
	}
}
