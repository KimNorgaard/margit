package audit_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var at = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func clock() time.Time { return at }

func event() *margitv1.AuditEvent {
	return &margitv1.AuditEvent{
		Actor:        "oidc-0123456789abcdef0123456789abcdef:alice",
		ActorTokenId: "01JF0000000000000000000001",
		RequestId:    "01JF0000000000000000000002",
		Body:         &margitv1.AuditEvent_OrganizationCreated{OrganizationCreated: &margitv1.OrganizationCreated{OrgId: "01JF0000000000000000000003", Name: "acme"}},
	}
}

func verifier(t *testing.T) *signing.Verifier {
	t.Helper()
	return signingtest.Verifier(t, fake.New(nil))
}

// write writes event() to s and returns its key.
func write(t *testing.T, s *fake.Store) string {
	t.Helper()
	e := event()
	if err := audit.NewWriter(s, signingtest.Signer(), clock).Write(t.Context(), e); err != nil {
		t.Fatalf("Write: %v", err)
	}
	return audit.Prefix + e.GetId()
}

func get(t *testing.T, s *fake.Store, key string) []byte {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func put(t *testing.T, s *fake.Store, key string, b []byte) {
	t.Helper()
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
}

func TestWrite(t *testing.T) {
	s := fake.New(nil)
	key := write(t, s)
	id := strings.TrimPrefix(key, audit.Prefix)
	if !ulid.Valid(id) || !ulid.Time(id).Equal(at) {
		t.Fatalf("key = %s, want audit/<ULID at %v>", key, at)
	}
	_, got, err := audit.Read(t.Context(), s, verifier(t), key)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := event()
	want.Id = id
	got.Time = nil
	if !proto.Equal(got, want) {
		t.Errorf("event = %v, want %v", got, want)
	}

	// Each write gets its own key.
	if other := write(t, s); other == key {
		t.Errorf("two writes used %s", key)
	}
}

// TestWriteTime checks the time apart from TestWrite, because proto.Equal on
// a Timestamp would hide a wrong clock behind the ID check.
func TestWriteTime(t *testing.T) {
	s := fake.New(nil)
	_, got, err := audit.Read(t.Context(), s, verifier(t), write(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetTime().AsTime().Equal(at) {
		t.Errorf("time = %v, want %v", got.GetTime().AsTime(), at)
	}
}

func TestWriteLostReply(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Times: 1, Fault: fake.DropResponse()})
	key := write(t, s)
	if _, _, err := audit.Read(t.Context(), s, verifier(t), key); err != nil {
		t.Fatalf("Read: %v", err)
	}
}

func TestWriteFails(t *testing.T) {
	boom := errors.New("boom")
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(boom)})
	err := audit.NewWriter(s, signingtest.Signer(), clock).Write(t.Context(), event())
	if !errors.Is(err, boom) {
		t.Fatalf("Write = %v, want %v", err, boom)
	}
}

// occupied stores other bytes at each key just before the writer's Put
// reaches it, as another writer would.
type occupied struct{ *fake.Store }

func (o occupied) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	other := []byte("another writer's event")
	if _, err := o.Store.Put(ctx, key, bytes.NewReader(other), int64(len(other)), objectstore.CreateOnly()); err != nil {
		return "", err
	}
	return o.Store.Put(ctx, key, body, size, cond)
}

// A read-back that finds other bytes at the key doesn't count as the write.
func TestWriteOtherBytes(t *testing.T) {
	err := audit.NewWriter(occupied{fake.New(nil)}, signingtest.Signer(), clock).Write(t.Context(), event())
	if !errors.Is(err, createonly.ErrExists) {
		t.Fatalf("Write = %v, want ErrExists", err)
	}
}

func list(t *testing.T, s *fake.Store) []string {
	t.Helper()
	var keys []string
	for o, err := range s.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, o.Key)
	}
	return keys
}

type failingSigner struct{}

func (failingSigner) Sign([]byte) ([]*margitv1.Signature, error) {
	return nil, errors.New("no key")
}

