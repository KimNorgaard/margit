package token_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var actor = wal.Actor{Subject: "serviceaccount:admin", TokenID: "01JF0000000000000000000001", RequestID: "01JF000000000000000000000R"}

func actedBy(e *margitv1.AuditEvent) bool {
	return e.GetActor() == actor.Subject && e.GetActorTokenId() == actor.TokenID && e.GetRequestId() == actor.RequestID
}

func newKey(t *testing.T) (token.Key, token.Keys) {
	t.Helper()
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	k, err := token.NewKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	return k, token.Keys{k.ID: k}
}

func auditEvents(t *testing.T, st *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	var out []*margitv1.AuditEvent
	for o, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), st, v, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func TestIssueAudited(t *testing.T) {
	k, keys := newKey(t)
	now := time.Now()
	st := fake.New(nil)
	c := token.Claims{Subject: "serviceaccount:flux", Scopes: []string{"acme/*:write", "acme/app:read"}}
	tok, id, expires, err := token.IssueAudited(t.Context(), audit.NewWriter(st, signingtest.Signer(), time.Now), actor, k, c, 8784*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	at, err := token.Verify(keys, tok, now)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if at.GetSubject() != c.Subject || !slices.Equal(at.GetScopes(), c.Scopes) || at.GetId() != id || !expires.Equal(at.GetExpiresAt().AsTime()) {
		t.Errorf("claims %v", at)
	}
	es := auditEvents(t, st)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	ti := es[0].GetTokenIssued()
	if !actedBy(es[0]) || ti.GetTokenId() != id || ti.GetSubject() != c.Subject ||
		!slices.Equal(ti.GetScopes(), c.Scopes) || !ti.GetExpires().AsTime().Equal(at.GetExpiresAt().AsTime()) {
		t.Errorf("event %v, want token %s of %s by %s", es[0], id, c.Subject, actor)
	}
	for o, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		r, err := st.Get(t.Context(), o.Key, "")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(tok)) {
			t.Errorf("%s holds the token", o.Key)
		}
	}

	boom := errors.New("boom")
	failing := fake.New(nil)
	failing.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(boom)})
	if tok, _, _, err := token.IssueAudited(t.Context(), audit.NewWriter(failing, signingtest.Signer(), time.Now), actor, k, c, time.Hour, now); !errors.Is(err, boom) || tok != "" {
		t.Errorf("failing audit: %q, %v, want no token and %v", tok, err, boom)
	}
}

func TestValidSubject(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 2)
	for _, s := range []string{"serviceaccount:flux", "oidc-" + key + ":alice", "oidc-" + key + ":a:b", "oidc-" + key + ":\n", "oidc:alice"} {
		if !token.ValidSubject(s) {
			t.Errorf("%q refused", s)
		}
	}
	if token.ValidSubject("forge:web") {
		t.Error("the actor of a merge cancellation is a valid subject")
	}
}

