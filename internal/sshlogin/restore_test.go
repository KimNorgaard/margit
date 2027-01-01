package sshlogin_test

import (
	"errors"
	"iter"
	"math"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	add    = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD
	renew  = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RENEW
	revoke = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE
	exempt = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT
)

func attempt(op margitv1.SSHLoginOperation, k *margitv1.SSHLoginKey) *margitv1.AuditEvent {
	g := grant()
	c := &margitv1.SSHLoginKeysChanged{
		Operation: op, DirectoryId: directory, Epoch: registry(0).GetEpoch(), Generation: 2,
		Fingerprint: slices.Clone(k.GetFingerprint()), Algorithm: k.GetAlgorithm(), AccountId: k.GetAccountId(),
	}
	e := &margitv1.AuditEvent{
		Id: ulid.New(g.GetSignedInAt().AsTime()), Time: g.GetSignedInAt(), Actor: "operator",
		Body: &margitv1.AuditEvent_SshLoginKeysChanged{SshLoginKeysChanged: c},
	}
	if op == add || op == renew {
		e.Actor, e.ActorTokenId, e.RequestId = g.GetSubject(), g.GetTokenId(), ulid.New(e.GetTime().AsTime())
		c.GrantTokenId, c.GrantExpires, c.Scopes = g.GetTokenId(), g.GetExpiresAt(), g.GetScopes()
	}
	return e
}

func evidence(events ...*margitv1.AuditEvent) iter.Seq2[*margitv1.AuditEvent, error] {
	return func(yield func(*margitv1.AuditEvent, error) bool) {
		for _, e := range events {
			if !yield(e, nil) {
				return
			}
		}
	}
}

func TestPlanRestore(t *testing.T) {
	backup := registry(4)
	backup.Generation = 5
	keys := backup.GetKeys()
	keys[0].Grant, keys[1].Grant = grant(), grant()
	keys[2].Revoked, keys[3].Revoked, keys[3].Exempt = true, true, true
	before := proto.CloneOf(backup)
	more := registry(6).GetKeys()[4:]
	// Even a proposal with an older generation could have been in flight
	// at backup. No order or outcome can be inferred from these events.
	events := []*margitv1.AuditEvent{
		attempt(revoke, keys[0]), attempt(renew, keys[0]), attempt(renew, keys[1]),
		attempt(exempt, keys[2]),
		attempt(revoke, more[1]), attempt(add, more[1]), attempt(add, more[0]), attempt(add, more[1]),
	}
	got, err := sshlogin.PlanRestore(directory, backup, evidence(events...))
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(events)
	other, err := sshlogin.PlanRestore(directory, backup, evidence(events...))
	if err != nil || !proto.Equal(got, other) || !proto.Equal(backup, before) {
		t.Fatalf("changed backup or order-dependent plan: %v", err)
	}
	want := proto.CloneOf(before)
	want.Epoch, want.WriterToken, want.Generation = "", nil, 6
	want.Keys = append(want.Keys, more...)
	for _, i := range []int{0, 1, 4, 5} {
		k := want.GetKeys()[i]
		k.Grant, k.EventId = nil, ""
		k.Revoked, k.Exempt = i != 1, i != 1
	}
	if !proto.Equal(got, want) {
		t.Fatal("wrong owners, tombstones, exemptions or grants")
	}
}

func TestRestoreRacingAdds(t *testing.T) {
	backup := registry(1)
	existing := backup.GetKeys()[0]
	existing.AccountId = account
	loser := registry(1).GetKeys()[0]
	first := registry(2).GetKeys()[1]
	second := proto.CloneOf(first)
	second.AccountId = account
	for _, tc := range []struct {
		winner string
		later  []*margitv1.AuditEvent
	}{
		{first.GetAccountId(), nil},
		{account, []*margitv1.AuditEvent{attempt(renew, second)}},
		{account, []*margitv1.AuditEvent{attempt(exempt, second), attempt(revoke, second)}},
	} {
		events := append([]*margitv1.AuditEvent{attempt(add, loser), attempt(add, first), attempt(add, second)}, tc.later...)
		for range 2 {
			got, err := sshlogin.PlanRestore(directory, backup, evidence(events...))
			if err != nil || len(got.GetKeys()) != 2 || !proto.Equal(got.GetKeys()[0], existing) {
				t.Fatalf("changed winning add in backup: %v", err)
			}
			k := got.GetKeys()[1]
			if k.GetAccountId() != tc.winner || !k.GetRevoked() || !k.GetExempt() || k.GetGrant() != nil {
				t.Error("wrong tombstone for competing adds")
			}
			slices.Reverse(events)
		}
	}
}