func TestWriteSignFails(t *testing.T) {
	s := fake.New(nil)
	if err := audit.NewWriter(s, failingSigner{}, clock).Write(t.Context(), event()); err == nil {
		t.Fatal("Write succeeded without a signature")
	}
	if keys := list(t, s); len(keys) != 0 {
		t.Errorf("wrote %v", keys)
	}
}

func TestWriteTooLarge(t *testing.T) {
	s := fake.New(nil)
	e := event()
	e.Body = &margitv1.AuditEvent_TokenIssued{TokenIssued: &margitv1.TokenIssued{Scopes: []string{strings.Repeat("x", 64<<10)}}}
	if err := audit.NewWriter(s, signingtest.Signer(), clock).Write(t.Context(), e); !errors.Is(err, audit.ErrTooLarge) {
		t.Fatalf("Write = %v, want ErrTooLarge", err)
	}
	if keys := list(t, s); len(keys) != 0 {
		t.Errorf("wrote %v", keys)
	}
}

// Only merge cancellations in the WAL have a forge: actor, so nothing signs or
// stores an event with one.
func TestWriteForgeActor(t *testing.T) {
	s := fake.New(nil)
	known := event()
	known.Actor = "forge:web"

	// The actor is field 3, and a decoder uses the last value of a field.
	actorField := func(actor string) []byte {
		return protowire.AppendString(protowire.AppendTag(nil, 3, protowire.BytesType), actor)
	}
	unknown := event()
	unknown.Actor = "operator"
	unknown.ProtoReflect().SetUnknown(actorField("forge:web"))
	hidden := event()
	hidden.Actor = "forge:web"
	hidden.ProtoReflect().SetUnknown(actorField("operator"))

	for name, e := range map[string]*margitv1.AuditEvent{"known": known, "unknown": unknown, "hidden": hidden} {
		if err := audit.NewWriter(s, failingSigner{}, clock).Write(t.Context(), e); !errors.Is(err, audit.ErrReservedActor) {
			t.Errorf("%s: Write = %v, want ErrReservedActor", name, err)
		}
	}
	if keys := list(t, s); len(keys) != 0 {
		t.Errorf("wrote %v", keys)
	}
	for _, actor := range []string{"operator", "pod:forge", "serviceaccount:forge", "oidc-0123456789abcdef0123456789abcdef:forge:web"} {
		e := event()
		e.Actor = actor
		if err := audit.NewWriter(s, signingtest.Signer(), clock).Write(t.Context(), e); err != nil {
			t.Errorf("Write for %s: %v", actor, err)
		}
	}
}

// The rule binds writers only, so a signed event with such an actor still reads.
func TestReadForgeActor(t *testing.T) {
	const id = "01JF0000000000000000000009"
	e := event()
	e.Id, e.Actor = id, "forge:web"
	eb, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := signingtest.Signer().Sign(audit.Message(eb))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedAuditEvent{Event: eb, Signatures: sigs})
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	put(t, s, audit.Prefix+id, b)
	if _, got, err := audit.Read(t.Context(), s, verifier(t), audit.Prefix+id); err != nil || got.GetActor() != e.GetActor() {
		t.Errorf("Read = %v, %v, want actor %s", got, err, e.GetActor())
	}
}

func TestReadWrongKey(t *testing.T) {
	s := fake.New(nil)
	b := get(t, s, write(t, s))
	for _, key := range []string{audit.Prefix + "01JF0000000000000000000009", audit.Prefix + "x", "other/01JF0000000000000000000009"} {
		put(t, s, key, b)
		if _, _, err := audit.Read(t.Context(), s, verifier(t), key); !errors.Is(err, audit.ErrCorrupt) {
			t.Errorf("Read %s = %v, want ErrCorrupt", key, err)
		}
	}
}

func TestReadTampered(t *testing.T) {
	s := fake.New(nil)
	key := write(t, s)
	se := &margitv1.SignedAuditEvent{}
	if err := proto.Unmarshal(get(t, s, key), se); err != nil {
		t.Fatal(err)
	}
	se.Event = bytes.Replace(se.GetEvent(), []byte("acme"), []byte("evil"), 1)
	b, err := proto.Marshal(se)
	if err != nil {
		t.Fatal(err)
	}
	other := audit.Prefix + "01JF0000000000000000000009"
	put(t, s, other, b)
	if _, _, err := audit.Read(t.Context(), s, verifier(t), other); err == nil || errors.Is(err, audit.ErrCorrupt) {
		t.Fatalf("Read = %v, want a signature error", err)
	}
}

