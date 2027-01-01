package smarthttp_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

type pushUser struct{}

func (pushUser) Authenticate(*http.Request) (authn.Principal, string, error) {
	c := sshGit(authz.Write, "", io.Discard)
	return c.Principal, c.AccountID, nil
}

func signedCreation(t *testing.T, path, nonce, oid string) string {
	t.Helper()
	payload := "certificate version 0.1\npusher other 1700000000 +0100\npushee https://secret.invalid/x\nnonce " + nonce + "\n\n" +
		strings.Repeat("0", 40) + " " + oid + " " + sshTopic + "\n"
	sign := exec.CommandContext(t.Context(), "ssh-keygen", "-Y", "sign", "-n", "git", "-f", path)
	sign.Stdin = strings.NewReader(payload)
	armor, err := sign.Output()
	if err != nil {
		t.Fatal(err)
	}
	body := pkt("push-cert\x00 report-status side-band-64k atomic")
	for line := range strings.Lines(payload + string(armor) + "push-cert-end\n") {
		body += pkt(line)
	}
	return body + "0000" + string(emptyPack())
}

func advertisedNonce(ad string) string {
	_, tail, ok := strings.Cut(ad, " push-cert=")
	if !ok {
		return ""
	}
	return strings.Fields(tail)[0]
}

const pushAd = "/acme/widgets/info/refs?service=git-receive-pack"

func TestPushCertificates(t *testing.T) {
	path, key := signerkeystest.GenerateKey(t)
	seed := bytes.Repeat([]byte{1}, 48)
	_, id, _ := (pushUser{}).Authenticate(nil)
	var log lockedBuffer
	var ready, owner atomic.Bool
	a := allow
	a.authn = pushUser{}
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	a.certificates = func(c *smarthttp.Config) {
		c.PushCertSeed, c.PushCertFormats = seed, []string{"rsa-sha2-512"}
		c.SignersReady = func(context.Context) bool { return ready.Load() }
		c.OwnsSigner = func(_ context.Context, account string, k sshsig.Key) bool {
			return owner.Load() && account == id && k == key
		}
	}
	e := newEnv(t, a)
	if _, body := e.do(http.MethodGet, pushAd, nil, nil); advertisedNonce(string(body)) != "" {
		t.Fatal("advertised during registry outage")
	}
	if ad, send := e.startSSH(authz.Write); advertisedNonce(ad) != "" || send("0000") == "" {
		t.Fatal("SSH probe during registry outage")
	}
	ready.Store(true)
	adSSH, send := e.startSSH(authz.Write)
	old := advertisedNonce(adSSH)
	if old == "" {
		t.Fatal("empty repository missing SSH challenge")
	}
	send("0000")
	oid := e.commit()
	e.httpCertificate(path, seed, id, oid)
	if err := e.ssh(t.Context(), sshGit(authz.Write, signedCreation(t, path, old, oid), io.Discard)); !errors.Is(err, pushcert.ErrInvalid) {
		t.Fatalf("previous command nonce: %v", err)
	}
	for _, registered := range []bool{false, true} {
		owner.Store(registered)
		ad, send := e.startSSH(authz.Write)
		out := send(signedCreation(t, path, advertisedNonce(ad), oid))
		if !registered && (!strings.Contains(out, "margit: push certificate refused") || e.refs()[sshTopic] != "") {
			t.Fatal("unregistered SSH key did not get generic hook refusal")
		}
	}
	snap, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	entries := snap.Manifest.GetEntries()
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), e.id, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	cert := entry.GetPush().GetCertificate()
	if entry.GetActorAccountId() != id || !bytes.Equal(cert.GetFingerprint(), key.Fingerprint[:]) || cert.GetSignatureFormat() != "rsa-sha2-512" || e.refs()[sshTopic] == "" {
		t.Fatal("signed push not recorded with its verified key and authenticated account")
	}
	if strings.Contains(log.String(), "secret.invalid") || strings.Contains(log.String(), "nonce ") {
		t.Fatal("logged certificate contents")
	}
}

func (e *env) httpCertificate(path string, seed []byte, id, oid string) {
	e.t.Helper()
	request := func(input string, want int) string {
		e.t.Helper()
		resp, body := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", http.Header{"Content-Type": {pushType}}, strings.NewReader(input))
		if resp.StatusCode != want {
			e.t.Fatalf("POST got %d, want %d", resp.StatusCode, want)
		}
		return string(body)
	}
	_, body := e.do(http.MethodGet, pushAd, http.Header{"Git-Protocol": {"version=1"}}, nil)
	nonce := advertisedNonce(string(body))
	if !pushcert.CheckHTTP(seed, e.id, id, nonce, time.Now()) {
		e.t.Fatal("missing HTTP challenge")
	}
	old := pushcert.HTTPNonce(seed, e.id, id, time.Now().Add(-6*time.Minute))
	request(signedCreation(e.t, path, old, oid), http.StatusBadRequest)
	input := signedCreation(e.t, path, nonce, oid)
	if got := request(input, http.StatusOK); !strings.Contains(got, "margit: push certificate refused") || e.refs()[sshTopic] != "" {
		e.t.Fatal("unregistered key did not get generic hook refusal")
	}
}

type spoolResponse struct{ *httptest.ResponseRecorder }

func (spoolResponse) SetReadDeadline(time.Time) error { return nil }

func TestPushCertificateSlotWait(t *testing.T) {
	path, _ := signerkeystest.GenerateKey(t)
	var cfg smarthttp.Config
	a := allow
	a.authn = pushUser{}
	a.certificates = func(c *smarthttp.Config) { cfg = *c }
	e := newEnv(t, a)
	if _, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "other", nil); err != nil {
		t.Fatal(err)
	}
	cfg.PushCertSeed, cfg.PushCertFormats = make([]byte, 48), []string{"rsa-sha2-512"}
	cfg.SignersReady = func(context.Context) bool { return true }
	cfg.OwnsSigner = func(context.Context, string, sshsig.Key) bool { return true }
	_, id, _ := a.authn.Authenticate(nil)
	synctest.Test(t, func(t *testing.T) {
		h := smarthttp.New(cfg)
		post := func(repo string, body io.Reader) int {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/acme/"+repo+"/git-receive-pack", body)
			req.Header.Set("Content-Type", pushType)
			out := spoolResponse{httptest.NewRecorder()}
			h.ServeHTTP(out, req)
			return out.Code
		}
		// A valid nonce gets as far as the stalled pack. An expired one
		// fails at the preceding flush, before reading any pack bytes.
		nonce := pushcert.HTTPNonce(cfg.PushCertSeed, e.id, id, time.Now().Add(-299*time.Second))
		prefix := strings.TrimSuffix(signedCreation(t, path, nonce, strings.Repeat("a", 40)), string(emptyPack()))
		send := func() int {
			return post("widgets", io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(os.ErrDeadlineExceeded)))
		}
		if got := send(); got != http.StatusRequestTimeout {
			t.Fatalf("free slot: %d", got)
		}

		r, w := io.Pipe()
		go post("other", r)
		synctest.Wait()
		time.AfterFunc(2*time.Second, func() { _ = w.Close() })
		if got := send(); got != http.StatusBadRequest {
			t.Fatalf("after slot wait: %d", got)
		}
	})
}
