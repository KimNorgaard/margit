package sshlogin_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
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
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestRestoreRegistry(t *testing.T) {
	backup := registry(3)
	backup.GetKeys()[0].Grant = grant()
	backup.GetKeys()[2].Revoked = true
	raw := registryBytes(t, backup)
	added := registry(4).GetKeys()[3]
	events := evidence(attempt(revoke, backup.GetKeys()[1]), attempt(add, added))
	for _, missing := range []bool{false, true} {
		st := fake.New(nil)
		v := signingtest.Verifier(t, fake.New(nil))
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		cond := fake.CondCreateOnly
		if !missing {
			putRegistry(t, st, []byte("damaged"))
			cond = fake.CondIfMatch
		}
		st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: cond, Times: 1, Fault: fake.DropResponse()})
		if err := w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events); err != nil {
			t.Fatal(err)
		}
		got, _, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command)
		if err != nil || len(got.GetKeys()) != 4 || got.GetEpoch() == backup.GetEpoch() || bytes.Equal(got.GetWriterToken(), backup.GetWriterToken()) {
			t.Fatalf("read restored registry: %v", err)
		}
		id := got.GetKeys()[0].GetEventId()
		_, event, err := audit.Read(t.Context(), st, v, audit.Prefix+id)
		if err != nil {
			t.Fatal(err)
		}
		change := &margitv1.SSHLoginKeysChanged{Operation: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE, DirectoryId: directory, Epoch: got.GetEpoch(), Generation: 2}
		if !proto.Equal(event.GetSshLoginKeysChanged(), change) {
			t.Fatal("wrong restore event")
		}
		checkEvents(t, st, v, 1, change)
		want := registry(4)
		want.Generation, want.Epoch, want.WriterToken = 2, got.GetEpoch(), got.GetWriterToken()
		want.GetKeys()[0].EventId = id
		want.GetKeys()[2].Revoked = true
		for _, i := range []int{1, 3} {
			k := want.GetKeys()[i]
			k.EventId, k.Revoked, k.Exempt = id, true, true
		}
		if !proto.Equal(got, want) {
			t.Fatal("wrong keys, grants or restore event IDs")
		}
		if w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events) == nil {
			t.Fatal("reused writer")
		}
	}
}

func TestRestoreRegistryRefused(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	old := putRegistry(t, st, []byte("damaged"))
	r := registry(1)
	data := registryBytes(t, r)
	sum := sha256.Sum256(data)
	events := evidence(attempt(revoke, r.GetKeys()[0]))
	writer := func() *sshlogin.Writer { return sshlogin.NewWriter(st, signingtest.Signer(), v, directory) }
	if writer().Restore(t.Context(), data, [32]byte{}, "", events) == nil {
		t.Fatal("accepted wrong digest")
	}
	if writer().Restore(t.Context(), data, sum, "", evidence()) == nil {
		t.Fatal("accepted missing evidence")
	}
	foreign := registry(1)
	foreign.DirectoryId = account
	repeated := signed(t, prefix, marshal(t, r))
	repeated.Signatures[0] = repeated.GetSignatures()[1]
	empty := signed(t, prefix, marshal(t, r))
	empty.GetSignatures()[0].Value = nil
	for _, bad := range [][]byte{data[:len(data)-1], registryBytes(t, foreign), marshal(t, repeated), marshal(t, empty)} {
		if err := writer().Restore(t.Context(), bad, sha256.Sum256(bad), "", events); !errors.Is(err, sshlogin.ErrCorrupt) {
			t.Fatalf("invalid backup with matching digest: %v", err)
		}
	}
	down := errors.New("unavailable")
	for _, rule := range []fake.Rule{
		{Op: fake.OpGet, Key: sshlogin.Key, Times: 1, Fault: fake.Fail(down)},
		{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.Fail(down)},
	} {
		st.Add(rule)
		if err := writer().Restore(t.Context(), data, sum, "", events); !errors.Is(err, down) {
			t.Fatalf("failed probe or audit: %v", err)
		}
	}
	checkEvents(t, st, v, 0, nil)
	st.Add(fake.Rule{Op: fake.OpPut, Key: sshlogin.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)})
	if err := writer().Restore(t.Context(), data, sum, "", events); !errors.Is(err, sshlogin.ErrUnknownOutcome) {
		t.Fatalf("lost race: %v", err)
	}
	o, err := st.Get(t.Context(), sshlogin.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if o.Version != old {
		t.Fatal("overwrote the competing version")
	}
	checkEvents(t, st, v, 1, nil)
}

