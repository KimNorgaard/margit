package push_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func signedPush(t *testing.T, lines string) (push.Certificate, sshsig.Key) {
	t.Helper()
	path, key := signerkeystest.GenerateKey(t)
	const header = "certificate version 0.1\npusher Other <other@example.com> 1700000000 +0000\npushee https://example.com/private\nnonce test\n\n"
	payload := []byte(header + lines)
	sign := exec.CommandContext(t.Context(), "ssh-keygen", "-Y", "sign", "-n", "git", "-f", path)
	sign.Stdin = bytes.NewReader(payload)
	armor, err := sign.Output()
	if err != nil {
		t.Fatal(err)
	}
	return push.Certificate{Payload: payload, Updates: payload[len(header):], Signature: armor}, key
}

func TestPushCertificate(t *testing.T) {
	lines := line(zero, strings.Repeat("a", 40), "refs/heads/main") + line(zero, zero, "refs/heads/missing")
	cert, key := signedPush(t, lines)
	s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
	owns := policy.NewSignerChecker(s.Reader, s.Directory, nil).Owns
	principal := authn.Principal{Subject: authn.HumanSubject(signerkeystest.Issuer, "alice")}
	req := push.Request{Principal: principal, AccountID: s.AccountID, Lines: cert.Updates}
	formats := []string{"rsa-sha2-512"}
	if got, format, err := cert.Verify(t.Context(), req, formats, owns); err != nil || got != key || format != formats[0] {
		t.Fatalf("got %+v, %q, %v, want registered key and %q", got, format, err, formats[0])
	}
	refuse := func(name string, c push.Certificate, r push.Request, allowed []string) {
		t.Helper()
		got, format, err := c.Verify(t.Context(), r, allowed, owns)
		if !errors.Is(err, push.ErrCertificate) || err.Error() != "push certificate refused" || got != (sshsig.Key{}) || format != "" {
			t.Errorf("%s: got %+v, %q, %v, want generic refusal", name, got, format, err)
		}
	}
	refuse("format disabled", cert, req, nil)
	refuse("other RSA format", cert, req, []string{"rsa-sha2-256"})
	refuse("composite required", cert, req, []string{"ssh-mldsa44-ed25519"})
	other := req
	other.AccountID = ""
	refuse("no checked account", cert, other, formats)
	other.AccountID = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	refuse("other account", cert, other, formats)
	other = req
	other.Principal.Subject = "serviceaccount:alice"
	refuse("nonhuman", cert, other, formats)
	other = req
	other.Lines, _, _ = bytes.Cut(cert.Updates, []byte(line(zero, zero, "refs/heads/missing")))
	refuse("missing delete", cert, other, formats)
	bad := cert
	bad.Updates = other.Lines
	refuse("partial match", bad, other, formats)
	bad = cert
	bad.Payload = bytes.Replace(cert.Payload, []byte("test"), []byte("other"), 1)
	refuse("changed nonce", bad, req, formats)
	s.Suspend(t)
	refuse("suspended before retry", cert, req, formats)
}

func TestPushCertificateDeadline(t *testing.T) {
	cert, key := signedPush(t, line(zero, zero, "refs/heads/missing"))
	synctest.Test(t, func(t *testing.T) {
		live := fake.New(nil)
		s := signerkeystest.Register(t, live, fake.New(nil), key)
		owns := policy.NewSignerChecker(s.Reader, s.Directory, nil).Owns
		principal := authn.Principal{Subject: authn.HumanSubject(signerkeystest.Issuer, "alice")}
		req := push.Request{Principal: principal, AccountID: s.AccountID, Lines: cert.Updates}
		for _, limit := range []time.Duration{30 * time.Second, time.Second} {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			// Delay the final read after the directory check.
			live.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Skip: 1, Times: 1, Fault: fake.Delay(15 * time.Second)})
			start := time.Now()
			_, _, err := cert.Verify(ctx, req, []string{"rsa-sha2-512"}, owns)
			cancel()
			if !errors.Is(err, push.ErrCertificate) || time.Since(start) != min(limit, 10*time.Second) {
				t.Fatalf("verification took %v, got %v", time.Since(start), err)
			}
		}
	})
}