func TestRevokeAudited(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := fake.New(func() time.Time { return now })
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	c := token.NewRevocationCache(st, func() time.Time { return now })
	k, keys := newKey(t)
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)

	// A token issued within MaxSkew after the revocation is revoked too.
	tokA, id, err := token.Issue(k, token.Claims{Subject: "a"}, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tokAhead, _, err := token.Issue(k, token.Claims{Subject: "s"}, now.Add(token.MaxSkew-time.Second), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := token.RevokeAudited(t.Context(), st, aw, actor, id, "", now); err != nil {
		t.Fatal(err)
	}
	before, err := token.RevokeAudited(t.Context(), st, aw, actor, "", "s", now)
	if err != nil {
		t.Fatal(err)
	}
	if !before.Equal(now.Add(token.MaxSkew)) {
		t.Errorf("before %v, want now+%v", before, token.MaxSkew)
	}
	if before, _ := token.RevokeAudited(t.Context(), st, aw, actor, "", "s", now.Add(time.Millisecond)); !before.Equal(now.Add(token.MaxSkew + time.Second)) {
		t.Errorf("before %v, want the next whole second", before)
	}
	for name, tok := range map[string]string{"by ID": tokA, "issued ahead": tokAhead} {
		at, err := token.Verify(keys, tok, now)
		if err != nil {
			t.Fatal(err)
		}
		if revoked, err := c.Revoked(t.Context(), at); !revoked || err != nil {
			t.Errorf("%s: %v, %v, want revoked", name, revoked, err)
		}
	}

	es := auditEvents(t, st)
	got := make([]string, 0, len(es))
	for _, e := range es {
		r := e.GetTokenRevoked()
		if !actedBy(e) || r == nil {
			t.Fatalf("event %v, want a revocation by %v", e, actor)
		}
		before := "-"
		if r.GetBefore() != nil {
			before = r.GetBefore().AsTime().Sub(now).String()
		}
		got = append(got, r.GetTokenId()+"|"+r.GetSubject()+"|"+before)
	}
	slices.Sort(got)
	want := []string{"|s|" + token.MaxSkew.String(), "|s|" + (token.MaxSkew + time.Second).String(), id + "||-"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

func TestRevokeAuditedAuditFails(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := fake.New(func() time.Time { return now })
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)})
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
	id := ulid.New(now)
	if _, err := token.RevokeAudited(t.Context(), st, aw, actor, id, "", now); !errors.Is(err, boom) {
		t.Fatalf("by ID: %v, want %v", err, boom)
	}
	if _, err := token.RevokeAudited(t.Context(), st, aw, actor, "", "serviceaccount:flux", now); !errors.Is(err, boom) {
		t.Fatalf("by subject: %v, want %v", err, boom)
	}
	for _, args := range [][2]string{{"", ""}, {id, "serviceaccount:flux"}} {
		if _, err := token.RevokeAudited(t.Context(), st, audit.NewWriter(st, signingtest.Signer(), time.Now), actor, args[0], args[1], now); !errors.Is(err, token.ErrInvalid) {
			t.Errorf("RevokeAudited(%q, %q): %v, want ErrInvalid", args[0], args[1], err)
		}
	}
	revs, err := st.Get(t.Context(), token.RevocationsKey, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(revs.Body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := token.DecodeRevocations(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.GetTokenIds()) != 0 || len(r.GetSubjects()) != 0 {
		t.Errorf("revocations %v, want none without an event", r)
	}
}

// disconnects cancels the request when the revocations are written, as a
// client that gives up after the audit event does.
type disconnects struct {
	*fake.Store
	cancel context.CancelFunc
}

func (d disconnects) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == token.RevocationsKey {
		d.cancel()
	}
	return d.Store.Put(ctx, key, body, size, cond)
}

func TestRevokeAuditedClientGone(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := fake.New(func() time.Time { return now })
	if err := token.EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	id := ulid.New(now)
	if _, err := token.RevokeAudited(ctx, disconnects{st, cancel}, audit.NewWriter(st, signingtest.Signer(), time.Now), actor, id, "", now); err != nil {
		t.Fatal(err)
	}
	o, err := st.Get(t.Context(), token.RevocationsKey, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := token.DecodeRevocations(b)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.GetTokenIds(), id) {
		t.Errorf("revocations %v, want %s", r, id)
	}
}

// unfinished returns what the callback of a sign-in sets in a confirmation.
func unfinished(sub string) *margitv1.ReviewConfirmation {
	return &margitv1.ReviewConfirmation{
		Org: "acme", Repo: "app",
		RepoId:              "01JF0000000000000000000001",
		PullRequestId:       "01JF0000000000000000000002",
		VersionId:           "01JF0000000000000000000003",
		LatestWithdrawalSeq: 7,
		Subject:             authn.HumanSubject("https://idp.example", sub),
	}
}

// The event holds the cookie's token ID, subject, scope and expiry, and nothing else
// of it.
func TestIssueConfirmation(t *testing.T) {
	k, keys := newKey(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 123456789, time.UTC)
	st := fake.New(nil)
	aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
	cookie, id, err := token.IssueConfirmation(t.Context(), aw, k, unfinished("alice"), now)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := token.OpenConfirmation(keys, cookie, now)
	if err != nil {
		t.Fatal(err)
	}
	want := unfinished("alice")
	want.SchemaVersion, want.OperationId, want.TokenId = 1, rc.GetOperationId(), id
	want.IssuedAt, want.FormToken, want.Scope = rc.GetIssuedAt(), rc.GetFormToken(), "acme/app:write"
	if !proto.Equal(rc, want) || rc.GetOperationId() == id || !rc.GetIssuedAt().AsTime().Equal(now.Truncate(time.Millisecond)) {
		t.Errorf("confirmation %v, want %v", rc, want)
	}

	es := auditEvents(t, st)
	if len(es) != 1 {
		t.Fatalf("%d events, want 1", len(es))
	}
	g := es[0].GetReviewGrant()
	if es[0].GetActor() != rc.GetSubject() || es[0].GetActorTokenId() != "" ||
		g.GetTokenId() != id || g.GetSubject() != rc.GetSubject() || !slices.Equal(g.GetScopes(), []string{rc.GetScope()}) ||
		!g.GetExpires().AsTime().Equal(rc.GetIssuedAt().AsTime().Add(30*time.Minute)) ||
		g.GetPurpose() != margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_APPROVAL {
		t.Errorf("event %v, want the grant of %v", es[0], rc)
	}
	b, err := proto.Marshal(es[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{rc.GetRepoId(), rc.GetPullRequestId(), rc.GetVersionId(), rc.GetOperationId(), rc.GetFormToken(), cookie} {
		if bytes.Contains(b, []byte(v)) {
			t.Errorf("the event holds %s", v)
		}
	}

	again, _, err := token.IssueConfirmation(t.Context(), aw, k, unfinished("alice"), now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := token.OpenConfirmation(keys, again, now)
	if err != nil {
		t.Fatal(err)
	}
	if other.GetTokenId() == id || other.GetOperationId() == rc.GetOperationId() || other.GetFormToken() == rc.GetFormToken() {
		t.Error("two confirmations share a random value")
	}
}

func TestIssueConfirmationFails(t *testing.T) {
	k, _ := newKey(t)
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		subject string
		fault   *fake.Fault
		want    error
		events  int
	}{
		"subject too long": {strings.Repeat("a", 256), nil, token.ErrInvalid, 0},
		"audit fails":      {"alice", new(fake.Fail(boom)), boom, 0},
		"reply lost":       {"alice", new(fake.DropResponse()), nil, 1},
	} {
		st := fake.New(nil)
		if tc.fault != nil {
			st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: *tc.fault})
		}
		cookie, id, err := token.IssueConfirmation(t.Context(), audit.NewWriter(st, signingtest.Signer(), time.Now), k, unfinished(tc.subject), time.Now())
		if !errors.Is(err, tc.want) || (cookie != "") != (tc.want == nil) || (id != "") != (tc.want == nil) {
			t.Errorf("%s: cookie %q, ID %q, %v, want %v", name, cookie, id, err, tc.want)
		}
		if n := len(auditEvents(t, st)); n != tc.events {
			t.Errorf("%s: %d events, want %d", name, n, tc.events)
		}
	}
}

func ticketFor(deadline time.Time) *margitv1.MergeTicket {
	return &margitv1.MergeTicket{
		SchemaVersion: token.MergeTicketSchemaVersion, Org: "acme", Repo: "app",
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
		OperationId:   "01JF0000000000000000000004",
		ForgeClientId: "web-client-1",
		Deadline:      timestamppb.New(deadline),
		RequestDigest: bytes.Repeat([]byte{5}, 48),
	}
}

// The confirmation and the event end at the ticket's deadline, to the nanosecond and
// however late the person signs in. The event holds nothing else of the ticket.
func TestIssueMergeConfirmation(t *testing.T) {
	k, keys := newKey(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 123456789, time.UTC)
	subject := authn.HumanSubject("https://idp.example", "alice")
	for _, left := range []time.Duration{15 * time.Minute, time.Minute + 7, 1} {
		st, mt := fake.New(nil), ticketFor(now.Add(left))
		cookie, id, err := token.IssueMergeConfirmation(t.Context(), audit.NewWriter(st, signingtest.Signer(), time.Now), k, mt, subject, now)
		if err != nil {
			t.Fatalf("%v left: %v", left, err)
		}
		mc, err := token.OpenMergeConfirmation(keys, cookie, now)
		if err != nil {
			t.Fatalf("%v left: %v", left, err)
		}
		if !proto.Equal(mc.GetMergeTicket(), mt) || mc.GetSubject() != subject || mc.GetTokenId() != id || mc.GetScope() != "acme/app:write" ||
			!mc.GetIssuedAt().AsTime().Equal(now.Truncate(time.Millisecond)) {
			t.Errorf("%v left: confirmation %v", left, mc)
		}
		if _, err := token.OpenConfirmation(keys, cookie, now); !errors.Is(err, token.ErrInvalid) {
			t.Errorf("%v left: opened as an approval: %v", left, err)
		}

		es := auditEvents(t, st)
		if len(es) != 1 {
			t.Fatalf("%v left: %d events, want 1", left, len(es))
		}
		g := es[0].GetReviewGrant()
		if es[0].GetActor() != subject || es[0].GetActorTokenId() != "" ||
			g.GetTokenId() != id || g.GetSubject() != subject || !slices.Equal(g.GetScopes(), []string{"acme/app:write"}) ||
			!proto.Equal(g.GetExpires(), mt.GetDeadline()) || g.GetPurpose() != margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE {
			t.Errorf("%v left: event %v, want the grant of %v", left, es[0], mc)
		}
		b, err := proto.Marshal(es[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{mt.GetRepoId(), mt.GetPullRequestId(), mt.GetVersionId(), mt.GetOperationId(), mt.GetForgeClientId(), string(mt.GetRequestDigest()), mc.GetFormToken(), cookie} {
			if bytes.Contains(b, []byte(v)) {
				t.Errorf("%v left: the event holds %q", left, v)
			}
		}
	}
}

func TestIssueMergeConfirmationFails(t *testing.T) {
	k, _ := newKey(t)
	boom := errors.New("boom")

	// The time in the token ID is that of now without the last 456789 ns.
	now := time.Date(2026, 12, 12, 12, 0, 0, 123456789, time.UTC)
	for name, tc := range map[string]struct {
		sub    string
		left   time.Duration
		fault  *fake.Fault
		want   error
		events int
	}{
		"deadline":              {"alice", 0, nil, token.ErrInvalid, 0},
		"deadline just passed":  {"alice", -1, nil, token.ErrInvalid, 0},
		"deadline too far away": {"alice", time.Hour, nil, token.ErrInvalid, 0},
		"subject too long":      {strings.Repeat("a", 256), time.Minute, nil, token.ErrInvalid, 0},
		"audit fails":           {"alice", time.Minute, new(fake.Fail(boom)), boom, 0},
		"reply lost":            {"alice", time.Minute, new(fake.DropResponse()), nil, 1},
	} {
		st := fake.New(nil)
		if tc.fault != nil {
			st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: *tc.fault})
		}
		cookie, id, err := token.IssueMergeConfirmation(t.Context(), audit.NewWriter(st, signingtest.Signer(), time.Now), k,
			ticketFor(now.Add(tc.left)), authn.HumanSubject("https://idp.example", tc.sub), now)
		if !errors.Is(err, tc.want) || (cookie != "") != (tc.want == nil) || (id != "") != (tc.want == nil) {
			t.Errorf("%s: cookie %q, ID %q, %v, want %v", name, cookie, id, err, tc.want)
		}
		if n := len(auditEvents(t, st)); n != tc.events {
			t.Errorf("%s: %d events, want %d", name, n, tc.events)
		}
	}
}

func TestIssueSSHLoginConfirmation(t *testing.T) {
	k, keys := newKey(t)
	now := time.Now()
	boom := errors.New("down")
	for _, tc := range []struct {
		name         string
		scopes, want []string
		fault        *fake.Fault
		err          error
	}{
		{"reduced", []string{"host:admin", "acme/*:admin"}, []string{"acme/*:write"}, nil, nil},
		{"no grant", []string{"host:admin"}, nil, nil, nil},
		{"bad state", nil, nil, nil, token.ErrInvalid},
		{"failed", nil, nil, new(fake.Fail(boom)), boom},
		{"lost reply", nil, nil, new(fake.DropResponse()), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := fake.New(nil)
			if tc.fault != nil {
				st.Add(fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: *tc.fault})
			}
			c := &margitv1.SSHLoginConfirmation{
				SchemaVersion: 1, Epoch: ulid.New(now), AccountId: ulid.New(now),
				Subject: authn.HumanSubject("https://idp.example", "alice"), TokenId: ulid.New(now),
				SignedInAt: timestamppb.New(now.Add(-time.Minute)), Scopes: tc.scopes,
			}
			if errors.Is(tc.err, token.ErrInvalid) {
				c.Epoch = ""
			}
			aw := audit.NewWriter(st, signingtest.Signer(), time.Now)
			s, err := token.IssueSSHLoginConfirmation(t.Context(), aw, k, c)
			events := auditEvents(t, st)
			if !errors.Is(err, tc.err) || (s == "") != (err != nil) {
				t.Fatalf("cookie present %v, error %v", s != "", err)
			}
			if err != nil {
				if len(events) != 0 {
					t.Fatal("unexpected audit event")
				}
				return
			}
			got, err := token.OpenSSHLoginConfirmation(keys, s, now)
			if err != nil || !slices.Equal(got.GetScopes(), tc.want) || !proto.Equal(got, c) || len(events) != 1 {
				t.Fatalf("unexpected confirmation or event count %d: %v", len(events), err)
			}
			ev := events[0]
			want := &margitv1.SSHLoginIssued{
				Subject: c.GetSubject(), TokenId: c.GetTokenId(), Scopes: tc.want,
				Expires: timestamppb.New(now.Truncate(time.Millisecond).Add(10 * time.Minute)),
			}
			if ev.GetActor() != c.GetSubject() || ev.GetActorTokenId() != "" || !proto.Equal(ev.GetSshLoginIssued(), want) {
				t.Fatal("wrong actor or SSH login event")
			}
		})
	}
}
