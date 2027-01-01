package sshlogin_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func checkEvents(t *testing.T, st *fake.Store, v *signing.Verifier, n int, want *margitv1.SSHLoginKeysChanged) {
	t.Helper()
	count := 0
	matched := want == nil
	for entry, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), st, v, entry.Key)
		if err != nil {
			t.Fatal(err)
		}
		if e.GetActor() != "operator" || e.GetActorTokenId() != "" || e.GetRequestId() != "" || e.GetSshLoginKeysChanged() == nil {
			t.Error("wrong operator or registry event")
		}
		matched = matched || proto.Equal(e.GetSshLoginKeysChanged(), want)
		count++
	}
	if !matched {
		t.Error("missing proposed registry change")
	}
	if count != n {
		t.Errorf("got %d audit events, want %d", count, n)
	}
}

func TestInitialize(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	if err := w.Initialize(t.Context(), false); err == nil || !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("without confirmation: %v", err)
	}
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondCreateOnly, Fault: fake.DropResponse()})
	if err := w.Initialize(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	got, _, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command)
	if err != nil || got.GetGeneration() != 1 || len(got.GetKeys()) != 0 {
		t.Fatalf("read initial registry: %v", err)
	}
	if sshlogin.NewWriter(st, signingtest.Signer(), v, directory).Initialize(t.Context(), true) == nil {
		t.Fatal("initialized over an existing registry")
	}
	if err := st.Delete(t.Context(), sshlogin.Key); err != nil {
		t.Fatal(err)
	}
	if w.Initialize(t.Context(), true) == nil {
		t.Fatal("recreated a missing registry")
	}
	checkEvents(t, st, v, 1, &margitv1.SSHLoginKeysChanged{
		Operation: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT, DirectoryId: directory, Epoch: got.GetEpoch(), Generation: 1,
	})
}

func TestSign(t *testing.T) {
	trust := fake.New(nil)
	fresh := signingtest.NewSigner(t)
	var ids []string
	for _, s := range []*signing.Signer{fresh, signingtest.Signer()} {
		if _, err := signing.Publish(t.Context(), trust, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
		for _, k := range s.PublicKeys() {
			ids = append(ids, signing.KeyID(k))
		}
	}
	before := registry(3)
	before.GetKeys()[0].Grant = grant()
	before.GetKeys()[1].Revoked, before.GetKeys()[1].Exempt = true, true

	for name, fault := range map[string]fake.Fault{
		"acknowledged": {}, "lost reply": fake.DropResponse(), "repeated delivery": fake.FailAfter(objectstore.ErrPreconditionFailed),
	} {
		t.Run(name, func(t *testing.T) {
			st := fake.New(nil)
			old := registryBytes(t, before)
			putRegistry(t, st, old)
			st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fault})
			w := sshlogin.NewWriter(st, fresh, signing.NewVerifier(trust, ids, nil), directory)
			if err := w.Sign(t.Context()); err != nil {
				t.Fatal(err)
			}
			// Retire the old signer. Both the registry and its event must still verify.
			v := signing.NewVerifier(trust, ids[:2], nil)
			got, _, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command)
			if err != nil || bytes.Equal(got.GetWriterToken(), before.GetWriterToken()) {
				t.Fatalf("read re-signed registry: %v", err)
			}
			want := proto.CloneOf(before)
			want.Generation++
			want.WriterToken = got.GetWriterToken()
			if !proto.Equal(got, want) {
				t.Error("re-sign changed the registry")
			}
			putRegistry(t, st, old)
			if !errors.Is(w.Sign(t.Context()), sshlogin.ErrDisabled) {
				t.Error("accepted a rollback after signing")
			}
			checkEvents(t, st, v, 1, &margitv1.SSHLoginKeysChanged{
				Operation: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, DirectoryId: directory, Epoch: before.GetEpoch(), Generation: 2,
			})
		})
	}
}

