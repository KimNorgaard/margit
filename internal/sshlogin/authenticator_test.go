package sshlogin_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

type loginAccount struct {
	subject, id string
	suspended   bool
	notBefore   time.Time
	err         error
}

func (a *loginAccount) Accepts(_ context.Context, subject string, issued time.Time) (string, bool, error) {
	if subject != a.subject {
		return "", true, nil // unbound
	}
	return a.id, !a.suspended && !issued.Before(a.notBefore), a.err
}

func loginPod(t *testing.T, st *fake.Store, key *margitv1.SSHLoginKey, now func() time.Time) *sshlogin.Authenticator {
	t.Helper()
	return &sshlogin.Authenticator{
		Registry:       sshlogin.NewReader(st, signingtest.Verifier(t, fake.New(nil)), directory),
		AccountAccepts: (&loginAccount{subject: key.GetGrant().GetSubject(), id: key.GetAccountId()}).Accepts,
		Revoked:        token.NewRevocationCache(st, now).Revoked,
		Now:            now,
	}
}

func TestSSHGrant(t *testing.T) {
	st := fake.New(nil)
	keys := registry(2)
	k := keys.GetKeys()[1]
	k.Grant = grant()
	fp := [32]byte(k.GetFingerprint())
	now := k.GetGrant().GetExpiresAt().AsTime().Add(-time.Nanosecond)
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	putRegistry(t, st, registryBytes(t, keys))
	clock := func() time.Time { return now }
	first, other := loginPod(t, st, k, clock), loginPod(t, st, k, clock)
	check := func(valid bool) {
		t.Helper()
		for _, f := range []func(context.Context, string, [32]byte) (authn.Principal, string, error){
			first.AuthenticateSSH, first.SSHCommand, other.AuthenticateSSH, other.SSHCommand,
		} {
			p, id, err := f(t.Context(), k.GetAlgorithm(), fp)
			if !valid {
				if !errors.Is(err, authn.ErrUnauthenticated) || id != "" || !reflect.DeepEqual(p, authn.Principal{}) {
					t.Fatalf("refusal: %v %q %v", p, id, err)
				}
				continue
			}
			g := k.GetGrant()
			want := authn.Principal{Subject: g.GetSubject(), TokenID: g.GetTokenId(), Scopes: g.GetScopes()}
			if err != nil || id != k.GetAccountId() || !reflect.DeepEqual(p, want) {
				t.Fatalf("accepted: %v %q %v, want %v", p, id, err, want)
			}
		}
	}
	check(true)
	now = now.Add(time.Nanosecond)
	check(false)

	// A new sign-in replaces the grant on the open connections.
	keys.Generation++
	k.Grant = &margitv1.SSHGrant{
		Subject: k.GetGrant().GetSubject(), TokenId: ulid.New(now),
		SignedInAt: timestamppb.New(now), ExpiresAt: timestamppb.New(now.Add(8 * time.Hour)),
		Scopes: []string{"acme/app:read"},
	}
	putRegistry(t, st, registryBytes(t, keys))
	check(true)
	keys.Generation++
	k.Grant = nil
	putRegistry(t, st, registryBytes(t, keys))
	check(false)
	keys.Generation++
	k.Revoked = true
	putRegistry(t, st, registryBytes(t, keys))
	check(false)
}

