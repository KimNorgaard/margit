package storageapi_test

import (
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	neturl "net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var auditBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// auditEnv holds five events, one of each body type, with the third and
// fourth in the same millisecond, and four corrupt objects among them.
type auditEnv struct {
	*env
	ids     map[string]string // body type to event ID
	corrupt []string
	keys    []string // every key without audit/, in order
}

func newAuditEnv(t *testing.T) *auditEnv {
	t.Helper()
	e := &auditEnv{env: newEnv(t, builtin.New()), ids: map[string]string{}}
	expires := timestamppb.New(auditBase.Add(time.Hour))
	for _, ev := range []struct {
		at   time.Duration
		name string
		body *margitv1.AuditEvent
	}{
		{time.Second, "token_issued", &margitv1.AuditEvent{Body: &margitv1.AuditEvent_TokenIssued{TokenIssued: &margitv1.TokenIssued{
			TokenId: "01JF0000000000000000000003", Subject: "serviceaccount:ci", Scopes: []string{"acme/*:read", "acme/app:write"}, Expires: expires,
		}}}},
		{2 * time.Second, "token_revoked", &margitv1.AuditEvent{Body: &margitv1.AuditEvent_TokenRevoked{TokenRevoked: &margitv1.TokenRevoked{
			Subject: "serviceaccount:ci", Before: expires,
		}}}},
		{3 * time.Second, "signing_key_added", &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SigningKeyAdded{SigningKeyAdded: &margitv1.SigningKeyAdded{
			KeyId: "k1", Algorithm: "ed25519",
		}}}},
		{3 * time.Second, "organization_created", &margitv1.AuditEvent{
			Actor: "serviceaccount:admin", ActorTokenId: "01JF0000000000000000000001", RequestId: "01JF000000000000000000000R",
			Body: &margitv1.AuditEvent_OrganizationCreated{OrganizationCreated: &margitv1.OrganizationCreated{OrgId: "01JF00000000000000000000AC", Name: "acme"}},
		}},
		{4 * time.Second, "signing_key_revoked", &margitv1.AuditEvent{Body: &margitv1.AuditEvent_SigningKeyRevoked{SigningKeyRevoked: &margitv1.SigningKeyRevoked{
			KeyIds: []string{"k0", "k1"}, Before: expires,
		}}}},
	} {
		w := audit.NewWriter(e.s, signingtest.Signer(), func() time.Time { return auditBase.Add(ev.at) })
		if err := w.Write(t.Context(), ev.body); err != nil {
			t.Fatal(err)
		}
		e.ids[ev.name] = ev.body.GetId()
	}

	valid := e.object(audit.Prefix + e.ids["token_issued"])
	var se margitv1.SignedAuditEvent
	if err := proto.Unmarshal(valid, &se); err != nil {
		t.Fatal(err)
	}
	se.Event = append(se.Event, 0)
	tampered, err := proto.Marshal(&se)
	if err != nil {
		t.Fatal(err)
	}
	for key, b := range map[string][]byte{
		// Junk at keys that sort before and after every event.
		"00junk": []byte("junk"),
		"zz/x":   []byte("junk"),
		// A valid event copied to another ULID.
		ulid.New(auditBase.Add(2500 * time.Millisecond)): valid,
		// An event whose signatures don't cover it.
		ulid.New(auditBase.Add(3500 * time.Millisecond)): tampered,
	} {
		e.put(audit.Prefix+key, b)
		e.corrupt = append(e.corrupt, key)
	}
	for o, err := range e.s.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		e.keys = append(e.keys, o.Key[len(audit.Prefix):])
	}
	return e
}

func (e *auditEnv) object(key string) []byte {
	e.t.Helper()
	o, err := e.s.Get(e.t.Context(), key, "")
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *auditEnv) put(key string, b []byte) {
	e.t.Helper()
	if _, err := e.s.Put(e.t.Context(), key, strings.NewReader(string(b)), int64(len(b)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
}

// list follows Link from path and returns every event and the page sizes.
func (e *auditEnv) list(path string) ([]storageapiv1.AuditEvent, []int) {
	e.t.Helper()
	var got []storageapiv1.AuditEvent
	var sizes []int
	for path != "" {
		if len(sizes) == 10 {
			e.t.Fatal("too many pages")
		}
		r := e.do("GET", path, "admin", "")
		var list storageapiv1.AuditEventList
		r.decode(e.t, http.StatusOK, &list)
		got = append(got, list.Events...)
		sizes = append(sizes, len(list.Events))
		path = nextLink(e.t, r)
		if u, _ := neturl.Parse(path); u != nil && u.Query().Has("since") {
			e.t.Errorf("Link %q carries since", path)
		}
	}
	return got, sizes
}

// corruptEvent is the event a corrupt object at id reads as.
func corruptEvent(id string) storageapiv1.AuditEvent {
	return storageapiv1.AuditEvent{Id: id, Corrupt: true, KeyIds: []string{}}
}

func ids(events []storageapiv1.AuditEvent) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Id)
	}
	return out
}

