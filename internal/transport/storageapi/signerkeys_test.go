package storageapi_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/signerproof"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	keysPath  = "/-/api/v1/signer-keys"
	publicURL = "https://git.example.com"
)

var signers = tokens{
	"alice":       {Subject: alice, TokenID: "01JF0000000000000000000011", Scopes: []string{"acme/app:write"}},
	"alice reads": {Subject: alice, TokenID: "01JF0000000000000000000012", Scopes: []string{"acme/*:read"}},
	"bob":         {Subject: bob, TokenID: "01JF0000000000000000000013", Scopes: []string{"acme/*:admin"}},
	"bob admin":   {Subject: bob, TokenID: "01JF0000000000000000000014", Scopes: []string{"host:admin"}},
	"unbound":     {Subject: alice + "2", TokenID: "01JF0000000000000000000015", Scopes: []string{"acme/app:write", "host:admin"}},
	"suspended":   {Subject: alice + "3", TokenID: "01JF0000000000000000000016", Scopes: []string{"acme/app:write", "host:admin"}},
	"broken":      {Subject: alice + "4", TokenID: "01JF0000000000000000000017", Scopes: []string{"acme/app:write", "host:admin"}},
	"ci":          {Subject: "serviceaccount:ci", TokenID: "01JF0000000000000000000018", Scopes: []string{"acme/app:write"}},
	"robot admin": {Subject: "serviceaccount:admin", TokenID: "01JF0000000000000000000019", Scopes: []string{"host:admin"}},
}

// signerAccounts answers as the live directory would for signers.
type signerAccounts struct{}

func (signerAccounts) ActorAccount(_ context.Context, a wal.Actor) (string, error) {
	switch a.Subject {
	case alice:
		return aliceID, nil
	case bob:
		return bobID, nil
	case alice + "3":
		return aliceID, accounts.ErrActorRefused
	case alice + "4":
		return aliceID, errors.New("directory down")
	}
	return "", accounts.ErrUnbound
}

func newSignerEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Authn, c.ActorAccounts, c.PublicURL = signers, signerAccounts{}, publicURL
		c.SignerKeys = signerkeys.New(signerkeys.Options{
			Store: c.Store, Signer: signingtest.Signer(), Verifier: signingtest.Verifier(t, fake.New(nil)), Audit: c.Audit, DirectoryID: aliceID, Now: time.Now,
		})
		if err := c.SignerKeys.Initialize(t.Context(), wal.Actor{Subject: "operator"}); err != nil {
			t.Fatal(err)
		}
	})
	return e
}

// sshKey is an SSH key of a person.
type sshKey struct {
	priv        ed25519.PrivateKey
	pub         ssh.PublicKey
	line        string
	fingerprint string
	path        string // of the route that removes it
}

func newSSHKey(t *testing.T, seed byte) sshKey {
	t.Helper()
	k := sshKey{priv: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32))}
	var err error
	if k.pub, err = ssh.NewPublicKey(k.priv.Public()); err != nil {
		t.Fatal(err)
	}
	k.line = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.pub)))
	k.fingerprint = ssh.FingerprintSHA256(k.pub)
	sum := sha256.Sum256(k.pub.Marshal())
	k.path = keysPath + "/" + base64.RawURLEncoding.EncodeToString(sum[:])
	return k
}

// prove signs msg as ssh-keygen -Y sign does.
func (k sshKey) prove(msg, namespace string) string {
	digest := sha512.Sum512([]byte(msg))
	sig := ed25519.Sign(k.priv, append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{namespace, "", "sha512", digest[:]})...))
	b := append([]byte("SSHSIG"), ssh.Marshal(struct {
		Version                              uint32
		PublicKey                            []byte
		Namespace, Reserved, Hash, Signature string
	}{1, k.pub.Marshal(), namespace, "", "sha512", string(ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoED25519, Blob: sig}))})...)
	return "-----BEGIN SSH SIGNATURE-----\n" + base64.StdEncoding.EncodeToString(b) + "\n-----END SSH SIGNATURE-----\n"
}