func TestWriteRefused(t *testing.T) {
	down := errors.New("unavailable")
	v := signingtest.Verifier(t, fake.New(nil))
	st := fake.New(nil)
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(down)})
	if !errors.Is(w.Initialize(t.Context(), true), down) {
		t.Error("failed probe treated as absence")
	}
	if err := w.Initialize(t.Context(), true); err == nil || !strings.Contains(err.Error(), "fresh writer") {
		t.Fatalf("second attempt after failed probe: %v", err)
	}
	if !errors.Is(w.Sign(t.Context()), sshlogin.ErrDisabled) {
		t.Error("signed a missing registry")
	}
	st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(down)})
	w = sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	if !errors.Is(w.Initialize(t.Context(), true), down) {
		t.Error("initialized without audit")
	}
	if _, err := st.Get(t.Context(), sshlogin.Key, ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Error("failed audit left a registry")
	}
	old := registry(1)
	version := putRegistry(t, st, registryBytes(t, old))
	if !errors.Is(w.Sign(t.Context()), down) {
		t.Error("signed without audit")
	}
	if _, got, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command); err != nil || got != version {
		t.Errorf("registry changed after failed audit: %v", err)
	}
	old.Generation = math.MaxUint64
	putRegistry(t, st, registryBytes(t, old))
	if err := w.Sign(t.Context()); err == nil || errors.Is(err, down) {
		t.Errorf("generation overflow: %v", err)
	}
	putRegistry(t, st, []byte("corrupt"))
	if !errors.Is(w.Sign(t.Context()), sshlogin.ErrDisabled) {
		t.Error("signed corrupt data")
	}
	checkEvents(t, st, v, 0, nil)
}

func TestWriteFailure(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	keys := registry(2)
	keys.GetKeys()[1].Revoked = true
	old := putRegistry(t, st, registryBytes(t, keys))
	bad := sshlogin.NewWriter(st, signingtest.NewSigner(t), v, directory)
	if !errors.Is(bad.Sign(t.Context()), signing.ErrSignature) {
		t.Error("re-signed with an untrusted key")
	}
	if err := bad.RevokeAsOperator(t.Context(), sshsig.Fingerprint(keys.GetKeys()[0].GetFingerprint())); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("revocation with an untrusted key: %v", err)
	}
	if err := bad.Exempt(t.Context(), sshsig.Fingerprint(keys.GetKeys()[1].GetFingerprint())); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("exemption with an untrusted key: %v", err)
	}
	checkEvents(t, st, v, 0, nil)
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	refused := errors.New("write refused")
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(refused)})
	if err := w.Sign(t.Context()); !errors.Is(err, refused) || errors.Is(err, sshlogin.ErrUnknownOutcome) {
		t.Errorf("definite failure: %v", err)
	}
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	// A refused second event stops the retry and leaves the first outcome unknown.
	st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Skip: 1, Fault: fake.Fail(refused)})
	if err := w.Sign(t.Context()); !errors.Is(err, sshlogin.ErrUnknownOutcome) || !errors.Is(err, refused) {
		t.Errorf("audit refused after uncertain write: %v", err)
	}
	if _, got, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command); err != nil || got != old {
		t.Errorf("unexpected resend: %v", err)
	}
	checkEvents(t, st, v, 2, nil)
}

func TestCompetingWrites(t *testing.T) {
	for _, op := range []string{"init", "sign"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				cond := fake.CondCreateOnly
				if op == "sign" {
					putRegistry(t, st, registryBytes(t, registry(1)))
					cond = fake.CondIfMatch
				}
				write := func() error {
					w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
					if op == "sign" {
						return w.Sign(t.Context())
					}
					return w.Initialize(t.Context(), true)
				}
				st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: cond, Times: 1, Fault: fake.Delay(time.Second)})
				done := make(chan error, 1)
				go func() { done <- write() }()
				synctest.Wait()
				checkEvents(t, st, v, 1, nil)
				if err := write(); err != nil {
					t.Fatal(err)
				}
				r := sshlogin.NewReader(st, v, directory)
				first, winner, err := r.Read(t.Context(), sshlogin.Command)
				if err != nil {
					t.Fatal(err)
				}
				err = <-done
				got, current, readErr := r.Read(t.Context(), sshlogin.Command)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if op == "init" {
					if !errors.Is(err, sshlogin.ErrUnknownOutcome) || current != winner {
						t.Errorf("losing initializer: %v", err)
					}
					checkEvents(t, st, v, 2, nil)
					return
				}
				if err != nil || got.GetGeneration() != 3 || bytes.Equal(got.GetWriterToken(), first.GetWriterToken()) {
					t.Errorf("retry after competing signature: %v", err)
				}
				checkEvents(t, st, v, 3, nil)
			})
		})
	}
}

