package policy_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

const signerIssuer = "https://idp.example"

type signingBranch struct {
	live     *fake.Store
	keys     *signerkeys.Repository
	dir      *accounts.Repository
	operator wal.Actor
	alice    string
	sig      admission.CommitSignature
	pins     policy.SignerPins
	checker  *policy.SignerChecker
}

func newSigningBranch(t *testing.T) signingBranch {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	live := fake.New(nil)
	cfg := accounts.Config{
		DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 1,
		Issuer: signerIssuer, BrowserClientID: "browser", CLIClientID: "cli",
	}
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: fake.New(nil), Verifier: v, Config: cfg})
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
	alice, err := dir.GetOrBind(t.Context(), op, signerIssuer, "alice")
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
	sig := signed(t, "rsa2048", "refs/heads/main")
	if _, _, err := keys.Add(t.Context(), op, alice, sig.Key, "first"); err != nil {
		t.Fatal(err)
	}
	pins := policy.SignerPins{sig.Ref: {sig.Key.Fingerprint: alice}}
	// Use a different pod for changes so a local write cannot invalidate the reader's cache.
	checker := policy.NewSignerChecker(signerkeys.New(o), dir, []string{"rsa-sha2-512", "ssh-ed25519"})
	return signingBranch{live, keys, dir, op, alice, sig, pins, checker}
}

func signed(t *testing.T, name, ref string) admission.CommitSignature {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "sshsig", "testdata", name+".commit"))
	if err != nil {
		t.Fatal(err)
	}
	key, format, err := sshsig.VerifyCommit(raw)
	if err != nil {
		t.Fatal(err)
	}
	return admission.CommitSignature{Ref: ref, OID: name, Key: key, Format: format}
}

func wantRefusal(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, admission.ErrDenied) || err.Error() != "admission: denied: could not verify required SSH signatures" {
		t.Errorf("got %v, want generic signature refusal", err)
	}
}

func TestSignerChecker(t *testing.T) {
	b := newSigningBranch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	batch := make([]admission.CommitSignature, 1, 3)
	batch[0] = b.sig
	check := b.checker.Check
	if err := check(ctx, b.pins, batch); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, check(t.Context(), b.pins, batch))
	wantRefusal(t, check(ctx, nil, nil))
	wantRefusal(t, check(ctx, b.pins, nil))
	for _, formats := range [][]string{nil, {"ssh-rsa"}, {"rsa-sha2-256"}} {
		wantRefusal(t, policy.NewSignerChecker(b.keys, b.dir, formats).Check(ctx, b.pins, batch))
	}
	bob, err := b.dir.GetOrBind(ctx, b.operator, signerIssuer, "bob")
	if err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, check(ctx, policy.SignerPins{b.sig.Ref: {b.sig.Key.Fingerprint: bob}}, batch))

	// Another registered key of the same account has to be pinned separately on each branch.
	next := signed(t, "ed25519", "refs/heads/next")
	b.pins[next.Ref] = map[sshsig.Fingerprint]string{next.Key.Fingerprint: b.alice}
	wantRefusal(t, check(ctx, b.pins, batch))
	batch = append(batch, next)
	wantRefusal(t, check(ctx, b.pins, batch))
	if _, _, err := b.keys.Add(ctx, b.operator, b.alice, next.Key, "second"); err != nil {
		t.Fatal(err)
	}
	if err := check(ctx, b.pins, batch); err != nil {
		t.Fatal(err)
	}
	next.Ref = b.sig.Ref
	batch = append(batch, next)
	wantRefusal(t, check(ctx, b.pins, batch))
	b.pins[b.sig.Ref][next.Key.Fingerprint] = b.alice
	if err := check(ctx, b.pins, batch); err != nil {
		t.Fatalf("rotation: %v", err)
	}
	delete(b.pins[b.sig.Ref], b.sig.Key.Fingerprint)
	wantRefusal(t, check(ctx, b.pins, batch))
}

func TestSignerReads(t *testing.T) {
	b := newSigningBranch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func() error { return b.checker.Check(ctx, b.pins, []admission.CommitSignature{b.sig}) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{signerkeys.Key, accounts.Key} {
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
		wantRefusal(t, check())
	}
	if _, _, err := b.keys.Remove(ctx, b.operator, b.sig.Key.Fingerprint, func(string) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, check())
	if _, _, err := b.keys.Add(ctx, b.operator, b.alice, b.sig.Key, "again"); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.NewAdministrator(b.dir).Suspend(ctx, b.operator, authn.HumanSubject(signerIssuer, "alice")); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, check())
}

func TestSignerSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newSigningBranch(t)
		check := func(ctx context.Context) error {
			return b.checker.Check(ctx, b.pins, []admission.CommitSignature{b.sig})
		}
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 4, Fault: fake.Delay(2 * time.Second)})
		long, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if err := check(long); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		short, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		wantRefusal(t, check(short))
		if short.Err() == nil {
			t.Error("didn't wait for a slot")
		}
		wg.Wait()
		if err := check(long); err != nil {
			t.Fatal(err)
		}
		// The last GET cannot run past the caller's remaining second.
		b.live.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Skip: 1, Fault: fake.Delay(2 * time.Second)})
		wantRefusal(t, check(long))
	})
}