func TestListAudit(t *testing.T) {
	e := newAuditEnv(t)
	got, sizes := e.list("/-/api/v1/audit?limit=4")
	if !slices.Equal(ids(got), e.keys) || !slices.Equal(sizes, []int{4, 4, 1}) {
		t.Fatalf("ids %v in pages %v, want %v in pages of 4", ids(got), sizes, e.keys)
	}

	byID := map[string]storageapiv1.AuditEvent{}
	for _, ev := range got {
		byID[ev.Id] = ev
		corrupt := slices.Contains(e.corrupt, ev.Id)
		if ev.Corrupt != corrupt {
			t.Errorf("%s: corrupt %v, want %v", ev.Id, ev.Corrupt, corrupt)
		}
		if corrupt && !reflect.DeepEqual(ev, corruptEvent(ev.Id)) {
			t.Errorf("corrupt %s has more than its ID: %v", ev.Id, ev)
		}
		if !corrupt && (len(ev.KeyIds) != 2 || ev.Time == nil) {
			t.Errorf("%s has keys %v and time %v", ev.Id, ev.KeyIds, ev.Time)
		}
	}
	expires := auditBase.Add(time.Hour)
	if b := byID[e.ids["token_issued"]].TokenIssued; b.TokenId != "01JF0000000000000000000003" || b.Subject != "serviceaccount:ci" ||
		!slices.Equal(b.Scopes, []string{"acme/*:read", "acme/app:write"}) || !apiTime(t, b.Expires).Equal(expires) {
		t.Errorf("token_issued = %v", b)
	}
	if b := byID[e.ids["token_revoked"]].TokenRevoked; b.Subject != "serviceaccount:ci" || b.TokenId != "" || !apiTime(t, b.Before).Equal(expires) {
		t.Errorf("token_revoked = %v", b)
	}
	if b := byID[e.ids["signing_key_added"]].SigningKeyAdded; b.KeyId != "k1" || b.Algorithm != "ed25519" {
		t.Errorf("signing_key_added = %v", b)
	}
	if ev := byID[e.ids["organization_created"]]; ev.OrganizationCreated.OrgId != "01JF00000000000000000000AC" || ev.OrganizationCreated.Name != "acme" ||
		ev.Actor != "serviceaccount:admin" || ev.ActorTokenId != "01JF0000000000000000000001" || ev.RequestId != "01JF000000000000000000000R" ||
		!apiTime(t, ev.Time).Equal(auditBase.Add(3*time.Second)) {
		t.Errorf("organization_created = %v", ev)
	}
	if b := byID[e.ids["signing_key_revoked"]].SigningKeyRevoked; !slices.Equal(b.KeyIds, []string{"k0", "k1"}) || !apiTime(t, b.Before).Equal(expires) {
		t.Errorf("signing_key_revoked = %v", b)
	}
}

// TestListAuditFolder has an object at audit/ itself, as a bucket console
// writes for a folder. The list leaves it out, so its pages end.
func TestListAuditFolder(t *testing.T) {
	e := newAuditEnv(t)
	e.put(audit.Prefix, nil)
	if got, _ := e.list("/-/api/v1/audit?limit=1"); !slices.Equal(ids(got), e.keys) {
		t.Errorf("ids %v, want %v", ids(got), e.keys)
	}
}