func TestRestoreDraft(t *testing.T) {
	for _, op := range []margitv1.SSHLoginOperation{
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE,
	} {
		backup := registry(0)
		e := attempt(op, nil)
		if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT {
			e.GetSshLoginKeysChanged().Generation = 1
		}
		backup.Generation = e.GetSshLoginKeysChanged().GetGeneration()
		got, err := sshlogin.PlanRestore(directory, backup, evidence(e))
		if err != nil || got == nil || got.GetGeneration() != backup.GetGeneration()+1 {
			t.Fatalf("no changes since %v: %v", op, err)
		}
		if _, err := sshlogin.Encode(t.Context(), nil, nil, directory, got); !errors.Is(err, sshlogin.ErrCorrupt) {
			t.Fatalf("accepted draft before publication: %v", err)
		}
	}
}

func TestRestoreEvidence(t *testing.T) {
	backup := registry(1)
	key := backup.GetKeys()[0]
	other := registry(2).GetKeys()[1]
	good := attempt(revoke, key)
	down := errors.New("evidence unavailable")
	broken := func(yield func(*margitv1.AuditEvent, error) bool) {
		if yield(good, nil) {
			yield(nil, down)
		}
	}
	if got, err := sshlogin.PlanRestore(directory, backup, broken); got != nil || !errors.Is(err, down) {
		t.Errorf("partial plan: %v", err)
	}
	if got, err := sshlogin.PlanRestore(directory, backup, nil); got != nil || err == nil {
		t.Error("accepted nil evidence")
	}
	wrong := proto.CloneOf(other)
	wrong.AccountId = account
	for _, failure := range []error{down, nil} {
		first := true
		oneShot := func(yield func(*margitv1.AuditEvent, error) bool) {
			if first {
				first = false
				evidence(attempt(add, other), attempt(add, wrong), attempt(renew, wrong))(yield)
			} else if failure != nil {
				yield(nil, failure)
			}
		}
		got, err := sshlogin.PlanRestore(directory, backup, oneShot)
		if got != nil || err == nil || failure != nil && !errors.Is(err, failure) {
			t.Errorf("incomplete second pass: %v", err)
		}
	}
	for name, events := range map[string][]*margitv1.AuditEvent{
		"empty": nil, "missing event": {good, nil},
		"unrelated":                 {{Body: &margitv1.AuditEvent_TokenRevoked{TokenRevoked: &margitv1.TokenRevoked{}}}},
		"missing add":               {attempt(revoke, other)},
		"missing owner add":         {attempt(add, other), attempt(renew, wrong)},
		"contradictory owners":      {attempt(add, wrong), attempt(add, other), attempt(renew, wrong), attempt(revoke, other)},
		"missing revoke":            {attempt(exempt, key)},
		"missing revoke on new key": {attempt(add, other), attempt(exempt, other)},
		"unknown":                   {attempt(100, key)},
		"missing operation":         {attempt(0, key)},
		"missing key":               {attempt(revoke, nil)},
		"unexpected key":            {attempt(margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, key)},
	} {
		for range 2 {
			if got, err := sshlogin.PlanRestore(directory, backup, evidence(events...)); got != nil || err == nil {
				t.Errorf("accepted %s", name)
			}
			slices.Reverse(events)
		}
	}
	for name, change := range map[string]func(*margitv1.SSHLoginKeysChanged){
		"owner":      func(c *margitv1.SSHLoginKeysChanged) { c.AccountId = account },
		"key type":   func(c *margitv1.SSHLoginKeysChanged) { c.Algorithm = "ssh-rsa" },
		"epoch":      func(c *margitv1.SSHLoginKeysChanged) { c.Epoch = account },
		"directory":  func(c *margitv1.SSHLoginKeysChanged) { c.DirectoryId = account },
		"generation": func(c *margitv1.SSHLoginKeysChanged) { c.Generation = 0 },
	} {
		bad := proto.CloneOf(good)
		change(bad.GetSshLoginKeysChanged())
		if got, err := sshlogin.PlanRestore(directory, backup, evidence(good, bad)); got != nil || err == nil {
			t.Errorf("accepted wrong %s", name)
		}
	}
}

func TestRestoreLimits(t *testing.T) {
	backup := registry(8192)
	for _, k := range backup.GetKeys()[512:] {
		k.Revoked = true
	}
	e := attempt(revoke, backup.GetKeys()[0])
	if got, err := sshlogin.PlanRestore(directory, backup, evidence(e)); err != nil || len(got.GetKeys()) != 8192 {
		t.Fatalf("revocation at capacity: %v", err)
	}
	extra := attempt(add, backup.GetKeys()[0])
	extra.GetSshLoginKeysChanged().GetFingerprint()[0]++
	if got, err := sshlogin.PlanRestore(directory, backup, evidence(extra)); err == nil || got != nil {
		t.Error("exceeded capacity")
	}
	backup.Generation = math.MaxUint64
	if got, err := sshlogin.PlanRestore(directory, backup, evidence(e)); err == nil || got != nil {
		t.Error("generation overflow")
	}
	if got, err := sshlogin.PlanRestore(directory, nil, evidence(e)); !errors.Is(err, sshlogin.ErrCorrupt) || got != nil {
		t.Error("accepted nil backup")
	}
}