func TestRestoreRegistryCoverage(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	raw := registryBytes(t, registry(1))
	run := func(live *margitv1.SSHLoginKeys, stale string) error {
		putRegistry(t, st, registryBytes(t, live))
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		return w.Restore(t.Context(), raw, sha256.Sum256(raw), stale, evidence(attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, nil)))
	}
	const old = "01JF000000000000000000000D"
	live := registry(1)
	live.Epoch = old
	if run(live, "") == nil || run(live, account) == nil || run(registry(1), old) == nil {
		t.Fatal("accepted unconfirmed or mismatched epoch")
	}
	if run(registry(2), "") == nil {
		t.Fatal("omitted a live fingerprint")
	}
	live.GetKeys()[0].Revoked = true
	if run(live, old) == nil {
		t.Fatal("lost a live revocation")
	}
	checkEvents(t, st, v, 0, nil)
	live.GetKeys()[0].Revoked = false
	if err := run(live, old); err != nil {
		t.Fatalf("confirmed rollback: %v", err)
	}
}

func TestRestoreRegistryLongEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := fake.New(nil)
		v := signingtest.Verifier(t, fake.New(nil))
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		raw := registryBytes(t, registry(0))
		events := func(yield func(*margitv1.AuditEvent, error) bool) {
			for range 61 {
				time.Sleep(time.Second)
				if !yield(attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, nil), nil) {
					return
				}
			}
		}
		if err := w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events); err != nil {
			t.Fatal(err)
		}
		checkEvents(t, st, v, 1, nil)
	})
}

func TestRestoreRegistryRetiredSigner(t *testing.T) {
	st := fake.New(nil)
	current := signingtest.NewSigner(t)
	if _, err := signing.Publish(t.Context(), st, current.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	ids := func(s *signing.Signer) []string {
		keys := s.PublicKeys()
		return []string{signing.KeyID(keys[0]), signing.KeyID(keys[1])}
	}
	v := signing.NewVerifier(st, ids(current), ids(signingtest.Signer()))
	raw := registryBytes(t, registry(1))
	if _, err := sshlogin.Decode(t.Context(), v, directory, raw); !errors.Is(err, signing.ErrSignature) {
		t.Fatalf("ordinary read with retired keys: %v", err)
	}
	// The compromised pair could have published arbitrary later changes.
	putRegistry(t, st, registryBytes(t, registry(2)))
	w := sshlogin.NewWriter(st, current, v, directory)
	events := evidence(attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, nil))
	if err := w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events); err != nil {
		t.Fatal(err)
	}
	got, _, err := sshlogin.NewReader(st, v, directory).Read(t.Context(), sshlogin.Command)
	if err != nil || len(got.GetKeys()) != 1 {
		t.Fatalf("read restored registry with current keys: %v", err)
	}
}

func TestRestoreRegistryUnsupported(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	raw := registryBytes(t, registry(1))
	future := registry(1)
	future.SchemaVersion++
	nested := registry(1)
	nested.GetKeys()[0].ProtoReflect().SetUnknown([]byte{120, 1})
	env := signed(t, prefix, marshal(t, registry(1)))
	env.GetSignatures()[0].ProtoReflect().SetUnknown([]byte{120, 1})
	for _, b := range [][]byte{registryBytes(t, future), registryBytes(t, nested), marshal(t, env), append(bytes.Clone(raw), 120, 1)} {
		putRegistry(t, st, b)
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		events := evidence(attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, nil))
		if err := w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events); !errors.Is(err, sshlogin.ErrCorrupt) {
			t.Fatalf("unsupported live format: %v", err)
		}
	}
	checkEvents(t, st, v, 0, nil)
}

func TestRestoreRegistryDamaged(t *testing.T) {
	st := fake.New(nil)
	v := signingtest.Verifier(t, fake.New(nil))
	raw := registryBytes(t, registry(1))
	badTag := bytes.Clone(raw)
	badTag[0] = 0x1a // Unknown field in place of the payload.
	badSig := append(bytes.Clone(raw), 120, 1)
	badSig[len(raw)-1] ^= 1
	for _, b := range [][]byte{badTag, badSig} {
		putRegistry(t, st, b)
		w := sshlogin.NewWriter(st, signingtest.Signer(), v, directory)
		events := evidence(attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, nil))
		if err := w.Restore(t.Context(), raw, sha256.Sum256(raw), "", events); err != nil {
			t.Fatalf("damaged target: %v", err)
		}
	}
}