func TestListAuditSince(t *testing.T) {
	e := newAuditEnv(t)
	from := func(id string) []string { return e.keys[slices.Index(e.keys, id):] }
	third := min(e.ids["signing_key_added"], e.ids["organization_created"])
	for since, want := range map[string][]string{
		"1969-12-31T23:59:59Z": e.keys,
		"2026-01-01T00:00:00Z": e.keys[1:],
		// Within the millisecond of the third and fourth events.
		"2026-01-01T00:00:03.0005Z":      from(third),
		"2026-01-01T01:00:03.0005+01:00": from(third),
		"2026-01-01T00:00:03.001Z":       e.keys[slices.Index(e.keys, third)+2:],
		"2027-01-01T00:00:00Z":           e.keys[len(e.keys)-1:],
	} {
		got, _ := e.list("/-/api/v1/audit?limit=3&since=" + neturl.QueryEscape(since))
		if !slices.Equal(ids(got), want) {
			t.Errorf("since %s = %v, want %v", since, ids(got), want)
		}
	}
	// A cursor takes precedence over since.
	got, _ := e.list("/-/api/v1/audit?since=2027-01-01T00:00:00Z&cursor=00junk")
	if !slices.Equal(ids(got), e.keys[1:]) {
		t.Errorf("cursor with since = %v, want %v", ids(got), e.keys[1:])
	}
	for _, q := range []string{"since=yesterday", "since=2026-01-01", "limit=0"} {
		if r := e.do("GET", "/-/api/v1/audit?"+q, "admin", ""); r.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422", q, r.status)
		}
	}
}

func TestGetAudit(t *testing.T) {
	e := newAuditEnv(t)
	var ev storageapiv1.AuditEvent
	e.do("GET", "/-/api/v1/audit/"+e.ids["signing_key_added"], "admin", "").decode(t, http.StatusOK, &ev)
	if ev.SigningKeyAdded.KeyId != "k1" || ev.Corrupt {
		t.Errorf("event = %v", &ev)
	}
	for _, id := range e.corrupt {
		if !ulid.Valid(id) {
			continue
		}
		var ev storageapiv1.AuditEvent
		e.do("GET", "/-/api/v1/audit/"+id, "admin", "").decode(t, http.StatusOK, &ev)
		if !reflect.DeepEqual(ev, corruptEvent(id)) {
			t.Errorf("corrupt %s = %v", id, &ev)
		}
	}
	// Only a ULID names an event, so junk at other keys is only in the list.
	for _, id := range []string{"00junk", ulid.New(auditBase), strings.ToLower(e.ids["signing_key_added"])} {
		if r := e.do("GET", "/-/api/v1/audit/"+id, "admin", ""); r.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", id, r.status)
		}
	}
}

// TestAuditStoreError fails the read of one valid event. The request fails,
// and the event is never shown as corrupt.
func TestAuditStoreError(t *testing.T) {
	e := newAuditEnv(t)
	id := e.ids["token_revoked"]
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: audit.Prefix + id, Fault: fake.Fail(errors.New("boom"))})
	for _, path := range []string{"/-/api/v1/audit", "/-/api/v1/audit/" + id} {
		if r := e.do("GET", path, "admin", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", path, r.status)
		}
	}
	e.s.Add(fake.Rule{Op: fake.OpList, Key: audit.Prefix, Fault: fake.Fail(errors.New("boom"))})
	if r := e.do("GET", "/-/api/v1/audit?since=2027-01-01T00:00:00Z", "admin", ""); r.status != http.StatusInternalServerError {
		t.Errorf("list error: status %d, want 500", r.status)
	}
}

func TestAuditRefused(t *testing.T) {
	e := newAuditEnv(t)
	for _, path := range []string{"/-/api/v1/audit", "/-/api/v1/audit/" + e.ids["token_issued"]} {
		for who, want := range map[string]int{"": http.StatusUnauthorized, "acmeadmin": http.StatusForbidden, "reader": http.StatusForbidden} {
			if r := e.do("GET", path, who, ""); r.status != want {
				t.Errorf("%q on %s: status %d, want %d", who, path, r.status, want)
			}
		}
	}
}

func TestSessionAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), time.Now)
	id := ulid.New(auditBase)
	exp := timestamppb.New(auditBase.Add(8 * time.Hour))
	scopes := []string{"acme/*:read", "acme/app:read", "acme/web:read"}
	readOnly := &margitv1.SessionGrant{SessionId: id, Subject: "alice", Scopes: scopes, Expires: exp}
	withWrite := &margitv1.SessionGrant{SessionId: id, Subject: "alice", Scopes: scopes, Expires: exp, Writable: []uint32{0, 2}}
	end := &margitv1.SessionEndRequested{SessionId: id, Subject: "alice"}
	for _, ev := range []*margitv1.AuditEvent{
		{Actor: "alice", Body: &margitv1.AuditEvent_SessionGrant{SessionGrant: readOnly}},
		{Actor: "alice", Body: &margitv1.AuditEvent_SessionGrant{SessionGrant: withWrite}},
		{Actor: "alice", Body: &margitv1.AuditEvent_SessionEndRequested{SessionEndRequested: end}},
	} {
		if err := w.Write(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		var got storageapiv1.AuditEvent
		r := e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "")
		r.decode(t, http.StatusOK, &got)
		if want := ev.GetSessionGrant(); want != nil {
			if g := got.SessionGrant; g == nil || g.SessionId != id || g.Subject != "alice" || !slices.Equal(g.Scopes, scopes) || !slices.Equal(g.Writable, want.GetWritable()) || !apiTime(t, g.Expires).Equal(exp.AsTime()) {
				t.Errorf("grant: %+v", g)
			}
			if want == readOnly && !strings.Contains(string(r.body), `"writable":[]`) {
				t.Errorf("read-only grant: %s, want an empty writable", r.body)
			}
		} else if x := got.SessionEndRequested; x == nil || x.SessionId != id || x.Subject != "alice" {
			t.Errorf("end request: %+v", x)
		}
	}
}

func TestReviewGrantAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), func() time.Time { return auditBase })
	id, request := ulid.New(auditBase), ulid.New(auditBase)
	exp := auditBase.Add(30 * time.Minute)
	for purpose, tc := range map[margitv1.ReviewGrantPurpose]struct{ name, golden string }{
		margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_APPROVAL: {"REVIEW_GRANT_PURPOSE_APPROVAL", "approval"},
		margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_MERGE:    {"REVIEW_GRANT_PURPOSE_MERGE", "merge"},
		3: {"3", "unknown"}, // A value no release defines.
	} {
		ev := &margitv1.AuditEvent{Actor: "alice", RequestId: request, Body: &margitv1.AuditEvent_ReviewGrant{ReviewGrant: &margitv1.ReviewGrant{
			TokenId: id, Subject: "alice", Scopes: []string{"acme/app:write"}, Expires: timestamppb.New(exp), Purpose: purpose,
		}}}
		if err := w.Write(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		r := e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "")
		var got storageapiv1.AuditEvent
		r.decode(t, http.StatusOK, &got)
		golden(t, "get_audit_review_grant_"+tc.golden, r.body)
		if got.Corrupt || got.Actor != "alice" || got.ActorTokenId != "" || got.RequestId != request {
			t.Errorf("%s: header %+v", tc.name, got)
		}
		want := &storageapiv1.AuditReviewGrant{TokenId: id, Subject: "alice", Scopes: []string{"acme/app:write"}, Expires: &exp, Purpose: tc.name}
		if !reflect.DeepEqual(got.ReviewGrant, want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got.ReviewGrant, want)
		}
	}
}

func TestSSHLoginIssuedAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), func() time.Time { return auditBase })
	expires := auditBase.Add(10 * time.Minute)
	for _, scopes := range [][]string{{"acme/*:read", "acme/app:write"}, {}} {
		id, request := ulid.New(auditBase), ulid.New(auditBase)
		ev := &margitv1.AuditEvent{Actor: alice, RequestId: request, Body: &margitv1.AuditEvent_SshLoginIssued{SshLoginIssued: &margitv1.SSHLoginIssued{
			TokenId: id, Subject: alice, Scopes: scopes, Expires: timestamppb.New(expires),
		}}}
		if err := w.Write(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		r := e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "")
		var got storageapiv1.AuditEvent
		r.decode(t, http.StatusOK, &got)
		if len(scopes) != 0 {
			golden(t, "get_audit_ssh_login_issued", r.body)
		}
		want := &storageapiv1.AuditSSHLoginIssued{TokenId: id, Subject: alice, Scopes: scopes, Expires: &expires}
		if got.Corrupt || got.Actor != alice || got.ActorTokenId != "" || got.RequestId != request ||
			len(got.KeyIds) != 2 || !reflect.DeepEqual(got.SshLoginIssued, want) {
			t.Fatalf("got %+v with body %+v, want %+v", got, got.SshLoginIssued, want)
		}
		list, _ := e.list("/-/api/v1/audit")
		if i := slices.Index(ids(list), ev.GetId()); i < 0 || !reflect.DeepEqual(list[i], got) {
			t.Errorf("list disagrees with get for %s", ev.GetId())
		}
	}
}

func TestRefPolicyGrantAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), func() time.Time { return auditBase })
	const (
		id      = "01JF0000000000000000000003"
		request = "01JF0000000000000000000004"
		repoID  = "01JF0000000000000000000005"
	)
	full := &margitv1.RefPolicyGrant{
		Subject: alice, AccountId: aliceID, TokenId: id, Org: "acme", Repo: "app", RepoId: repoID,
		IssuedAt: timestamppb.New(auditBase), Expires: timestamppb.New(auditBase.Add(10 * time.Minute)),
	}
	for name, tc := range map[string]struct {
		grant *margitv1.RefPolicyGrant
		want  map[string]any
	}{
		"full": {full, map[string]any{
			"subject": alice, "account_id": aliceID, "token_id": id, "org": "acme", "repo": "app", "repo_id": repoID,
			"issued_at": "2026-01-01T00:00:00Z", "expires": "2026-01-01T00:10:00Z",
		}},
		"empty": {&margitv1.RefPolicyGrant{}, map[string]any{
			"subject": "", "account_id": "", "token_id": "", "org": "", "repo": "", "repo_id": "", "issued_at": nil, "expires": nil,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ev := &margitv1.AuditEvent{Actor: alice, RequestId: request, Body: &margitv1.AuditEvent_RefPolicyGrant{RefPolicyGrant: tc.grant}}
			if err := w.Write(t.Context(), ev); err != nil {
				t.Fatal(err)
			}
			r := e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "")
			var body map[string]any
			r.decode(t, http.StatusOK, &body)
			if !reflect.DeepEqual(body["ref_policy_grant"], any(tc.want)) {
				t.Errorf("ref_policy_grant = %v, want %v", body["ref_policy_grant"], tc.want)
			}
			var got storageapiv1.AuditEvent
			r.decode(t, http.StatusOK, &got)
			if got.Corrupt || got.Actor != alice || got.ActorTokenId != "" || got.RequestId != request || len(got.KeyIds) != 2 {
				t.Errorf("header %+v", got)
			}
			list, _ := e.list("/-/api/v1/audit")
			if i := slices.Index(ids(list), ev.GetId()); i < 0 || !reflect.DeepEqual(list[i], got) {
				t.Errorf("list disagrees with get for %s", ev.GetId())
			}
		})
	}
}

func TestSSHLoginKeysAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), func() time.Time { return auditBase })
	k := newSSHKey(t, 1)
	sum := sha256.Sum256(k.pub.Marshal())
	expires := auditBase.Add(8 * time.Hour)
	scopes := []string{"acme/*:read", "acme/app:write"}
	const (
		initialize = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT
		add        = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD
		renew      = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RENEW
		revoke     = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE
		exempt     = margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT
	)
	seen := map[string]storageapiv1.AuditEvent{}
	for _, tc := range []struct {
		operation margitv1.SSHLoginOperation
		name      string
		actor     string
	}{
		{1, "SSH_LOGIN_OPERATION_INIT", "operator"},
		{2, "SSH_LOGIN_OPERATION_SIGN", "operator"},
		{3, "SSH_LOGIN_OPERATION_ADD", alice},
		{4, "SSH_LOGIN_OPERATION_RENEW", alice},
		{5, "SSH_LOGIN_OPERATION_REVOKE", alice},
		{5, "SSH_LOGIN_OPERATION_REVOKE", "operator"},
		{6, "SSH_LOGIN_OPERATION_EXEMPT", "operator"},
		{7, "SSH_LOGIN_OPERATION_RESTORE", "operator"},
		{99, "99", "operator"},
	} {
		c := &margitv1.SSHLoginKeysChanged{Operation: tc.operation, DirectoryId: ulid.New(auditBase), Epoch: ulid.New(auditBase), Generation: 7}
		ev := &margitv1.AuditEvent{Actor: tc.actor, Body: &margitv1.AuditEvent_SshLoginKeysChanged{SshLoginKeysChanged: c}}
		if tc.actor == alice {
			ev.ActorTokenId, ev.RequestId = ulid.New(auditBase), ulid.New(auditBase)
		}
		if tc.operation == initialize {
			c.Generation = 1
		}
		want := &storageapiv1.AuditSSHLoginKeysChanged{Operation: tc.name, DirectoryId: c.GetDirectoryId(), Epoch: c.GetEpoch(), Generation: c.GetGeneration(), Scopes: []string{}}
		if tc.operation == add || tc.operation == renew || tc.operation == revoke || tc.operation == exempt {
			c.Fingerprint, c.Algorithm, c.AccountId = sum[:], k.pub.Type(), aliceID
			want.Fingerprint, want.Algorithm, want.AccountId = &k.fingerprint, new(k.pub.Type()), new(aliceID)
		}
		if tc.operation == add || tc.operation == renew {
			c.GrantTokenId, c.Scopes = ev.GetActorTokenId(), scopes
			want.Scopes = scopes
		}
		if tc.operation == revoke && tc.actor == alice {
			// A later sign-in revokes a different grant. An operator can
			// also revoke a key without a grant after a restore.
			c.GrantTokenId = ulid.New(auditBase)
		}
		if c.GetGrantTokenId() != "" {
			c.GrantExpires = timestamppb.New(expires)
			want.GrantTokenId, want.GrantExpires = &c.GrantTokenId, &expires
		}
		if err := w.Write(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		r := e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "")
		var got storageapiv1.AuditEvent
		r.decode(t, http.StatusOK, &got)
		if got.Corrupt || got.Actor != tc.actor || got.ActorTokenId != ev.GetActorTokenId() || got.RequestId != ev.GetRequestId() || !reflect.DeepEqual(got.SshLoginKeysChanged, want) {
			t.Fatalf("%s: got %+v, want %+v", tc.name, got.SshLoginKeysChanged, want)
		}
		if tc.operation == initialize || tc.operation == add {
			golden(t, "get_audit_"+strings.ToLower(tc.name), r.body)
		}
		seen[ev.GetId()] = got
	}
	list, _ := e.list("/-/api/v1/audit")
	for _, ev := range list {
		if want, ok := seen[ev.Id]; ok {
			if !reflect.DeepEqual(ev, want) {
				t.Errorf("list disagrees with get for %s", ev.Id)
			}
			delete(seen, ev.Id)
		}
	}
	if len(seen) != 0 {
		t.Errorf("list omitted %d events", len(seen))
	}
}

func TestAccountDirectoryAudit(t *testing.T) {
	e := newAuditEnv(t)
	w := audit.NewWriter(e.s, signingtest.Signer(), time.Now)
	const (
		bind       = margitv1.AccountMutation_ACCOUNT_MUTATION_BIND
		resign     = margitv1.AccountMutation_ACCOUNT_MUTATION_RESIGN
		suspend    = margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND
		reactivate = margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE
	)
	for _, m := range []margitv1.AccountMutation{bind, resign, suspend, reactivate} {
		i := &margitv1.AccountDirectoryIntent{
			DirectoryId: ulid.New(auditBase), Epoch: ulid.New(auditBase), Generation: 7,
			WriterToken: []byte(strings.Repeat("\xab", 16)), Mutation: m,
		}
		want := &storageapiv1.AuditAccountDirectoryIntent{
			DirectoryId: i.GetDirectoryId(), Epoch: i.GetEpoch(), Generation: 7,
			WriterToken: strings.Repeat("ab", 16), Mutation: m.String(),
		}
		if m == bind {
			issuer, sub := "https://issuer.example", "Alice"
			i.Issuer, i.Subject = issuer, sub
			want.Issuer, want.Subject = &issuer, &sub
		}
		if m != resign {
			id := ulid.New(auditBase)
			i.AccountId, want.AccountId = id, &id
		}
		ev := &margitv1.AuditEvent{Actor: "operator", Body: &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: i}}
		if err := w.Write(t.Context(), ev); err != nil {
			t.Fatal(err)
		}
		var got storageapiv1.AuditEvent
		e.do("GET", "/-/api/v1/audit/"+ev.GetId(), "admin", "").decode(t, http.StatusOK, &got)
		if !reflect.DeepEqual(got.AccountDirectoryIntent, want) {
			t.Errorf("%s: got %+v, want %+v", m, got.AccountDirectoryIntent, want)
		}
	}
}
