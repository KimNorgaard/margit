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
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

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
	sig := signed(t, "rsa2048", "refs/heads/main")
	live := fake.New(nil)
	s := signerkeystest.Register(t, live, fake.New(nil), sig.Key)
	pins := policy.SignerPins{sig.Ref: {sig.Key.Fingerprint: s.AccountID}}
	checker := policy.NewSignerChecker(s.Reader, s.Directory, []string{"rsa-sha2-512", "ssh-ed25519"})
	return signingBranch{live, s.Keys, s.Directory, s.Operator, s.AccountID, sig, pins, checker}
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
	bob, err := b.dir.GetOrBind(ctx, b.operator, signerkeystest.Issuer, "bob")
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
	if _, err := accounts.NewAdministrator(b.dir).Suspend(ctx, b.operator, authn.HumanSubject(signerkeystest.Issuer, "alice")); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, check())
}

func TestSignerOwnership(t *testing.T) {
	b := newSigningBranch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// No commit formats enabled. The push has its own allowlist.
	owns := policy.NewSignerChecker(b.keys, b.dir, nil).Owns
	key := b.sig.Key
	if !owns(ctx, b.alice, key) {
		t.Fatal("registered owner refused")
	}
	wrong := key
	wrong.Algorithm = "ssh-ed25519"
	if owns(t.Context(), b.alice, key) || owns(ctx, b.alice, wrong) || owns(ctx, "", key) {
		t.Fatal("accepted missing deadline, wrong key type or missing owner")
	}
	if _, _, err := b.keys.Remove(ctx, b.operator, key.Fingerprint, func(string) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if owns(ctx, b.alice, key) {
		t.Error("removed signer accepted")
	}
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
		// Push certificates share these four slots with commit checks.
		cert, cancelCert := context.WithTimeout(t.Context(), time.Second/2)
		defer cancelCert()
		if b.checker.Owns(cert, b.alice, b.sig.Key) || cert.Err() == nil {
			t.Error("push certificate didn't wait for a slot")
		}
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

// The same update needs the same signature on both paths, regardless of
// which principal passed admission. An unrelated branch needs no evidence.
func TestSignerAdmission(t *testing.T) {
	b := newSigningBranch(t)
	c := policy.RefChecker{Signers: b.checker}
	move := ref("old", "new", b.sig.Ref)
	open := ref("old", "new", "refs/heads/open")
	p := refPolicy()
	pin := &margitv1.RequiredSSHSigner{AccountId: b.alice, Fingerprint: b.sig.Key.Fingerprint[:]}
	p.Rules[0] = &margitv1.RefPolicyRule{Ref: move.GetRef(), RequiredSshSigners: []*margitv1.RequiredSSHSigner{pin}}
	check := func(git admission.GitChecks, allowed bool) {
		t.Helper()
		for _, err := range []error{
			c.CheckRefs(t.Context(), p, []*margitv1.RefUpdate{open, move}, git),
			c.CheckMerge(t.Context(), p, move, git, nil, nil),
		} {
			if !allowed {
				wantRefusal(t, err)
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
	git := admission.GitChecks{IsAncestor: ancestry}
	check(git, false)
	wantRefusal(t, c.CheckRefs(t.Context(), p, []*margitv1.RefUpdate{ref("", "new", b.sig.Ref)}, git))
	if err := c.CheckRefs(t.Context(), p, []*margitv1.RefUpdate{open}, git); err != nil {
		t.Fatal(err)
	}
	var sigs []admission.CommitSignature
	var failure error
	git.Signatures = func(_ context.Context, moves []*margitv1.RefUpdate) ([]admission.CommitSignature, error) {
		if len(moves) != 1 || string(moves[0].GetRef()) != b.sig.Ref {
			t.Fatalf("signed moves %v, want only %v", moves, move)
		}
		return sigs, failure
	}
	check(git, false)
	b.sig.OID = "new"
	sigs = []admission.CommitSignature{b.sig}
	check(git, true)
	c.Signers = nil
	check(git, false)
	c.Signers = policy.NewSignerChecker(b.keys, b.dir, nil)
	check(git, false)
	c.Signers = b.checker
	failure = errors.New("private Git diagnostic")
	check(git, false)
	failure = nil
	other := signed(t, "ed25519", b.sig.Ref)
	if _, _, err := b.keys.Add(t.Context(), b.operator, b.alice, other.Key, "other"); err != nil {
		t.Fatal(err)
	}
	other.OID = "new"
	sigs[0] = other
	check(git, false)
	sigs[0] = b.sig
	if _, err := accounts.NewAdministrator(b.dir).Suspend(t.Context(), b.operator, authn.HumanSubject(signerkeystest.Issuer, "alice")); err != nil {
		t.Fatal(err)
	}
	check(git, false)
}

func TestSignerAdmissionBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newSigningBranch(t)
		c := policy.RefChecker{Signers: b.checker}
		b.sig.OID = "new"
		second := b.sig
		second.Ref = "refs/heads/next"
		moves := []*margitv1.RefUpdate{ref("old", "new", b.sig.Ref), ref("old", "new", second.Ref)}
		pins := []*margitv1.RequiredSSHSigner{{AccountId: b.alice, Fingerprint: b.sig.Key.Fingerprint[:]}}
		p := &margitv1.RefPolicy{Revision: b.alice, Rules: []*margitv1.RefPolicyRule{
			{Ref: moves[0].GetRef(), RequiredSshSigners: pins},
			{Ref: moves[1].GetRef(), RequiredSshSigners: pins},
		}}
		for _, limit := range []time.Duration{30 * time.Second, 2 * time.Second} {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			budget := min(limit, 10*time.Second)
			start := time.Now()
			git := admission.GitChecks{IsAncestor: ancestry, Signatures: func(ctx context.Context, batch []*margitv1.RefUpdate) ([]admission.CommitSignature, error) {
				if len(batch) != len(moves) {
					t.Fatalf("got %d updates in batch, want both branches", len(batch))
				}
				if d, ok := ctx.Deadline(); !ok || d.Sub(start) != budget {
					t.Fatalf("Git deadline %v, want %v", d, start.Add(budget))
				}
				time.Sleep(budget - time.Second)
				return []admission.CommitSignature{b.sig, second}, nil
			}}
			b.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Delay(2 * time.Second)})
			wantRefusal(t, c.CheckRefs(ctx, p, moves, git))
			cancel()
			if got := time.Since(start); got != budget {
				t.Fatalf("Git and trust took %s, want %s", got, budget)
			}
		}
	})
}