// A change made during backoff must survive re-signing. A new epoch
// instead disables the reader and stops the operation.
func TestSignRetry(t *testing.T) {
	for _, change := range []string{"revocation", "new epoch"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				keys := registry(1)
				keys.GetKeys()[0].Grant = grant()
				putRegistry(t, st, registryBytes(t, keys))
				st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				done := make(chan error, 1)
				go func() { done <- w.Sign(t.Context()) }()
				synctest.Wait()
				checkEvents(t, st, v, 1, nil)
				keys.Generation++
				keys.GetWriterToken()[0]++
				keys.GetKeys()[0].Grant = nil
				keys.GetKeys()[0].Revoked = true
				if change == "new epoch" {
					keys.Epoch = account
				}
				putRegistry(t, st, registryBytes(t, keys))
				err := <-done
				if change == "new epoch" {
					if !errors.Is(err, sshlogin.ErrUnknownOutcome) || !errors.Is(err, sshlogin.ErrDisabled) {
						t.Errorf("changed epoch: %v", err)
					}
					checkEvents(t, st, v, 1, nil)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				got, _, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command)
				keys.Generation++
				keys.WriterToken = got.GetWriterToken()
				if err != nil || !proto.Equal(got, keys) {
					t.Errorf("revocation lost on retry: %v", err)
				}
				checkEvents(t, st, v, 2, &margitv1.SSHLoginKeysChanged{
					Operation: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, DirectoryId: directory, Epoch: keys.GetEpoch(), Generation: 3,
				})
			})
		})
	}
}

func TestSignRetryTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		v := signingtest.Verifier(t, fake.New(nil))
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		putRegistry(t, st, registryBytes(t, registry(1)))
		st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		start := time.Now()
		err := w.Sign(t.Context())
		if !errors.Is(err, sshlogin.ErrUnknownOutcome) || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 30*time.Second {
			t.Errorf("signing stopped after %v: %v", time.Since(start), err)
		}
	})
}

func TestOperatorChanges(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	r := sshlogin.NewReader(st, v, directory)
	want := registry(2)
	k := want.GetKeys()[1]
	g := grant()
	k.Grant = g
	fp := sshsig.Fingerprint(k.GetFingerprint())
	putRegistry(t, st, registryBytes(t, want))
	if w.Exempt(t.Context(), fp) == nil || w.RevokeAsOperator(t.Context(), sshsig.Fingerprint{}) == nil {
		t.Fatal("exempted an active key or revoked a missing one")
	}
	refused := errors.New("unavailable")
	st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.Fail(refused)})
	if err := w.RevokeAsOperator(t.Context(), fp); !errors.Is(err, refused) {
		t.Fatalf("revoke without audit: %v", err)
	}
	checkEvents(t, st, v, 0, nil)
	check := func(op margitv1.SSHLoginOperation, n int, revoked *margitv1.SSHGrant) {
		t.Helper()
		got, _, err := r.Read(t.Context(), sshlogin.Command)
		if err != nil {
			t.Fatal(err)
		}
		event := got.GetKeys()[1].GetEventId()
		if event == k.GetEventId() || bytes.Equal(got.GetWriterToken(), want.GetWriterToken()) {
			t.Error("unchanged event ID or writer token")
		}
		k.EventId, k.Revoked, k.Grant = event, true, nil
		k.Exempt = op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT
		want.Generation++
		want.WriterToken = got.GetWriterToken()
		if !proto.Equal(got, want) {
			t.Fatal("unexpected registry change")
		}
		body := &margitv1.SSHLoginKeysChanged{
			Operation: op, DirectoryId: directory, Generation: got.GetGeneration(), Epoch: got.GetEpoch(),
			Fingerprint: fp[:], Algorithm: k.GetAlgorithm(), AccountId: k.GetAccountId(),
			GrantTokenId: revoked.GetTokenId(), GrantExpires: revoked.GetExpiresAt(),
		}
		_, e, err := audit.Read(t.Context(), st, v, audit.Prefix+event)
		if err != nil || !proto.Equal(body, e.GetSshLoginKeysChanged()) {
			t.Fatalf("wrong event on tombstone: %v", err)
		}
		checkEvents(t, st, v, n, body)
	}
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()})
	if err := w.RevokeAsOperator(t.Context(), fp); err != nil {
		t.Fatal(err)
	}
	check(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE, 1, g)
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.FailAfter(objectstore.ErrPreconditionFailed)})
	if err := w.Exempt(t.Context(), fp); err != nil {
		t.Fatal(err)
	}
	if err := w.Exempt(t.Context(), fp); err != nil {
		t.Fatal(err)
	}
	if err := w.RevokeAsOperator(t.Context(), fp); err != nil {
		t.Fatal(err)
	}
	check(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT, 2, nil)
}