func TestReadUnknownBody(t *testing.T) {
	const id = "01JF0000000000000000000009"
	e := event()
	e.Id, e.Body = id, nil
	eb, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	// A body case no release defines.
	eb = protowire.AppendVarint(protowire.AppendTag(eb, 97, protowire.VarintType), 1)
	sigs, err := signingtest.Signer().Sign(append([]byte("margit.v1.AuditEvent\x00"), eb...))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedAuditEvent{Event: eb, Signatures: sigs})
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	put(t, s, audit.Prefix+id, b)
	_, got, err := audit.Read(t.Context(), s, verifier(t), audit.Prefix+id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if got.GetBody() != nil || got.GetActor() != e.GetActor() {
		t.Errorf("event = %v, want no body and actor %s", got, e.GetActor())
	}
}

// TestReadRefPolicyGrant encodes the body by hand, so a changed field number or
// type fails before any release writes the event.
func TestReadRefPolicyGrant(t *testing.T) {
	const id = "01JF0000000000000000000009"
	values := []string{"alice", "01JF0000000000000000000001", "01JF0000000000000000000002", "acme", "app", "01JF0000000000000000000003"}
	var body []byte
	for i, v := range values {
		body = protowire.AppendString(protowire.AppendTag(body, protowire.Number(i+1), protowire.BytesType), v)
	}
	for i, v := range []time.Time{at, at.Add(10 * time.Minute)} {
		seconds := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(v.Unix()))
		body = protowire.AppendBytes(protowire.AppendTag(body, protowire.Number(i+7), protowire.BytesType), seconds)
	}
	e := event()
	e.Id, e.Body = id, nil
	eb, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	eb = protowire.AppendBytes(protowire.AppendTag(eb, 32, protowire.BytesType), body)
	sigs, err := signingtest.Signer().Sign(audit.Message(eb))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedAuditEvent{Event: eb, Signatures: sigs})
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	put(t, s, audit.Prefix+id, b)
	_, got, err := audit.Read(t.Context(), s, verifier(t), audit.Prefix+id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	want := &margitv1.RefPolicyGrant{
		Subject: values[0], AccountId: values[1], TokenId: values[2], Org: values[3], Repo: values[4], RepoId: values[5],
		IssuedAt: timestamppb.New(at), Expires: timestamppb.New(at.Add(10 * time.Minute)),
	}
	if !proto.Equal(got.GetRefPolicyGrant(), want) {
		t.Errorf("body = %v, want %v", got.GetRefPolicyGrant(), want)
	}
}