func addBody(t *testing.T, k sshKey, title, proof string) string {
	t.Helper()
	b, err := json.Marshal(storageapiv1.AddSignerKeyRequest{PublicKey: k.line, Title: title, Proof: proof})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// proofFor returns the proof that account holds k, for the server under test.
func (k sshKey) proofFor(account string) string {
	return k.prove("margit-signer-key-v1\n"+publicURL+"\n"+account+"\n", signerproof.Namespace)
}

func (e *env) addKey(k sshKey, token, account string) response {
	e.t.Helper()
	return e.do("POST", keysPath, token, addBody(e.t, k, "laptop", k.proofFor(account)))
}

func (e *env) signerKeys(token string) []storageapiv1.SignerKey {
	e.t.Helper()
	var l storageapiv1.SignerKeyList
	e.do("GET", keysPath, token, "").decode(e.t, http.StatusOK, &l)
	return l.SignerKeys
}

func TestSignerKeys(t *testing.T) {
	e, k := newSignerEnv(t), newSSHKey(t, 1)
	if r := e.do("GET", keysPath, "alice", ""); r.status != http.StatusOK || strings.TrimSpace(string(r.body)) != `{"signer_keys":[]}` {
		t.Errorf("no keys: %d %s", r.status, r.body)
	}
	var added storageapiv1.SignerKey
	e.addKey(k, "alice", aliceID).decode(t, http.StatusCreated, &added)
	if added.Fingerprint != k.fingerprint || added.Algorithm != "ssh-ed25519" || added.Title != "laptop" || added.AddedAt.IsZero() || added.RemovedAt != nil {
		t.Errorf("added %+v", added)
	}
	e.addKey(k, "alice", aliceID).decode(t, http.StatusOK, &added)
	if r := e.addKey(k, "bob", bobID); r.status != http.StatusConflict {
		t.Errorf("bob adds alice's key: %d %s, want 409", r.status, r.body)
	}

	// Bob learns nothing about whether the key exists.
	unknown := newSSHKey(t, 9)
	first, second := e.do("DELETE", k.path, "bob", ""), e.do("DELETE", unknown.path, "bob", "")
	if first.status != http.StatusNotFound || second.status != http.StatusNotFound || message(t, first) != message(t, second) {
		t.Errorf("bob removes: %d %s and %d %s, want the same 404", first.status, first.body, second.status, second.body)
	}
	if got := e.signerKeys("bob"); len(got) != 0 {
		t.Errorf("bob sees %+v", got)
	}

	var removed storageapiv1.SignerKey
	e.do("DELETE", k.path, "alice", "").decode(t, http.StatusOK, &removed)
	if removed.RemovedAt == nil || removed.Fingerprint != k.fingerprint {
		t.Errorf("removed %+v", removed)
	}
	at := *removed.RemovedAt
	e.do("DELETE", k.path, "alice", "").decode(t, http.StatusOK, &removed)
	if !at.Equal(*removed.RemovedAt) {
		t.Error("removing it again changed the time")
	}
	if got := e.signerKeys("alice"); len(got) != 1 || got[0].RemovedAt == nil {
		t.Errorf("alice sees %+v, want the removed key", got)
	}
	e.addKey(k, "alice", aliceID).decode(t, http.StatusCreated, &added)

	// A host administrator removes anyone's key, but can't add one.
	e.do("DELETE", k.path, "bob admin", "").decode(t, http.StatusOK, &removed)
	if removed.RemovedAt == nil {
		t.Errorf("removed by bob: %+v", removed)
	}
	if r := e.do("DELETE", unknown.path, "bob admin", ""); r.status != http.StatusNotFound {
		t.Errorf("bob admin removes an unknown key: %d", r.status)
	}
	own := newSSHKey(t, 2)
	e.addKey(own, "bob", bobID).decode(t, http.StatusCreated, &added)
	if r := e.do("DELETE", own.path, "bob admin", ""); r.status != http.StatusForbidden {
		t.Errorf("bob's own key without a write scope: %d, want 403", r.status)
	}
}

func message(t *testing.T, r response) string {
	t.Helper()
	var e struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(r.body, &e); err != nil {
		t.Fatal(err)
	}
	return e.Message
}

func TestSignerKeysRefused(t *testing.T) {
	e, k := newSignerEnv(t), newSSHKey(t, 1)
	for token, want := range map[string]struct{ list, add, remove int }{
		"":            {401, 401, 401},
		"unknown":     {401, 401, 401},
		"alice reads": {403, 403, 403},
		"bob admin":   {403, 403, 404},
		"ci":          {403, 403, 403},
		"robot admin": {403, 403, 403},
		"unbound":     {403, 403, 403},
		"suspended":   {401, 401, 401},
		"broken":      {500, 500, 500},
	} {
		for what, got := range map[string][2]int{
			"list":   {e.do("GET", keysPath, token, "").status, want.list},
			"add":    {e.addKey(k, token, aliceID).status, want.add},
			"remove": {e.do("DELETE", k.path, token, "").status, want.remove},
		} {
			if got[0] != got[1] {
				t.Errorf("%q: %s: status %d, want %d", token, what, got[0], got[1])
			}
		}
	}

	other := newSSHKey(t, 2)
	server := func(url string) string { return "margit-signer-key-v1\n" + url + "\n" + aliceID + "\n" }
	good := k.proofFor(aliceID)
	for name, body := range map[string]string{
		"no proof":                addBody(t, k, "", ""),
		"another account's proof": addBody(t, k, "", k.proofFor(bobID)),
		"another key's proof":     addBody(t, k, "", other.proofFor(aliceID)),
		"another server":          addBody(t, k, "", k.prove(server("https://evil.example.com"), signerproof.Namespace)),
		"another namespace":       addBody(t, k, "", k.prove(server(publicURL), "git")),
		"another line":            addBody(t, k, "", k.prove(server(publicURL)+"\n", signerproof.Namespace)),
		"long title":              addBody(t, k, strings.Repeat("é", 101), good),
		"control character":       addBody(t, k, "a\nb", good),
		"bidi character":          addBody(t, k, "a\u202eb", good),
		"no key":                  addBody(t, sshKey{}, "", good),
		"two keys":                addBody(t, sshKey{line: k.line + "\n" + other.line}, "", good),
		"DSA":                     addBody(t, sshKey{line: "ssh-dss AAAAB3NzaC1kc3M="}, "", good),
	} {
		if r := e.do("POST", keysPath, "alice", body); r.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s, want 422", name, r.status, r.body)
		}
	}
	if r := e.do("POST", keysPath, "alice", "{"); r.status != http.StatusBadRequest {
		t.Errorf("malformed: %d", r.status)
	}
	for _, path := range []string{keysPath + "/x", k.path + "a", keysPath + "/SHA256:" + strings.Repeat("a", 43)} {
		if r := e.do("DELETE", path, "alice", ""); r.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, r.status)
		}
	}
	if got := e.signerKeys("alice"); len(got) != 0 {
		t.Errorf("alice has %+v", got)
	}

	// A title of 100 characters is fine.
	if r := e.do("POST", keysPath, "alice", addBody(t, k, strings.Repeat("é", 100), good)); r.status != http.StatusCreated {
		t.Errorf("longest title: %d %s", r.status, r.body)
	}

	// Without a proof, bob doesn't learn that somebody has the key.
	if r := e.do("POST", keysPath, "bob", addBody(t, k, "", good)); r.status != http.StatusUnprocessableEntity {
		t.Errorf("another person's key without a proof: %d %s, want 422", r.status, r.body)
	}
}