// A certificate must cover even the deletes that never reach the WAL.
func TestPushCertificateHook(t *testing.T) {
	e := newEnv(t)
	tip := e.commit()
	create, drop := line(zero, tip, "refs/heads/new"), line(zero, zero, "refs/heads/missing")
	cert, key := signedPush(t, create+drop)
	s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
	before := e.keys()
	e.inCache(func(dir string, snap manifest.Snapshot) {
		req := push.Request{
			Git: e.runner(), GitDir: dir, Snapshot: snap, RepoID: e.id, WAL: e.w,
			Quarantine: e.quarantine(dir, []string{tip}), Refs: policy.RefChecker{},
			Principal: authn.Principal{Subject: authn.HumanSubject(signerkeystest.Issuer, "alice")},
			AccountID: s.AccountID, Certificate: &cert, Lines: cert.Updates,
			OwnsSigner: policy.NewSignerChecker(s.Reader, s.Directory, nil).Owns,
		}
		req.Admit = admitFunc(func(context.Context, *margitv1.AdmissionRequest) error { return admission.ErrDenied })
		if err := push.Commit(t.Context(), req); !errors.Is(err, admission.ErrDenied) {
			t.Fatalf("want admission first, got %v", err)
		}
		req.Admit = e.admit
		if err := push.Commit(t.Context(), req); !errors.Is(err, push.ErrCertificate) {
			t.Fatalf("no formats: %v", err)
		}
		req.CertificateFormats = []string{"rsa-sha2-512"}
		for _, lines := range []string{create, drop, drop + create, "bad\n"} {
			req.Lines = []byte(lines)
			if err := push.Commit(t.Context(), req); !errors.Is(err, push.ErrCertificate) {
				t.Fatalf("mismatched hook: %v", err)
			}
		}
		if !slices.Equal(e.keys(), before) {
			t.Fatal("uploaded objects on refusal")
		}
		req.Lines = cert.Updates
		if err := push.Commit(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	})
	if refs := e.refs(); len(refs) != 1 || refs["refs/heads/new"] != tip {
		t.Errorf("refs = %v", refs)
	}
}

func TestPushCertificateNoop(t *testing.T) {
	e := newEnv(t)
	cert, key := signedPush(t, line(zero, zero, "refs/heads/missing"))
	s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
	before := e.keys()
	e.inCache(func(dir string, snap manifest.Snapshot) {
		req := push.Request{
			Git: e.runner(), GitDir: dir, Snapshot: snap, RepoID: e.id, WAL: e.w, Admit: e.admit, Refs: policy.RefChecker{},
			Principal: authn.Principal{Subject: authn.HumanSubject(signerkeystest.Issuer, "alice")},
			AccountID: s.AccountID, Lines: cert.Updates, Certificate: &cert, CertificateFormats: []string{"rsa-sha2-512"},
			OwnsSigner: policy.NewSignerChecker(s.Reader, s.Directory, nil).Owns,
		}
		if err := push.Commit(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		s.Suspend(t)
		if err := push.Commit(t.Context(), req); !errors.Is(err, push.ErrCertificate) {
			t.Fatalf("no-op by suspended signer: %v", err)
		}
	})
	if !slices.Equal(e.keys(), before) {
		t.Fatal("no-op created objects")
	}
}

// A newer manifest needs a fresh trust check. A lost reply to the same CAS
// needs only the usual read-back, even when it cannot resolve the outcome.
func TestPushCertificateRetry(t *testing.T) {
	const main = "refs/heads/main"
	for _, mode := range []string{"retry", "suspended", "removed", "lost reply", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			tip := e.commit()
			e.mustPush(line(zero, tip, main), []string{tip})
			snap := e.manifest()
			cert, key := signedPush(t, line(tip, zero, main)+line(zero, zero, "refs/heads/missing"))
			s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
			owns := policy.NewSignerChecker(s.Reader, s.Directory, nil).Owns
			principal := authn.Principal{Subject: authn.HumanSubject(signerkeystest.Issuer, "alice")}
			lost := mode == "lost reply" || mode == "unknown"
			if !lost {
				e.mustPush(line(zero, tip, "refs/heads/dev"), nil)
			}
			checks := 0
			e.inCache(func(dir string, _ manifest.Snapshot) {
				if lost {
					e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(e.id), Times: 1, Fault: fake.DropResponse()})
					if mode == "unknown" {
						e.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(e.id), Times: 1, Fault: fake.Fail(manifest.ErrSchemaVersion)})
					}
				}
				err := push.Commit(t.Context(), push.Request{
					Git: e.runner(), GitDir: dir, Snapshot: snap, RepoID: e.id, WAL: e.w, Admit: e.admit, Refs: policy.RefChecker{},
					Principal: principal, AccountID: s.AccountID, Lines: cert.Updates, Certificate: &cert, CertificateFormats: []string{"rsa-sha2-512"},
					OwnsSigner: func(ctx context.Context, id string, k sshsig.Key) bool {
						checks++
						return owns(ctx, id, k)
					},
					Retried: func() {
						switch mode {
						case "suspended":
							s.Suspend(t)
						case "removed":
							if _, removed, err := s.Keys.Remove(t.Context(), s.Operator, key.Fingerprint, func(string) (bool, error) { return true, nil }); err != nil || !removed {
								t.Fatalf("remove: %v, %v", removed, err)
							}
						}
					},
				})
				switch mode {
				case "suspended", "removed":
					if !errors.Is(err, wal.ErrConflict) || !strings.Contains(err.Error(), push.ErrCertificate.Error()) || e.refs()[main] != tip {
						t.Fatalf("want trust conflict with main unchanged, got %v", err)
					}
				case "unknown":
					if !errors.Is(err, wal.ErrUnknownOutcome) {
						t.Fatalf("want unknown, got %v", err)
					}
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
			})
			if lost && checks != 1 || !lost && checks != 2 {
				t.Errorf("%d trust checks", checks)
			}
			if mode == "suspended" || mode == "removed" {
				return
			}
			es := e.manifest().Manifest.GetEntries()
			_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(nil)), e.id, es[len(es)-1])
			c := entry.GetPush().GetCertificate()
			if err != nil || entry.GetActor() != principal.Subject || entry.GetActorAccountId() != s.AccountID || len(entry.GetPush().GetUpdates()) != 1 ||
				!bytes.Equal(c.GetFingerprint(), key.Fingerprint[:]) || c.GetSignatureFormat() != "rsa-sha2-512" || e.refs()[main] != "" {
				t.Fatalf("signed deletion: %v, %v", entry, err)
			}
		})
	}
}