func TestSSHGrantRefused(t *testing.T) {
	keys := registry(1)
	key := keys.GetKeys()[0]
	key.Algorithm, key.Grant = ssh.KeyAlgoRSA, grant()
	g := key.GetGrant()
	issued := ulid.Time(g.GetTokenId())
	b := registryBytes(t, keys)
	outage := errors.New("unavailable")
	for _, reason := range []string{
		"algorithm", "fingerprint", "account", "unbound", "suspended", "cutoff",
		"token", "subject", "registry", "directory", "revocations", "unconfigured",
	} {
		t.Run(reason, func(t *testing.T) {
			st := fake.New(nil)
			now := issued.Add(time.Hour)
			if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
				t.Fatal(err)
			}
			putRegistry(t, st, b)
			a := loginPod(t, st, key, func() time.Time { return now })
			owner := &loginAccount{subject: g.GetSubject(), id: key.GetAccountId(), notBefore: issued}
			a.AccountAccepts = owner.Accepts
			algorithm, fp := key.GetAlgorithm(), [32]byte(key.GetFingerprint())
			if _, _, err := a.AuthenticateSSH(t.Context(), algorithm, fp); err != nil {
				t.Fatal(err)
			}
			want := authn.ErrUnauthenticated
			switch reason {
			case "algorithm":
				algorithm = ssh.KeyAlgoRSASHA512
			case "fingerprint":
				fp[31]++
			case "account":
				owner.id = account
			case "unbound":
				owner.subject = ""
			case "suspended":
				owner.suspended = true
			case "cutoff":
				owner.notBefore = issued.Add(time.Nanosecond)
			case "token":
				if err := token.RevokeID(t.Context(), st, g.GetTokenId(), now); err != nil {
					t.Fatal(err)
				}
			case "subject":
				if err := token.RevokeSubject(t.Context(), st, g.GetSubject(), issued.Add(time.Nanosecond), now); err != nil {
					t.Fatal(err)
				}
			case "directory":
				owner.err, want = outage, outage
			case "registry", "revocations":
				path := sshlogin.Key
				if reason == "revocations" {
					path = token.RevocationsKey
				}
				st.Add(fake.Rule{Op: fake.OpGet, Key: path, Fault: fake.Fail(outage)})
				want = outage
			case "unconfigured":
				a.AccountAccepts = nil
				want = nil
			}
			now = now.Add(token.MaxStale)
			p, id, err := a.SSHCommand(t.Context(), algorithm, fp)
			if err == nil || want != nil && !errors.Is(err, want) || id != "" || !reflect.DeepEqual(p, authn.Principal{}) {
				t.Fatalf("refusal: %v %q %v, want %v", p, id, err, want)
			}
			r, verified := errors.AsType[*authn.RefusedError](err)
			if verified != (errors.Is(want, authn.ErrUnauthenticated) && reason != "algorithm" && reason != "fingerprint") ||
				verified && (r.Subject != g.GetSubject() || r.TokenID != g.GetTokenId()) {
				t.Errorf("refusal log identity: %+v", r)
			}
		})
	}
}

func TestSSHRefusalLog(t *testing.T) {
	st := fake.New(nil)
	keys := registry(1)
	key := keys.GetKeys()[0]
	key.Grant = grant()
	g := key.GetGrant()
	now := g.GetSignedInAt().AsTime()
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	putRegistry(t, st, registryBytes(t, keys))
	var log bytes.Buffer
	clock := func() time.Time { return now }
	a := loginPod(t, st, key, clock)
	a.Refusals = authn.NewRefusalLog(slog.New(slog.NewTextHandler(&log, nil)), clock)
	owner := &loginAccount{subject: g.GetSubject(), id: key.GetAccountId(), suspended: true}
	a.AccountAccepts = owner.Accepts
	fp := [32]byte(key.GetFingerprint())
	for _, check := range []func(context.Context, string, [32]byte) (authn.Principal, string, error){
		a.AuthenticateSSH, a.SSHCommand,
	} {
		log.Reset()
		owner.err = nil
		if _, _, err := check(t.Context(), key.GetAlgorithm(), fp); !errors.Is(err, authn.ErrUnauthenticated) {
			t.Fatal(err)
		}
		for _, want := range []string{"credentials refused", "route=SSH", g.GetSubject(), g.GetTokenId(), "is refused by its account"} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("log %q missing %q", log.String(), want)
			}
		}

		// Backend details may include unverified data.
		log.Reset()
		owner.err = errors.New("private backend reply")
		if _, _, err := check(t.Context(), key.GetAlgorithm(), fp); !errors.Is(err, owner.err) {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), "check account failed") || strings.Contains(log.String(), owner.err.Error()) ||
			strings.Contains(log.String(), g.GetTokenId()) || strings.Contains(log.String(), g.GetSubject()) {
			t.Errorf("check failure: %q", log.String())
		}
	}
}

func TestSSHGrantSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		keys := registry(1)
		k := keys.GetKeys()[0]
		k.Grant = grant()
		fp := [32]byte(k.GetFingerprint())
		now := k.GetGrant().GetSignedInAt().AsTime()
		if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
			t.Fatal(err)
		}
		putRegistry(t, st, registryBytes(t, keys))
		a := loginPod(t, st, k, func() time.Time { return now })
		st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.DelayReply(20 * time.Second)})
		result := make(chan error, 1)
		go func() {
			_, _, err := a.AuthenticateSSH(t.Context(), k.GetAlgorithm(), fp)
			result <- err
		}()
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, _, err := a.SSHCommand(ctx, k.GetAlgorithm(), fp); err != nil {
			t.Errorf("command blocked by handshake: %v", err)
		}
		if err := <-result; err != nil {
			t.Error(err)
		}
	})
}

func TestSSHGrantExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		keys := registry(1)
		k := keys.GetKeys()[0]
		k.Grant = grant()
		start := time.Now()
		expiry := k.GetGrant().GetExpiresAt().AsTime()
		now := func() time.Time { return expiry.Add(time.Since(start) - time.Second) }
		if err := token.EnsureRevocations(t.Context(), st, now()); err != nil {
			t.Fatal(err)
		}
		putRegistry(t, st, registryBytes(t, keys))
		a := loginPod(t, st, k, now)
		st.Add(fake.Rule{Op: fake.OpGet, Key: token.RevocationsKey, Fault: fake.DelayReply(time.Second)})
		p, id, err := a.SSHCommand(t.Context(), k.GetAlgorithm(), [32]byte(k.GetFingerprint()))
		if !errors.Is(err, authn.ErrUnauthenticated) || id != "" || !reflect.DeepEqual(p, authn.Principal{}) {
			t.Fatalf("expired while checking revocation: %v %q %v", p, id, err)
		}
	})
}

func TestSSHGrantInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		keys := registry(1)
		k := keys.GetKeys()[0]
		k.Grant = grant()
		now := k.GetGrant().GetSignedInAt().AsTime()
		if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
			t.Fatal(err)
		}
		putRegistry(t, st, registryBytes(t, keys))
		a := loginPod(t, st, k, func() time.Time { return now })
		check := func(want error) {
			t.Helper()
			p, id, err := a.SSHCommand(t.Context(), k.GetAlgorithm(), [32]byte(k.GetFingerprint()))
			if !errors.Is(err, want) || id != "" || !reflect.DeepEqual(p, authn.Principal{}) {
				t.Errorf("interrupted: %v %q %v, want %v", p, id, err, want)
			}
		}

		// Neither check alone would consume 30 seconds.
		st.Add(fake.Rule{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.DelayReply(25 * time.Second)})
		a.AccountAccepts = func(context.Context, string, time.Time) (string, bool, error) {
			time.Sleep(6 * time.Second)
			return k.GetAccountId(), true, nil
		}
		check(context.DeadlineExceeded)

		a.AccountAccepts = func(ctx context.Context, _ string, _ time.Time) (string, bool, error) {
			putRegistry(t, st, []byte("damaged"))
			if _, _, err := a.Registry.Read(ctx, sshlogin.Browser); !errors.Is(err, sshlogin.ErrDisabled) {
				t.Fatal(err)
			}
			return k.GetAccountId(), true, nil
		}
		check(sshlogin.ErrDisabled)
	})
}