func TestSignerKeysUnavailable(t *testing.T) {
	k := newSSHKey(t, 1)
	requests := func(e *env) map[string]response {
		return map[string]response{
			"list": e.do("GET", keysPath, "alice", ""), "add": e.addKey(k, "alice", aliceID), "remove": e.do("DELETE", k.path, "alice", ""),
		}
	}
	off := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn = signers })
	for what, r := range requests(off) {
		if r.status != http.StatusNotImplemented {
			t.Errorf("accounts off: %s: status %d, want 501", what, r.status)
		}
	}

	e := newSignerEnv(t)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Fault: fake.Fail(errors.New("secret detail"))})
	for what, r := range requests(e) {
		if r.status != http.StatusServiceUnavailable || strings.Contains(string(r.body), "secret detail") {
			t.Errorf("no object: %s: %d %s, want 503", what, r.status, r.body)
		}
	}

	// The reply of the write is lost and so is the read after it.
	e = newSignerEnv(t)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Fault: fake.DropResponse()})
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Skip: 1, Fault: fake.Fail(errors.New("down"))})
	if r := e.addKey(k, "alice", aliceID); r.status != http.StatusServiceUnavailable || !strings.Contains(message(t, r), "outcome") {
		t.Errorf("unknown outcome: %d %s", r.status, r.body)
	}

	// A write that is refused for good.
	e = newSignerEnv(t)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Fault: fake.Fail(errors.New("denied"))})
	if r := e.addKey(k, "alice", aliceID); r.status != http.StatusInternalServerError {
		t.Errorf("refused write: %d %s", r.status, r.body)
	}
}

