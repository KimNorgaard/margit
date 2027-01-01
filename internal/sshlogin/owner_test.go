package sshlogin_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func signedIn(at time.Time) sshlogin.Owner {
	g := grant()
	g.TokenId, g.SignedInAt, g.ExpiresAt = ulid.New(at), timestamppb.New(at), timestamppb.New(at.Add(8*time.Hour))
	return sshlogin.Owner{
		Actor: wal.Actor{Subject: g.GetSubject(), AccountID: account, TokenID: g.GetTokenId(), RequestID: ulid.New(at)},
		Epoch: registry(0).GetEpoch(), Grant: g, Recheck: func(context.Context) error { return nil },
	}
}

func TestOwnerChanges(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	r := sshlogin.NewReader(st, v, directory)
	want := registry(0)
	putRegistry(t, st, registryBytes(t, want))
	key := sshsig.Key{Algorithm: ssh.KeyAlgoED25519, Fingerprint: sshsig.Fingerprint{123}}
	k := &margitv1.SSHLoginKey{AccountId: account, Algorithm: key.Algorithm, Fingerprint: key.Fingerprint[:]}
	want.Keys = append(want.Keys, k)
	check := func(op margitv1.SSHLoginOperation, o sshlogin.Owner, g *margitv1.SSHGrant) {
		t.Helper()
		got, _, err := r.Read(t.Context(), sshlogin.Command)
		if err != nil || len(got.GetKeys()) != 1 {
			t.Fatalf("second pod: %v", err)
		}
		id := got.GetKeys()[0].GetEventId()
		if k.GetEventId() == id || bytes.Equal(want.GetWriterToken(), got.GetWriterToken()) {
			t.Fatal("reused event or writer token")
		}
		k.EventId = id
		want.Generation++
		want.WriterToken = got.GetWriterToken()
		if !proto.Equal(want, got) {
			t.Fatal("unexpected key or grant")
		}
		change := &margitv1.SSHLoginKeysChanged{
			Operation: op, Epoch: o.Epoch, DirectoryId: directory, Generation: want.GetGeneration(),
			Algorithm: key.Algorithm, Fingerprint: key.Fingerprint[:], AccountId: account, GrantTokenId: g.GetTokenId(),
			GrantExpires: g.GetExpiresAt(), Scopes: k.GetGrant().GetScopes(),
		}
		_, e, err := audit.Read(t.Context(), st, v, audit.Prefix+id)
		if err != nil || !proto.Equal(change, e.GetSshLoginKeysChanged()) || e.GetActor() != o.Actor.Subject ||
			e.GetActorTokenId() != o.Actor.TokenID || e.GetRequestId() != o.Actor.RequestID {
			t.Fatalf("wrong owner event: %v", err)
		}
	}
	now := time.Now()
	o := signedIn(now.Add(-time.Minute))
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()})
	if err := w.Add(t.Context(), o, key); err != nil {
		t.Fatal(err)
	}
	k.Grant = o.Grant
	check(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD, o, o.Grant)
	renewed := signedIn(now)
	renewed.Grant.Scopes = []string{"acme/app:read"}
	if err := w.Renew(t.Context(), renewed, key.Fingerprint, k.GetEventId()); err != nil {
		t.Fatal(err)
	}
	k.Grant = renewed.Grant
	check(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RENEW, renewed, renewed.Grant)
	revoker := signedIn(now)
	revoker.Grant = nil
	if err := w.Revoke(t.Context(), revoker, key.Fingerprint, k.GetEventId()); err != nil {
		t.Fatal(err)
	}
	k.Grant, k.Revoked = nil, true
	check(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE, revoker, renewed.Grant)
	if !errors.Is(w.Add(t.Context(), o, key), sshlogin.ErrRefused) ||
		!errors.Is(w.Renew(t.Context(), o, key.Fingerprint, k.GetEventId()), sshlogin.ErrRefused) ||
		!errors.Is(w.Revoke(t.Context(), o, key.Fingerprint, k.GetEventId()), sshlogin.ErrRefused) {
		t.Error("accepted a tombstone")
	}
}