func TestOperatorChangeRetry(t *testing.T) {
	for _, race := range []string{"other key", "lost reply", "renewal"} {
		t.Run(race, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				r := sshlogin.NewReader(st, v, directory)
				keys := registry(2)
				putRegistry(t, st, registryBytes(t, keys))
				fp := sshsig.Fingerprint(keys.GetKeys()[0].GetFingerprint())
				fault := fake.Delay(time.Second)
				if race == "lost reply" {
					fault = fake.DropResponse()
				}
				st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fault})
				done := make(chan error, 1)
				go func() { done <- w.RevokeAsOperator(t.Context(), fp) }()
				synctest.Wait()
				checkEvents(t, st, v, 1, nil)
				before, _, err := r.Read(t.Context(), sshlogin.Command)
				if err != nil {
					t.Fatal(err)
				}
				// Replace the writer token before read-back, either changing the
				// same key or preserving it in a later generation.
				target := before.GetKeys()[1]
				if race == "renewal" {
					target = before.GetKeys()[0]
				}
				target.Grant = grant()
				target.EventId = account
				before.GetWriterToken()[0]++
				before.Generation++
				current := putRegistry(t, st, registryBytes(t, before))
				err = <-done
				got, version, readErr := r.Read(t.Context(), sshlogin.Command)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if race == "renewal" {
					if !errors.Is(err, sshlogin.ErrUnknownOutcome) || version != current {
						t.Errorf("wrote over a renewal: %v", err)
					}
					checkEvents(t, st, v, 1, nil)
					return
				}
				if err != nil || !got.GetKeys()[0].GetRevoked() || got.GetGeneration() != 3 || !proto.Equal(got.GetKeys()[1], target) {
					t.Fatalf("revocation and concurrent change: %v", err)
				}
				if race == "lost reply" {
					checkEvents(t, st, v, 1, nil)
					return
				}
				checkEvents(t, st, v, 2, &margitv1.SSHLoginKeysChanged{
					Operation:   margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE,
					DirectoryId: directory, Epoch: got.GetEpoch(), Generation: 3, Fingerprint: fp[:],
					Algorithm: got.GetKeys()[0].GetAlgorithm(), AccountId: got.GetKeys()[0].GetAccountId(),
				})
			})
		})
	}
}

func TestConcurrentOperatorChange(t *testing.T) {
	for _, race := range []string{"revoke twice", "exempt twice", "exempt after lost revocation"} {
		t.Run(race, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				a := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				b := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				r := sshlogin.NewReader(st, v, directory)
				keys := registry(1)
				k := keys.GetKeys()[0]
				fp := sshsig.Fingerprint(k.GetFingerprint())
				first, second := a.RevokeAsOperator, b.RevokeAsOperator
				fault := fake.Delay(time.Second)
				switch race {
				case "exempt twice":
					k.Revoked = true
					first, second = a.Exempt, b.Exempt
				case "exempt after lost revocation":
					fault = fake.DropResponse()
					second = b.Exempt
				}
				putRegistry(t, st, registryBytes(t, keys))
				st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fault})
				done := make(chan error, 1)
				go func() { done <- first(t.Context(), fp) }()
				synctest.Wait()
				if err := second(t.Context(), fp); err != nil {
					t.Fatal(err)
				}
				_, winner, err := r.Read(t.Context(), sshlogin.Command)
				if err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatalf("requested state already in effect: %v", err)
				}
				got, current, err := r.Read(t.Context(), sshlogin.Command)
				if err != nil || current != winner || !got.GetKeys()[0].GetRevoked() || got.GetKeys()[0].GetExempt() != (race != "revoke twice") {
					t.Fatalf("concurrent change lost: %v", err)
				}
				checkEvents(t, st, v, 2, nil)
			})
		})
	}
}
