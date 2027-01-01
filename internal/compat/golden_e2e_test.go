//go:build e2e

package compat

import (
	"archive/zip"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/maintenance"
	"github.com/KimNorgaard/margit/internal/signing"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var writeGolden = flag.Bool("write-golden", false, "write the golden files of the previous release")

// TestWriteGolden lets the previous release write a bucket with every type of
// object, and stores it for TestGolden. `just golden` runs it.
func TestWriteGolden(t *testing.T) {
	if !*writeGolden {
		t.Skip("needs -write-golden")
	}
	if host, err := os.Hostname(); err != nil || host != "golden" {
		t.Fatalf("the hostname %q would end up in the golden files (%v), use just golden", host, err)
	}
	bin := install(t, previousRelease)
	setStoreEnv(t)
	e := newEnv(t)
	pod := e.serve(bin)
	e.issueAdmin(bin)
	var issued storageapiv1.IssuedToken
	e.call(pod, "POST", "/tokens", map[string]any{"name": "ci", "scopes": []string{"two/*:write"}, "ttl_seconds": 3600}, &issued)
	e.token = issued.Token
	e.call(pod, "POST", "/orgs", map[string]any{"name": "two"}, nil)
	e.call(pod, "POST", "/orgs/two/repos", map[string]any{"name": "app"}, nil)

	// A sweep has to see the first entries, and fold them once they are
	// FoldAge old. The other pushes make the packs due for a compaction then.
	for range compact.RepackAt / 2 {
		e.push(pod, "two")
	}
	time.Sleep(maintenance.FoldAge + maintenance.SweepEvery + 10*time.Second)
	for range compact.RepackAt / 2 {
		e.push(pod, "two")
	}
	compacted := func(n int) {
		e.waitFor("a compaction", 2*maintenance.SweepEvery, func() bool { return strings.Count(pod.stderr(t), `"msg":"compacted"`) >= n })
	}
	compacted(1)

	// The second checkpoint names the first one.
	for range compact.RepackAt {
		e.push(pod, "two")
	}
	compacted(2)

	mustGit(t, e.work, "push", "-q", e.url(pod, "two"), "HEAD:refs/heads/dev")
	e.call(pod, "PATCH", "/repos/two/app", map[string]any{"default_branch": "refs/heads/dev"}, nil)
	e.call(pod, "PATCH", "/repos/two/app", map[string]any{"visibility": "public"}, nil)
	e.call(pod, "POST", "/revocations", map[string]any{"token_id": issued.Id}, nil)
	e.call(pod, "POST", "/revocations", map[string]any{"subject": "serviceaccount:ci"}, nil)
	e.waitEvent("two")
	pod.stop(t)

	e.finishGolden(bin, newExternal(t), goldenFile(previousRelease), previousRelease != beforeSSHLoginKeys, (*golden).checkSeen)
}

// finishGolden replaces the signing keys, adds a browser session, an account
// directory and signer keys, and writes the bucket to a zip file. The file gets to
// path only if the current code reads it, it holds no credential and check passes.
func (e *env) finishGolden(bin string, x *external, path string, loginKeys bool, check func(*golden)) {
	e.Helper()

	// A pod with new keys publishes them, and they endorse the old ones.
	old := e.trusted
	e.signingKeys = newKeys(e.T)
	e.trusted += "," + keyIDs(e.T, e.signingKeys)
	pod := e.serve(bin, x.serveArgs()...)

	// The new keys sign the account directory and the signer keys, because no
	// endorsement covers one that a revoked key signed.
	pinFile, pin := e.writeAccounts(bin, pod, x)
	flags := e.writeSignerKeys(bin, pod, x, pinFile)
	if loginKeys {
		trust, file := "-trusted-key-ids="+e.trusted, "-pin-file="+pinFile
		output(e.T, bin, e.storeArgs("ssh-login-keys", "init", trust, file, "-confirm-fresh-install")...)
		output(e.T, bin, e.storeArgs("ssh-login-keys", "sign", trust, file)...)
		flags = append(flags, e.sshFlags(x)...)
	}
	pod = e.serve(bin, flags...)
	if loginKeys {
		e.checkSSHLogin(x, pod)
	}
	secrets := append([]string{e.admin, e.token}, x.secrets...)

	// The last pod runs until the end, so it holds the leases in the golden files.
	for _, key := range []string{"events/lease", "maintenance/lease"} {
		e.waitFor("the holder of "+key, lease.TTL, func() bool {
			l, err := lease.Decode(e.object(key))
			return err == nil && len(l.GetHolder()) > 0
		})
	}
	output(e.T, bin, e.storeArgs("key", "revoke", "-key-ids="+old, "-trusted-key-ids="+e.trusted, "-before="+time.Now().Add(time.Minute).UTC().Format(time.RFC3339), "-write")...)

	candidate := filepath.Join(e.TempDir(), "golden.zip")
	e.dump(candidate, pin)
	g := newGolden(e.T, candidate)
	g.readAll()
	if loginKeys && (!g.seen["margit.v1.SSHLoginKeys"] || !g.seen["margit.v1.SSHLoginKeysChanged"] || !g.seen["margit.v1.SSHLoginIssued"]) {
		e.Error("missing SSH login registry or audit event")
	}
	check(g)
	for key, b := range g.objects {
		for _, secret := range secrets {
			if secret != "" && bytes.Contains(b, []byte(secret)) {
				e.Errorf("%s holds a credential", key)
			}
		}
	}
	if e.Failed() {
		e.Fatalf("the new golden files failed a check, so %s is unchanged", path)
	}
	b, err := os.ReadFile(candidate)
	if err != nil {
		e.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		e.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		e.Fatal(err)
	}
}

// newKeys writes a new signing key pair to a directory.
func newKeys(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	m, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, k := range map[string]any{signing.MLDSA87File: m, signing.ECDSAP384File: ec} {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (e *env) object(key string) []byte {
	e.Helper()
	o, err := e.s3.GetObject(e.Context(), &awss3.GetObjectInput{Bucket: &e.bucket, Key: &key})
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		e.Fatal(err)
	}
	return b
}

// dump writes every object except the startup probes to a zip file with the
// comment pin.
func (e *env) dump(path, pin string) {
	e.Helper()
	f, err := os.Create(path)
	if err != nil {
		e.Fatal(err)
	}
	z := zip.NewWriter(f)
	if err := z.SetComment(pin); err != nil {
		e.Fatal(err)
	}
	pages := awss3.NewListObjectsV2Paginator(e.s3, &awss3.ListObjectsV2Input{Bucket: &e.bucket})
	for pages.HasMorePages() {
		page, err := pages.NextPage(e.Context())
		if err != nil {
			e.Fatal(err)
		}
		for _, o := range page.Contents {
			if strings.HasPrefix(*o.Key, "probe/") {
				continue
			}
			w, err := z.Create(*o.Key)
			if err != nil {
				e.Fatal(err)
			}
			if _, err := w.Write(e.object(*o.Key)); err != nil {
				e.Fatal(err)
			}
		}
	}
	if err := z.Close(); err != nil {
		e.Fatal(err)
	}
	if err := f.Close(); err != nil {
		e.Fatal(err)
	}
}