func TestOwnerRefused(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	keys := registry(1)
	k := keys.GetKeys()[0]
	now := time.Now()
	k.AccountId, k.Grant = account, signedIn(now).Grant
	fp := sshsig.Fingerprint(k.GetFingerprint())
	before := putRegistry(t, st, registryBytes(t, keys))
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, sshlogin.ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	o := signedIn(now)
	check("same sign-in time", w.Renew(t.Context(), o, fp, k.GetEventId()))
	check("older sign-in", w.Renew(t.Context(), signedIn(now.Add(-time.Minute)), fp, k.GetEventId()))
	check("different event", w.Revoke(t.Context(), o, fp, account))
	check("missing", w.Revoke(t.Context(), o, sshsig.Fingerprint{}, k.GetEventId()))
	check("active", w.Add(t.Context(), o, sshsig.Key{Algorithm: k.GetAlgorithm(), Fingerprint: fp}))
	o.Actor.AccountID = directory
	check("other owner", w.Revoke(t.Context(), o, fp, k.GetEventId()))
	for name, edit := range map[string]func(*sshlogin.Owner){
		"missing check": func(o *sshlogin.Owner) { o.Recheck = nil },
		"epoch":         func(o *sshlogin.Owner) { o.Epoch = account },
		"request":       func(o *sshlogin.Owner) { o.Actor.RequestID = "" },
		"grant":         func(o *sshlogin.Owner) { o.Grant = nil },
		"subject":       func(o *sshlogin.Owner) { o.Grant.Subject += "x" },
		"token":         func(o *sshlogin.Owner) { o.Actor.TokenID = account },
		"scopes":        func(o *sshlogin.Owner) { o.Grant.Scopes = nil },
		"expired":       func(o *sshlogin.Owner) { *o = signedIn(now.Add(-8 * time.Hour)) },
	} {
		o := signedIn(now)
		edit(&o)
		check(name, w.Add(t.Context(), o, sshsig.Key{Algorithm: ssh.KeyAlgoED25519}))
	}
	if _, version, err := w.Reader().Read(t.Context(), sshlogin.Browser); err != nil || version != before {
		t.Fatal("changed registry on refusal")
	}
	checkEvents(t, st, v, 0, nil)
}

func TestOwnerLimit(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
	keys := registry(5)
	for _, k := range keys.GetKeys() {
		k.AccountId = account
	}
	putRegistry(t, st, registryBytes(t, keys))
	o := signedIn(time.Now())
	if !errors.Is(w.Add(t.Context(), o, sshsig.Key{Algorithm: ssh.KeyAlgoED25519}), sshlogin.ErrRefused) {
		t.Fatal("added sixth key")
	}
	checkEvents(t, st, v, 0, nil)
	// A restored active key has no grant. Renewal still works at capacity.
	k := keys.GetKeys()[0]
	if err := w.Renew(t.Context(), o, sshsig.Fingerprint(k.GetFingerprint()), k.GetEventId()); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerRecheck(t *testing.T) {
	for _, scenario := range []string{"before audit", "before put", "retry", "expired", "audit refused", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				before := putRegistry(t, st, registryBytes(t, registry(0)))
				denied := errors.New("access lost")
				o := signedIn(time.Now())
				want := denied
				count := 0
				switch scenario {
				case "retry":
					st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				case "audit refused":
					st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.Fail(denied)})
				case "expired":
					o = signedIn(time.Now().Add(time.Second - 8*time.Hour))
					want = sshlogin.ErrRefused
				case "disabled":
					want = sshlogin.ErrRefused
				}
				o.Recheck = func(ctx context.Context) error {
					count++
					if count == 1 && scenario == "before audit" || count == 2 && scenario == "before put" || count == 3 && scenario == "retry" {
						return denied
					}
					if count == 2 && scenario == "expired" {
						time.Sleep(time.Second)
					}
					if count == 2 && scenario == "disabled" {
						st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
						if _, _, err := w.Reader().Read(ctx, sshlogin.Command); !errors.Is(err, sshlogin.ErrDisabled) {
							t.Fatal(err)
						}
					}
					return nil
				}
				err := w.Add(t.Context(), o, sshsig.Key{Algorithm: ssh.KeyAlgoED25519})
				if !errors.Is(err, want) || errors.Is(err, sshlogin.ErrUnknownOutcome) != (scenario == "retry") {
					t.Fatalf("outcome: %v", err)
				}
				if _, version, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command); err != nil || version != before {
					t.Fatal("changed registry on refusal")
				}
				if scenario == "before audit" || scenario == "audit refused" {
					checkEvents(t, st, v, 0, nil)
				}
			})
		})
	}
}