// Readers of this event ship a release before its writer, so the test encodes it
// by hand. Generated code on both sides would hide a changed field number.
func TestReadRelationshipChangeAttempted(t *testing.T) {
	const (
		id      = "01JF0000000000000000000009"
		token   = "01JF0000000000000000000001"
		request = "01JF0000000000000000000002"
		org     = "01JF0000000000000000000003"
		store   = "01JF0000000000000000000004"
		model   = "01JF0000000000000000000005"
		prior   = "01JF0000000000000000000006"
		acting  = "01JF0000000000000000000007"
		account = "01JF0000000000000000000008"
		team    = "01JF000000000000000000000A"
		repo    = "01JF000000000000000000000B"
		actor   = "oidc-0123456789abcdef0123456789abcdef:alice"
	)
	str := func(n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), v)
	}
	num := func(n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, n, protowire.VarintType), v)
	}
	msg := func(n protowire.Number, fields ...[]byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), bytes.Join(fields, nil))
	}
	const add, remove = margitv1.RelationshipOperation_RELATIONSHIP_OPERATION_ADD, margitv1.RelationshipOperation_RELATIONSHIP_OPERATION_REMOVE
	member := func(op margitv1.RelationshipOperation, role margitv1.OrganizationRole) *margitv1.RelationshipChange {
		return &margitv1.RelationshipChange{Operation: op, Relationship: &margitv1.RelationshipChange_OrganizationMember{
			OrganizationMember: &margitv1.OrganizationMember{AccountId: account, Role: role},
		}}
	}
	grant := func(op margitv1.RelationshipOperation, g *margitv1.RepositoryGrant) *margitv1.RelationshipChange {
		return &margitv1.RelationshipChange{Operation: op, Relationship: &margitv1.RelationshipChange_RepositoryGrant{RepositoryGrant: g}}
	}

	for name, tc := range map[string]struct {
		acting, prior string
		wire          [][]byte
		want          []*margitv1.RelationshipChange
	}{
		// An operator without an account, and no prior revision.
		"initialization": {
			wire: [][]byte{
				msg(6, num(1, 1), msg(2)),
				msg(6, num(1, 1), msg(3, str(1, account), num(2, 2))),
			},
			want: []*margitv1.RelationshipChange{
				{Operation: add, Relationship: &margitv1.RelationshipChange_OrganizationInitialization{OrganizationInitialization: &margitv1.OrganizationInitialization{}}},
				member(add, margitv1.OrganizationRole_ORGANIZATION_ROLE_OWNER),
			},
		},
		"demotion": {
			acting: acting, prior: prior,
			wire: [][]byte{
				msg(6, num(1, 2), msg(3, str(1, account), num(2, 2))),
				msg(6, num(1, 1), msg(3, str(1, account), num(2, 1))),
			},
			want: []*margitv1.RelationshipChange{
				member(remove, margitv1.OrganizationRole_ORGANIZATION_ROLE_OWNER),
				member(add, margitv1.OrganizationRole_ORGANIZATION_ROLE_MEMBER),
			},
		},
		"teams": {
			acting: acting, prior: prior,
			wire: [][]byte{
				msg(6, num(1, 1), msg(4, str(1, team), str(2, "core"))),
				msg(6, num(1, 2), msg(5, str(1, team), str(2, account))),
			},
			want: []*margitv1.RelationshipChange{
				{Operation: add, Relationship: &margitv1.RelationshipChange_Team{Team: &margitv1.Team{TeamId: team, Name: "core"}}},
				{Operation: remove, Relationship: &margitv1.RelationshipChange_TeamMember{TeamMember: &margitv1.TeamMember{TeamId: team, AccountId: account}}},
			},
		},
		// The same role for an account and a team stays two distinct grants.
		"grants": {
			acting: acting, prior: prior,
			wire: [][]byte{
				msg(6, num(1, 1), msg(6, str(1, repo), str(2, account), num(4, 1))),
				msg(6, num(1, 1), msg(6, str(1, repo), str(3, team), num(4, 1))),
				msg(6, num(1, 2), msg(6, str(1, repo), str(3, team), num(4, 2))),
				msg(6, num(1, 2), msg(6, str(1, repo), str(2, account), num(4, 3))),
			},
			want: []*margitv1.RelationshipChange{
				grant(add, &margitv1.RepositoryGrant{RepoId: repo, Grantee: &margitv1.RepositoryGrant_AccountId{AccountId: account}, Role: margitv1.RepositoryRole_REPOSITORY_ROLE_READER}),
				grant(add, &margitv1.RepositoryGrant{RepoId: repo, Grantee: &margitv1.RepositoryGrant_TeamId{TeamId: team}, Role: margitv1.RepositoryRole_REPOSITORY_ROLE_READER}),
				grant(remove, &margitv1.RepositoryGrant{RepoId: repo, Grantee: &margitv1.RepositoryGrant_TeamId{TeamId: team}, Role: margitv1.RepositoryRole_REPOSITORY_ROLE_WRITER}),
				grant(remove, &margitv1.RepositoryGrant{RepoId: repo, Grantee: &margitv1.RepositoryGrant_AccountId{AccountId: account}, Role: margitv1.RepositoryRole_REPOSITORY_ROLE_ADMIN}),
			},
		},
		// A kind of a later release keeps its place, so a reader can tell that
		// it doesn't know every change.
		"unknown kind": {
			acting: acting, prior: prior,
			wire: [][]byte{msg(6, num(1, 1), msg(97))},
			want: []*margitv1.RelationshipChange{func() *margitv1.RelationshipChange {
				c := &margitv1.RelationshipChange{Operation: add}
				c.ProtoReflect().SetUnknown(msg(97))
				return c
			}()},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var body [][]byte
			if tc.acting != "" {
				body = append(body, str(1, tc.acting))
			}
			body = append(body, str(2, store), str(3, model), str(4, org))
			if tc.prior != "" {
				body = append(body, str(5, tc.prior))
			}
			body = append(body, tc.wire...)
			eb := bytes.Join([][]byte{str(1, id), str(3, actor), str(4, token), str(5, request), msg(33, body...)}, nil)
			sigs, err := signingtest.Signer().Sign(audit.Message(eb))
			if err != nil {
				t.Fatal(err)
			}
			b, err := proto.Marshal(&margitv1.SignedAuditEvent{Event: eb, Signatures: sigs})
			if err != nil {
				t.Fatal(err)
			}
			s := fake.New(nil)
			put(t, s, audit.Prefix+id, b)
			_, got, err := audit.Read(t.Context(), s, verifier(t), audit.Prefix+id)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			want := &margitv1.AuditEvent{
				Id: id, Actor: actor, ActorTokenId: token, RequestId: request,
				Body: &margitv1.AuditEvent_RelationshipChangeAttempted{RelationshipChangeAttempted: &margitv1.RelationshipChangeAttempted{
					ActingAccountId: tc.acting, StoreId: store, ModelId: model, OrgId: org, PriorRevision: tc.prior, Changes: tc.want,
				}},
			}
			if !proto.Equal(got, want) {
				t.Errorf("event = %v, want %v", got, want)
			}
		})
	}
}