// blockingAccounts answers once release is closed.
type blockingAccounts struct{ entered, release chan struct{} }

func (b blockingAccounts) ActorAccount(context.Context, wal.Actor) (string, error) {
	b.entered <- struct{}{}
	<-b.release
	return "", accounts.ErrUnbound
}

func TestSignerKeysOverload(t *testing.T) {
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	b := blockingAccounts{make(chan struct{}, 2*storageapi.MaxSignerRequests), make(chan struct{})}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Authn, c.ActorAccounts = signers, b })
	release := sync.OnceFunc(func() { close(b.release) })
	defer release()
	var wg sync.WaitGroup
	for range storageapi.MaxSignerRequests {
		wg.Go(func() { e.do("GET", keysPath, "alice", "") })
	}
	for range storageapi.MaxSignerRequests {
		select {
		case <-b.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the requests didn't start")
		}
	}
	k := newSSHKey(t, 1)
	for what, r := range map[string]response{
		"list": e.do("GET", keysPath, "alice", ""), "add": e.addKey(k, "alice", aliceID), "remove": e.do("DELETE", k.path, "alice", ""),
	} {
		checkRefusal(t, what, r, http.StatusTooManyRequests)
		if ra := r.header.Get("Retry-After"); ra != "10" || !r.close {
			t.Errorf("%s: Retry-After %q, close %v, want 10 on a closed connection", what, ra, r.close)
		}
	}
	release()
	wg.Wait()
	if r := e.do("GET", keysPath, "alice", ""); r.status != http.StatusForbidden {
		t.Errorf("after the slots came free: status %d, want 403", r.status)
	}
}

func TestSignerKeyAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), time.Now)
	k := newSSHKey(t, 1)
	f := sha256.Sum256(k.pub.Marshal())
	change := storageapiv1.AuditSignerKeyChange{Fingerprint: k.fingerprint, Algorithm: "ssh-ed25519", AccountId: aliceID, DirectoryId: bobID, Generation: 7}
	get := func(body *margitv1.AuditEvent) (out storageapiv1.AuditEvent) {
		t.Helper()
		if err := w.Write(t.Context(), body); err != nil {
			t.Fatal(err)
		}
		e.do("GET", "/-/api/v1/audit/"+body.GetId(), "admin", "").decode(t, http.StatusOK, &out)
		return out
	}
	if got := get(&margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeyAdded{SignerKeyAdded: &margitv1.SignerKeyAdded{
		Fingerprint: f[:], Algorithm: "ssh-ed25519", AccountId: aliceID, DirectoryId: bobID, Generation: 7,
	}}}).SignerKeyAdded; got == nil || *got != change {
		t.Errorf("added: %+v", got)
	}
	if got := get(&margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeyRemoved{SignerKeyRemoved: &margitv1.SignerKeyRemoved{
		Fingerprint: f[:], Algorithm: "ssh-ed25519", AccountId: aliceID, DirectoryId: bobID, Generation: 7,
	}}}).SignerKeyRemoved; got == nil || *got != change {
		t.Errorf("removed: %+v", got)
	}
	if got := get(&margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysInitialized{SignerKeysInitialized: &margitv1.SignerKeysInitialized{DirectoryId: bobID}}}).SignerKeysInitialized; got == nil || got.DirectoryId != bobID || got.Generation != 1 {
		t.Errorf("initialized: %+v", got)
	}
	if got := get(&margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysSigned{SignerKeysSigned: &margitv1.SignerKeysSigned{DirectoryId: bobID, Generation: 8}}}).SignerKeysSigned; got == nil || got.DirectoryId != bobID || got.Generation != 8 {
		t.Errorf("signed: %+v", got)
	}
	restored := get(&margitv1.AuditEvent{Body: &margitv1.AuditEvent_SignerKeysRestored{SignerKeysRestored: &margitv1.SignerKeysRestored{
		DirectoryId: bobID, Generation: 9, CopySha256: f[:], RemovedFingerprints: [][]byte{f[:]},
	}}}).SignerKeysRestored
	if restored == nil || restored.Generation != 9 || len(restored.CopySha256) != 64 || !slices.Equal(restored.RemovedFingerprints, []string{k.fingerprint}) {
		t.Errorf("restored: %+v", restored)
	}
}