func TestOwnerRevocation(t *testing.T) {
	for _, scenario := range []string{"waiting on browser read", "same key", "unrelated add", "lost add reply"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				st := fake.New(nil)
				v := signingtest.Verifier(t, fake.New(nil))
				w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
				keys := registry(1)
				k := keys.GetKeys()[0]
				k.AccountId = account
				putRegistry(t, st, registryBytes(t, keys))
				switch scenario {
				case "waiting on browser read":
					st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.Delay(time.Second)})
				case "lost add reply":
					st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()})
				default:
					st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Delay(time.Second)})
				}
				add := scenario == "unrelated add" || scenario == "lost add reply"
				at := time.Now()
				fp := sshsig.Fingerprint(k.GetFingerprint())
				done := make(chan error, 1)
				go func() {
					if add {
						done <- w.Add(t.Context(), signedIn(at), sshsig.Key{Algorithm: ssh.KeyAlgoED25519})
					} else {
						done <- w.Renew(t.Context(), signedIn(at), fp, k.GetEventId())
					}
				}()
				synctest.Wait()
				if err := w.Revoke(t.Context(), signedIn(at), fp, k.GetEventId()); err != nil || time.Since(at) != 0 {
					t.Fatalf("revocation blocked: %v", err)
				}
				err := <-done
				n := 1
				if add {
					n++
					if err != nil {
						t.Fatal(err)
					}
				} else if errors.Is(err, sshlogin.ErrRefused) != (scenario == "waiting on browser read") || errors.Is(err, sshlogin.ErrUnknownOutcome) != (scenario == "same key") {
					t.Fatalf("renewal over revocation: %v", err)
				}
				got, _, err := w.Reader().Read(t.Context(), sshlogin.Browser)
				if err != nil || len(got.GetKeys()) != n || !got.GetKeys()[0].GetRevoked() {
					t.Fatalf("lost revocation: %v", err)
				}
			})
		})
	}
}

// A first attempt can land after the writer starts a second one.
// Its event must still match the whole key, including the grant.
func TestOwnerLateWrite(t *testing.T) {
	for _, changed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			st := fake.New(nil)
			v := signingtest.Verifier(t, fake.New(nil))
			w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
			keys := registry(1)
			k := keys.GetKeys()[0]
			k.AccountId = account
			putRegistry(t, st, registryBytes(t, keys))
			st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
			o := signedIn(time.Now())
			count := 0
			o.Recheck = func(context.Context) error {
				count++
				if count == 3 {
					for entry, err := range st.List(t.Context(), audit.Prefix, "") {
						if err != nil {
							t.Fatal(err)
						}
						_, e, err := audit.Read(t.Context(), st, v, entry.Key)
						if err != nil {
							t.Fatal(err)
						}
						k.EventId = e.GetId()
					}
					k.Grant = proto.CloneOf(o.Grant)
					if changed {
						k.Grant.Scopes = []string{"other/app:read"}
					}
					keys.Generation++
					keys.GetWriterToken()[0]++
					putRegistry(t, st, registryBytes(t, keys))
				}
				return nil
			}
			err := w.Renew(t.Context(), o, sshsig.Fingerprint(k.GetFingerprint()), k.GetEventId())
			if changed && (!errors.Is(err, sshlogin.ErrUnknownOutcome) || errors.Is(err, sshlogin.ErrRefused)) || !changed && err != nil {
				t.Fatalf("changed grant %v: %v", changed, err)
			}
		})
	}
}

func TestOwnerBrowserSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		w := sshlogin.NewWriter(st, signingtest.Signer(), signingtest.Verifier(t, fake.New(nil)), directory)
		keys := registry(1)
		k := keys.GetKeys()[0]
		k.AccountId = account
		putRegistry(t, st, registryBytes(t, keys))
		// Hold every slot except the one for browser reads.
		slots := []sshlogin.Purpose{sshlogin.Command, sshlogin.Authentication, sshlogin.Revocation}
		st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: len(slots), Fault: fake.DelayReply(time.Second)})
		done := make(chan error, len(slots))
		for _, purpose := range slots {
			go func() {
				_, _, err := w.Reader().Read(t.Context(), purpose)
				done <- err
			}()
		}
		synctest.Wait()
		at := time.Now()
		if err := w.Add(t.Context(), signedIn(at), sshsig.Key{Algorithm: ssh.KeyAlgoED25519}); err != nil || time.Since(at) != 0 {
			t.Errorf("add blocked: %v", err)
		}
		at = time.Now()
		if err := w.Renew(t.Context(), signedIn(at), sshsig.Fingerprint(k.GetFingerprint()), k.GetEventId()); err != nil || time.Since(at) != 0 {
			t.Errorf("renewal blocked: %v", err)
		}
		for range slots {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
}