func TestReadTooLarge(t *testing.T) {
	s := fake.New(nil)
	key := audit.Prefix + "01JF0000000000000000000009"
	// A valid event with padding in a signature, so only the size refuses it.
	b, err := proto.Marshal(&margitv1.SignedAuditEvent{Signatures: []*margitv1.Signature{{Value: make([]byte, 64<<10)}}})
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, key, b)
	if _, _, err := audit.Read(t.Context(), s, verifier(t), key); !errors.Is(err, audit.ErrCorrupt) {
		t.Fatalf("Read = %v, want ErrCorrupt", err)
	}
}

func TestReadMissing(t *testing.T) {
	_, _, err := audit.Read(t.Context(), fake.New(nil), verifier(t), audit.Prefix+"01JF0000000000000000000009")
	if !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Read = %v, want ErrNotFound", err)
	}
}

// acceptAll trusts every signature, so the fuzzer reaches the decoders.
type acceptAll struct{}

func (acceptAll) Verify(context.Context, string, []byte, []*margitv1.Signature) error { return nil }

func FuzzRead(f *testing.F) {
	s := fake.New(nil)
	e := event()
	if err := audit.NewWriter(s, signingtest.Signer(), clock).Write(f.Context(), e); err != nil {
		f.Fatal(err)
	}
	o, err := s.Get(f.Context(), audit.Prefix+e.GetId(), "")
	if err != nil {
		f.Fatal(err)
	}
	seed, err := io.ReadAll(o.Body)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte{})
	f.Add([]byte{0x0a, 0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		s := fake.New(nil)
		key := audit.Prefix + "01JF0000000000000000000009"
		put(t, s, key, b)
		// Any input either decodes or fails. It must never panic.
		_, _, _ = audit.Read(t.Context(), s, acceptAll{}, key)
	})
}

// scopeVerifier accepts every signature in one scope and none in others.
type scopeVerifier string

func (v scopeVerifier) Verify(_ context.Context, scope string, _ []byte, _ []*margitv1.Signature) error {
	if scope != string(v) {
		return errors.New("wrong scope")
	}
	return nil
}

// Endorsements of audit events use the scope signing.ScopeAudit.
func TestReadScope(t *testing.T) {
	s := fake.New(nil)
	if _, _, err := audit.Read(t.Context(), s, scopeVerifier(signing.ScopeAudit), write(t, s)); err != nil {
		t.Fatalf("Read: %v", err)
	}
}
