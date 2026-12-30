package token

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	recordKeys = "sessions/*/record"
	endedKeys  = "sessions/*/ended"
	auditKeys  = "audit/*"

	sessionSubject = "oidc-0123456789abcdef0123456789abcdef:alice"
)

var errStore = errors.New("store unreachable")

func digestOf(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// newPod returns the Sessions of one pod, with a revocation cache of its own.
func newPod(st getPutter, k Key, clk func() time.Time) *Sessions {
	return &Sessions{
		Store: st, Keys: Keys{k.ID: k}, IssueKey: k,
		Revocations: NewRevocationCache(st, clk),
		Audit:       audit.NewWriter(st, signingtest.Signer(), clk),
		Now:         clk,
	}
}

func sessionStore(t *testing.T) *fake.Store {
	t.Helper()
	st := fake.New(clock)
	if err := EnsureRevocations(t.Context(), st, now); err != nil {
		t.Fatal(err)
	}
	return st
}

func createSession(t *testing.T, s *Sessions) string {
	t.Helper()
	id, _, err := s.Create(t.Context(), sessionSubject, []string{"acme/app:write"}, false, digestOf("secret"))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// object returns the content of key.
func object(t *testing.T, st objectstore.Getter, key string) []byte {
	t.Helper()
	o, err := st.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// matching returns the keys in st that match pattern.
func matching(t *testing.T, st *fake.Store, pattern string) []string {
	t.Helper()
	var out []string
	for e, err := range st.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := path.Match(pattern, e.Key); ok {
			out = append(out, e.Key)
		}
	}
	return out
}

func sessionEvents(t *testing.T, st *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	v := signingtest.Verifier(t, fake.New(nil))
	keys := matching(t, st, auditKeys)
	out := make([]*margitv1.AuditEvent, 0, len(keys))
	for _, key := range keys {
		_, e, err := audit.Read(t.Context(), st, v, key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func TestSession(t *testing.T) {
	st, k, at := sessionStore(t), key(t, 1), now
	s := newPod(st, k, func() time.Time { return at })
	digest := digestOf("secret")
	id, expires, err := s.Create(t.Context(), sessionSubject,
		[]string{"host:admin", "beta/*:admin", "acme/app:write", "acme/app:read", "acme/app:admin"}, false, digest)
	if err != nil {
		t.Fatal(err)
	}
	want := now.Truncate(time.Millisecond).Add(8 * time.Hour)
	if !ulid.Valid(id) || !expires.Equal(want) {
		t.Fatalf("created %q until %v, want a ULID until %v", id, expires, want)
	}
	if got := matching(t, st, "sessions/*/*"); !slices.Equal(got, []string{"sessions/" + id + "/record"}) {
		t.Errorf("session objects %q, want only the record", got)
	}

	scopes := []string{"acme/app:read", "beta/*:read"}
	toks := make([]string, 0, 3)
	for _, tc := range []struct{ at, expires time.Time }{
		{now, now.Add(5 * time.Minute).Truncate(time.Second)},
		{want.Add(-time.Minute), want},
		{want.Add(-time.Millisecond), want},
	} {
		at = tc.at
		tok, err := s.Exchange(t.Context(), id, digest)
		if err != nil {
			t.Fatalf("exchange at %v: %v", at, err)
		}
		got, err := Verify(s.Keys, tok, at)
		if err != nil {
			t.Fatalf("token at %v: %v", at, err)
		}
		if got.GetId() != id || got.GetSubject() != sessionSubject || !slices.Equal(got.GetScopes(), scopes) || len(got.GetGroups()) != 0 {
			t.Errorf("claims %v, want session %s of %s with %q and no groups", got, id, sessionSubject, scopes)
		}
		if !got.GetExpiresAt().AsTime().Equal(tc.expires) {
			t.Errorf("token at %v expires %v, want %v", at, got.GetExpiresAt().AsTime(), tc.expires)
		}
		toks = append(toks, tok)
	}
	at = want
	if tok, err := s.Exchange(t.Context(), id, digest); !errors.Is(err, ErrInvalid) || tok != "" {
		t.Errorf("exchange at the expiry: %q, %v, want ErrInvalid", tok, err)
	}

	es := sessionEvents(t, st)
	if len(es) != 1 {
		t.Fatalf("%d events, want the grant only", len(es))
	}
	g := es[0].GetSessionGrant()
	if es[0].GetActor() != sessionSubject || g.GetSessionId() != id || g.GetSubject() != sessionSubject ||
		!slices.Equal(g.GetScopes(), scopes) || !g.GetExpires().AsTime().Equal(want) || len(g.GetWritable()) != 0 {
		t.Errorf("event %v, want the grant of %s", es[0], id)
	}
	b := object(t, st, matching(t, st, auditKeys)[0])
	if bytes.Contains(b, digest) {
		t.Error("the audit event holds the digest")
	}
	for _, tok := range toks {
		if bytes.Contains(b, []byte(tok)) {
			t.Error("the audit event holds a token")
		}
	}
}

// A session created with write records which reduced scopes had write or admin
// on exactly the same target. Its tokens never show it.
func TestSessionWritable(t *testing.T) {
	overlapping := []string{
		"host:admin", "beta/lib:read", "beta/*:admin", "acme/web:write", "acme/web:read",
		"acme/docs:read", "acme/app:admin", "acme/app:write", "acme/*:read",
	}
	reduced := []string{"acme/*:read", "acme/app:read", "acme/docs:read", "acme/web:read", "beta/*:read", "beta/lib:read"}
	for name, tc := range map[string]struct {
		scopes   []string
		write    bool
		reduced  []string
		writable []uint32
	}{
		"overlapping":          {overlapping, true, reduced, []uint32{1, 3, 4}},
		"without write":        {overlapping, false, reduced, nil},
		"read only":            {[]string{"acme/app:read"}, true, []string{"acme/app:read"}, nil},
		"first position":       {[]string{"acme/app:write"}, true, []string{"acme/app:read"}, []uint32{0}},
		"host:admin only":      {[]string{"host:admin"}, true, nil, nil},
		"no scopes":            {nil, true, nil, nil},
		"wildcard over a repo": {[]string{"acme/*:write", "acme/app:read"}, true, []string{"acme/*:read", "acme/app:read"}, []uint32{0}},
	} {
		t.Run(name, func(t *testing.T) {
			st := sessionStore(t)
			s := newPod(st, key(t, 1), clock)
			digest := digestOf("secret")
			id, _, err := s.Create(t.Context(), sessionSubject, tc.scopes, tc.write, digest)
			if err != nil {
				t.Fatal(err)
			}
			sess, err := openSession(s.Keys, id, object(t, st, sessionRecordKey(id)))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sess.GetScopes(), tc.reduced) || !slices.Equal(sess.GetWritable(), tc.writable) {
				t.Errorf("record has %q, writable %v, want %q, %v", sess.GetScopes(), sess.GetWritable(), tc.reduced, tc.writable)
			}
			es := sessionEvents(t, st)
			if len(es) != 1 {
				t.Fatalf("%d events, want the grant only", len(es))
			}
			if g := es[0].GetSessionGrant(); !slices.Equal(g.GetScopes(), tc.reduced) || !slices.Equal(g.GetWritable(), tc.writable) {
				t.Errorf("event has %q, writable %v, want %q, %v", g.GetScopes(), g.GetWritable(), tc.reduced, tc.writable)
			}

			tok, err := s.Exchange(t.Context(), id, digest)
			if err != nil {
				t.Fatal(err)
			}
			got, err := Verify(s.Keys, tok, now)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.GetScopes(), tc.reduced) || len(got.ProtoReflect().GetUnknown()) != 0 {
				t.Errorf("token claims %v, want only the scopes %q", got, tc.reduced)
			}
		})
	}
}

// The principal of a session can write exactly where the record says so.
func TestSessionPrincipal(t *testing.T) {
	scopes := []string{"host:admin", "acme/*:read", "acme/app:admin", "acme/docs:read", "beta/*:write"}
	for name, tc := range map[string]struct {
		write bool
		want  []string
	}{
		"with write":    {true, []string{"acme/*:read", "acme/app:write", "acme/docs:read", "beta/*:write"}},
		"without write": {false, []string{"acme/*:read", "acme/app:read", "acme/docs:read", "beta/*:read"}},
	} {
		s := newPod(sessionStore(t), key(t, 1), clock)
		s.Accounts = fakeAccounts{states: map[string]accountState{sessionSubject: {id: "A1"}}}
		id, _, err := s.Create(t.Context(), sessionSubject, scopes, tc.write, digestOf("secret"))
		if err != nil {
			t.Fatal(err)
		}
		p, account, err := s.Principal(t.Context(), id, digestOf("secret"))
		if err != nil || account != "A1" || p.Subject != sessionSubject || p.TokenID != id || len(p.Groups) != 0 || !slices.Equal(p.Scopes, tc.want) {
			t.Errorf("%s: %+v, account %q, %v, want %q", name, p, account, err, tc.want)
		}
	}
}

// Principal refuses whatever Exchange refuses.
func TestSessionPrincipalRefused(t *testing.T) {
	digest := digestOf("secret")
	for name, tc := range map[string]struct {
		digest []byte
		change func(t *testing.T, st *fake.Store, s *Sessions, id string)
		want   error
	}{
		"wrong digest": {digest: digestOf("other"), want: ErrInvalid},
		"absent": {change: func(t *testing.T, st *fake.Store, _ *Sessions, id string) {
			t.Helper()
			if err := st.Delete(t.Context(), sessionRecordKey(id)); err != nil {
				t.Fatal(err)
			}
		}, want: ErrInvalid},
		"expired": {change: func(_ *testing.T, _ *fake.Store, s *Sessions, _ string) {
			s.Now = func() time.Time { return now.Add(SessionLifetime) }
		}, want: ErrInvalid},
		"revoked": {change: func(t *testing.T, st *fake.Store, _ *Sessions, id string) {
			t.Helper()
			if err := RevokeID(t.Context(), st, id, now); err != nil {
				t.Fatal(err)
			}
		}, want: ErrInvalid},
		"ended": {change: func(t *testing.T, _ *fake.Store, s *Sessions, id string) {
			t.Helper()
			if err := s.End(t.Context(), id, digest); err != nil {
				t.Fatal(err)
			}
		}, want: ErrInvalid},
		"suspended": {change: func(_ *testing.T, _ *fake.Store, s *Sessions, _ string) {
			s.Accounts = fakeAccounts{states: map[string]accountState{sessionSubject: {id: "A1", suspended: true}}}
		}, want: ErrInvalid},
		"no account decision": {change: func(_ *testing.T, _ *fake.Store, s *Sessions, _ string) {
			s.Accounts = fakeAccounts{err: errStore}
		}, want: errStore},
		"marker unreadable": {change: func(_ *testing.T, st *fake.Store, _ *Sessions, _ string) {
			st.Add(fake.Rule{Op: fake.OpGet, Key: endedKeys, Fault: fake.Fail(errStore)})
		}, want: errStore},
	} {
		t.Run(name, func(t *testing.T) {
			st := sessionStore(t)
			s := newPod(st, key(t, 1), clock)
			id := createSession(t, s)
			if tc.change != nil {
				tc.change(t, st, s, id)
			}
			d := digest
			if tc.digest != nil {
				d = tc.digest
			}
			p, account, err := s.Principal(t.Context(), id, d)
			if !errors.Is(err, tc.want) || errors.Is(err, ErrInvalid) != errors.Is(tc.want, ErrInvalid) || !p.Anonymous() || len(p.Scopes) != 0 || account != "" {
				t.Errorf("%+v, %q, %v, want %v", p, account, err, tc.want)
			}
		})
	}
}

// A record with a valid MAC and a reserved subject, which Create never writes,
// gives neither a principal nor a token, and End refuses it before the audit
// log would. Garbage collection can still read its expiry.
func TestSessionForgeActor(t *testing.T) {
	st := sessionStore(t)
	s := newPod(st, key(t, 1), clock)
	id := ulid.New(now)
	sess := browserSession(id)
	sess.Subject, sess.Digest = "forge:web", digestOf("secret")
	record := seal(t, s.IssueKey, sess)
	if _, err := st.Put(t.Context(), sessionRecordKey(id), bytes.NewReader(record), int64(len(record)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	want := authn.RefusedError{Subject: "forge:web", TokenID: id, Reason: "has a reserved subject"}
	refused := func(err error) bool {
		e, ok := errors.AsType[*authn.RefusedError](err)
		return errors.Is(err, ErrInvalid) && ok && *e == want
	}
	if p, _, err := s.Principal(t.Context(), id, digestOf("secret")); !refused(err) || !p.Anonymous() {
		t.Errorf("Principal: %+v, %v, want %v", p, err, &want)
	}
	if tok, err := s.Exchange(t.Context(), id, digestOf("secret")); !refused(err) || tok != "" {
		t.Errorf("Exchange: %q, %v, want %v", tok, err, &want)
	}
	if err := s.End(t.Context(), id, digestOf("secret")); !refused(err) {
		t.Errorf("End: %v, want %v", err, &want)
	}
	if got := matching(t, st, endedKeys); len(got) != 0 {
		t.Errorf("End wrote %q", got)
	}
	if got := matching(t, st, audit.Prefix+"*"); len(got) != 0 {
		t.Errorf("End recorded %q", got)
	}
	if expires, err := SessionExpiry(s.Keys, id, record); err != nil || !expires.Equal(expiresForSession(id)) {
		t.Errorf("SessionExpiry: %v, %v", expires, err)
	}
}

// The record of a session with as many writable scopes as a token can hold
// still fits, so every session that Create accepts can be exchanged.
func TestSessionWritableLongest(t *testing.T) {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	st := sessionStore(t)
	s := newPod(st, key(t, 1), clock)
	digest := digestOf("secret")
	var scopes []string
	for _, org := range letters {
		for _, repo := range letters {
			scopes = append(scopes, string(org)+"/"+string(repo)+":write")
			id, _, err := s.Create(t.Context(), "s", scopes, true, digest)
			if errors.Is(err, ErrInvalid) && len(scopes) > 128 {
				return
			}
			if err != nil {
				t.Fatalf("%d scopes: %v", len(scopes), err)
			}
			if _, err := s.Exchange(t.Context(), id, digest); err != nil {
				t.Fatalf("%d scopes: %v", len(scopes), err)
			}
		}
	}
	t.Fatal("no number of scopes was too long")
}

func TestSessionCreateRefused(t *testing.T) {
	st := fake.New(clock)
	good := digestOf("secret")
	for name, tc := range map[string]struct {
		subject string
		scopes  []string
		digest  []byte
		zeroKey bool
	}{
		"no subject":     {"", nil, good, false},
		"forge actor":    {"forge:web", nil, good, false},
		"no digest":      {sessionSubject, nil, nil, false},
		"short digest":   {sessionSubject, nil, good[1:], false},
		"no action":      {sessionSubject, []string{"acme/app"}, good, false},
		"unknown action": {sessionSubject, []string{"acme/app:reader"}, good, false},
		"check scope":    {sessionSubject, []string{"acme/app:read", "acme/app:check"}, good, false},
		"status scope":   {sessionSubject, []string{"acme/app:read", "acme/app:status"}, good, false},
		"any org":        {sessionSubject, []string{"*/*:read"}, good, false},
		"bad repo":       {sessionSubject, []string{"acme/../x:read"}, good, false},
		"host scope":     {sessionSubject, []string{"host:read"}, good, false},
		"token too long": {strings.Repeat("s", MaxLen), nil, good, false},
		"zero key":       {sessionSubject, nil, good, true},
	} {
		s := newPod(st, key(t, 1), clock)
		if tc.zeroKey {
			s.IssueKey = Key{ID: s.IssueKey.ID}
		}
		if id, _, err := s.Create(t.Context(), tc.subject, tc.scopes, true, tc.digest); !errors.Is(err, ErrInvalid) || id != "" {
			t.Errorf("%s: %q, %v, want ErrInvalid", name, id, err)
		}
	}
	if got := append(matching(t, st, auditKeys), matching(t, st, recordKeys)...); len(got) != 0 {
		t.Errorf("refused sessions wrote %q", got)
	}
}

// Every session that Create accepts can be exchanged until it expires, up to
// the longest subject.
func TestSessionLongest(t *testing.T) {
	st, at := sessionStore(t), now
	s := newPod(st, key(t, 1), func() time.Time { return at })
	digest := digestOf("secret")
	for n := 2800; n < MaxLen; n++ {
		at = now
		id, _, err := s.Create(t.Context(), strings.Repeat("s", n), nil, false, digest)
		if errors.Is(err, ErrInvalid) && n > 2800 {
			return
		}
		if err != nil {
			t.Fatalf("subject of %d bytes: %v", n, err)
		}
		for _, at = range []time.Time{now, now.Add(8*time.Hour - time.Minute)} {
			if _, err := s.Exchange(t.Context(), id, digest); err != nil {
				t.Fatalf("subject of %d bytes at %v: %v", n, at, err)
			}
		}
	}
	t.Fatal("no subject was too long")
}

// A create that isn't confirmed fails and is never sent again.
func TestSessionCreateFaults(t *testing.T) {
	for name, tc := range map[string]struct {
		rule            fake.Rule
		want            error
		events, records int
	}{
		"audit fails":    {fake.Rule{Op: fake.OpPut, Key: auditKeys, Fault: fake.Fail(errStore)}, errStore, 0, 0},
		"write refused":  {fake.Rule{Op: fake.OpPut, Key: recordKeys, Times: 1, Fault: fake.Fail(errStore)}, errStore, 1, 0},
		"write is lost":  {fake.Rule{Op: fake.OpPut, Key: recordKeys, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}, objectstore.ErrUnknownOutcome, 1, 0},
		"reply is lost":  {fake.Rule{Op: fake.OpPut, Key: recordKeys, Times: 1, Fault: fake.DropResponse()}, objectstore.ErrUnknownOutcome, 1, 1},
		"key is taken":   {fake.Rule{Op: fake.OpPut, Key: recordKeys, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)}, objectstore.ErrPreconditionFailed, 1, 0},
		"audit reply ok": {fake.Rule{Op: fake.OpPut, Key: auditKeys, Times: 1, Fault: fake.DropResponse()}, nil, 1, 1},
	} {
		st := sessionStore(t)
		st.Add(tc.rule)
		id, expires, err := newPod(st, key(t, 1), clock).Create(t.Context(), sessionSubject, nil, false, digestOf("secret"))
		if !errors.Is(err, tc.want) || errors.Is(err, ErrInvalid) || (err == nil) != (id != "") || (err == nil) == expires.IsZero() {
			t.Errorf("%s: %q, %v, %v, want %v", name, id, expires, err, tc.want)
		}
		if e, r := len(matching(t, st, auditKeys)), len(matching(t, st, recordKeys)); e != tc.events || r != tc.records {
			t.Errorf("%s: %d events and %d records, want %d and %d", name, e, r, tc.events, tc.records)
		}
	}
}

func TestSessionExchangeRefused(t *testing.T) {
	st, k := sessionStore(t), key(t, 1)
	s := newPod(st, k, clock)
	id, digest := createSession(t, s), digestOf("secret")

	// The record of one session under the key of another.
	copied := ulid.New(now)
	b := object(t, st, sessionRecordKey(id))
	if _, err := st.Put(t.Context(), sessionRecordKey(copied), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	ahead := createSession(t, newPod(st, k, func() time.Time { return now.Add(MaxSkew + time.Second) }))
	within := createSession(t, newPod(st, k, func() time.Time { return now.Add(MaxSkew - time.Second) }))

	for name, tc := range map[string]struct {
		id     string
		digest []byte
	}{
		"wrong digest":   {id, digestOf("other")},
		"no digest":      {id, nil},
		"short digest":   {id, digest[:31]},
		"absent":         {ulid.New(now), digest},
		"no ID":          {"", digest},
		"lowercase ID":   {strings.ToLower(id), digest},
		"path in the ID": {"../" + id[3:], digest},
		"copied record":  {copied, digest},
		"issued ahead":   {ahead, digest},
	} {
		if tok, err := s.Exchange(t.Context(), tc.id, tc.digest); !errors.Is(err, ErrInvalid) || tok != "" {
			t.Errorf("%s: %q, %v, want ErrInvalid", name, tok, err)
		}
	}
	for name, id := range map[string]string{"good": id, "issued within the skew": within} {
		if _, err := s.Exchange(t.Context(), id, digest); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A store that can't answer is an error of its own, never a token and never
// an invalid session.
func TestSessionExchangeStoreFails(t *testing.T) {
	for _, pattern := range []string{recordKeys, RevocationsKey, endedKeys} {
		for name, fault := range map[string]fake.Fault{"fails": fake.Fail(errStore), "reply is lost": fake.DropResponse()} {
			st := sessionStore(t)
			s := newPod(st, key(t, 1), clock)
			id := createSession(t, s)
			if pattern == endedKeys {
				// A lost reply needs an object to reply with.
				if err := s.End(t.Context(), id, digestOf("secret")); err != nil {
					t.Fatal(err)
				}
			}
			st.Add(fake.Rule{Op: fake.OpGet, Key: pattern, Fault: fault})
			if tok, err := s.Exchange(t.Context(), id, digestOf("secret")); err == nil || errors.Is(err, ErrInvalid) || tok != "" {
				t.Errorf("%s %s: %q, %v, want an error that isn't ErrInvalid", pattern, name, tok, err)
			}
		}
	}

	// A missing revocations object must not read as a missing session.
	s := newPod(fake.New(clock), key(t, 1), clock)
	id := createSession(t, s)
	if tok, err := s.Exchange(t.Context(), id, digestOf("secret")); !errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, ErrInvalid) || tok != "" {
		t.Errorf("no revocations: %q, %v, want ErrNotFound", tok, err)
	}
}

func TestSessionKeyRotation(t *testing.T) {
	st, old, next := sessionStore(t), key(t, 1), key(t, 2)
	id := createSession(t, newPod(st, old, clock))
	s := newPod(st, next, clock)
	s.Keys = Keys{old.ID: old, next.ID: next}
	tok, err := s.Exchange(t.Context(), id, digestOf("secret"))
	if err != nil {
		t.Fatalf("with both keys: %v", err)
	}
	if _, err := Verify(Keys{next.ID: next}, tok, now); err != nil {
		t.Errorf("the token isn't signed with the issuing key: %v", err)
	}
	s.Keys = Keys{next.ID: next}
	if _, err := s.Exchange(t.Context(), id, digestOf("secret")); !errors.Is(err, ErrInvalid) {
		t.Errorf("without the old key: %v, want ErrInvalid", err)
	}
}

// An ordinary revocation reaches the sessions of a pod with a primed cache
// once its copy is MaxStale old.
func TestSessionRevoked(t *testing.T) {
	for name, revoke := range map[string]func(*fake.Store, string) error{
		"by ID": func(st *fake.Store, id string) error { return RevokeID(t.Context(), st, id, now) },
		"by subject": func(st *fake.Store, _ string) error {
			return RevokeSubject(t.Context(), st, sessionSubject, now.Add(MaxSkew), now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, at := sessionStore(t), now
			s := newPod(st, key(t, 1), func() time.Time { return at })
			id, digest := createSession(t, s), digestOf("secret")
			tok, err := s.Exchange(t.Context(), id, digest)
			if err != nil {
				t.Fatal(err)
			}
			if err := revoke(st, id); err != nil {
				t.Fatal(err)
			}
			at = now.Add(MaxStale - time.Millisecond)
			if _, err := s.Exchange(t.Context(), id, digest); err != nil {
				t.Errorf("within MaxStale: %v", err)
			}
			at = now.Add(MaxStale)
			if _, err := s.Exchange(t.Context(), id, digest); !errors.Is(err, ErrInvalid) {
				t.Errorf("after MaxStale: %v, want ErrInvalid", err)
			}

			// The token keeps the session's ID and issue time, so the revocation
			// covers tokens issued before it too.
			got, err := Verify(s.Keys, tok, at)
			if err != nil {
				t.Fatal(err)
			}
			if revoked, err := s.Revocations.Revoked(t.Context(), got); !revoked || err != nil {
				t.Errorf("earlier token: %v, %v, want revoked", revoked, err)
			}
		})
	}
}

// The account check decides about an exchange by the start of the session, and
// never stops a logout.
func TestSessionAccount(t *testing.T) {
	for name, tc := range accountCases() {
		t.Run(name, func(t *testing.T) {
			st, at := sessionStore(t), now
			s := newPod(st, key(t, 1), func() time.Time { return at })
			id, digest := createSession(t, s), digestOf("secret")
			s.Accounts = tc.accounts
			at = now.Add(time.Hour)
			tok, err := s.Exchange(t.Context(), id, digest)
			switch {
			case tc.err != nil:
				if !errors.Is(err, tc.err) || errors.Is(err, ErrInvalid) || tok != "" {
					t.Errorf("exchange: %q, %v, want %v", tok, err, tc.err)
				}
			case tc.refused:
				if !errors.Is(err, ErrInvalid) || tok != "" {
					t.Errorf("exchange: %q, %v, want ErrInvalid", tok, err)
				}
			case err != nil || tok == "":
				t.Errorf("exchange: %q, %v, want a token", tok, err)
			}

			if err := s.End(t.Context(), id, digest); err != nil {
				t.Errorf("logout: %v", err)
			}
			if got := matching(t, st, endedKeys); len(got) != 1 {
				t.Errorf("markers %q, want one", got)
			}
		})
	}
}

// A revoked session is refused before the account check, so the forge doesn't
// get a 503 for it when the check fails.
func TestSessionRevokedBeforeAccount(t *testing.T) {
	st := sessionStore(t)
	s := newPod(st, key(t, 1), clock)
	s.Accounts = fakeAccounts{err: errStore}
	id := createSession(t, s)
	if err := RevokeID(t.Context(), st, id, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exchange(t.Context(), id, digestOf("secret")); !errors.Is(err, ErrInvalid) {
		t.Errorf("got %v, want ErrInvalid", err)
	}
}

// Logout on one pod ends the session on another at once, although that pod
// has just used it.
func TestSessionEnd(t *testing.T) {
	st, k := sessionStore(t), key(t, 1)
	a, b := newPod(st, k, clock), newPod(st, k, clock)
	id, other, digest := createSession(t, a), createSession(t, a), digestOf("secret")
	record := object(t, st, sessionRecordKey(id))
	tok, err := b.Exchange(t.Context(), id, digest)
	if err != nil {
		t.Fatal(err)
	}

	// Logout never touches the revocations, not even to create them.
	if err := st.Delete(t.Context(), RevocationsKey); err != nil {
		t.Fatal(err)
	}
	if err := a.End(t.Context(), id, digestOf("other")); !errors.Is(err, ErrInvalid) {
		t.Errorf("wrong digest: %v, want ErrInvalid", err)
	}
	if got := matching(t, st, endedKeys); len(got) != 0 {
		t.Fatalf("a wrong digest wrote %q", got)
	}
	for _, s := range []*Sessions{a, b, a} {
		if err := s.End(t.Context(), id, digest); err != nil {
			t.Fatal(err)
		}
	}
	if tok, err := b.Exchange(t.Context(), id, digest); !errors.Is(err, ErrInvalid) || tok != "" {
		t.Errorf("exchange after logout: %q, %v, want ErrInvalid", tok, err)
	}
	if _, err := b.Exchange(t.Context(), other, digest); err != nil {
		t.Errorf("the subject's other session: %v", err)
	}
	if _, err := Verify(b.Keys, tok, now); err != nil {
		t.Errorf("a token issued before logout: %v", err)
	}

	if got := matching(t, st, endedKeys); !slices.Equal(got, []string{sessionEndedKey(id)}) || len(object(t, st, got[0])) != 0 {
		t.Errorf("markers %q, want one empty marker", got)
	}
	if !bytes.Equal(object(t, st, sessionRecordKey(id)), record) {
		t.Error("logout changed the record")
	}
	if got := matching(t, st, RevocationsKey); len(got) != 0 {
		t.Error("logout created the revocations")
	}
	var ends int
	for _, e := range sessionEvents(t, st) {
		r := e.GetSessionEndRequested()
		if r == nil {
			continue
		}
		ends++
		if e.GetActor() != sessionSubject || r.GetSessionId() != id || r.GetSubject() != sessionSubject {
			t.Errorf("event %v, want the end of %s", e, id)
		}
	}
	if ends != 1 {
		t.Errorf("%d end events, want 1, because later calls found the marker", ends)
	}
}

func TestSessionEndSkew(t *testing.T) {
	st, k := sessionStore(t), key(t, 1)
	at := now
	fast := newPod(st, k, func() time.Time { return at })
	id := createSession(t, fast)
	at = now.Add(SessionLifetime)
	slow := newPod(st, k, func() time.Time { return at.Add(-MaxSkew) })
	if _, err := slow.Exchange(t.Context(), id, digestOf("secret")); err != nil {
		t.Fatal(err)
	}
	if err := fast.End(t.Context(), id, digestOf("secret")); err != nil {
		t.Fatal(err)
	}
	if _, err := slow.Exchange(t.Context(), id, digestOf("secret")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("exchange after logout: %v", err)
	}
}

// Ending a session that is absent or expired succeeds and writes nothing. An
// expired one succeeds even after its token key was retired.
func TestSessionEndNothing(t *testing.T) {
	st, at := sessionStore(t), now
	clk := func() time.Time { return at }
	id := createSession(t, newPod(st, key(t, 1), clk))
	before := matching(t, st, "*/*")
	s := newPod(st, key(t, 2), clk)
	if err := s.End(t.Context(), ulid.New(now), digestOf("secret")); err != nil {
		t.Errorf("absent: %v", err)
	}
	if err := s.End(t.Context(), id, digestOf("secret")); !errors.Is(err, ErrInvalid) {
		t.Errorf("live with an unknown key: %v, want ErrInvalid", err)
	}
	for _, bad := range []string{"", strings.ToLower(id), id + "0"} {
		if err := s.End(t.Context(), bad, digestOf("secret")); !errors.Is(err, ErrInvalid) {
			t.Errorf("ID %q: %v, want ErrInvalid", bad, err)
		}
	}
	if err := s.End(t.Context(), id, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no digest: %v, want ErrInvalid", err)
	}
	at = now.Add(SessionLifetime + 2*MaxSkew)
	if err := s.End(t.Context(), id, digestOf("secret")); err != nil {
		t.Errorf("expired: %v", err)
	}
	if got := matching(t, st, "*/*"); !slices.Equal(got, before) || len(matching(t, st, endedKeys)) != 0 {
		t.Errorf("objects %q, want %q and no marker", got, before)
	}
}

// End succeeds only when the marker is confirmed, and a failure leaves the
// session usable or ended, never reported as ended when it isn't.
func TestSessionEndFaults(t *testing.T) {
	signingtest.Signer()
	for name, tc := range map[string]struct {
		rules  []fake.Rule
		want   error
		events int
		marker bool
	}{
		"reply is lost": {[]fake.Rule{{Op: fake.OpPut, Key: endedKeys, Times: 1, Fault: fake.DropResponse()}}, nil, 1, true},
		"write is lost": {[]fake.Rule{{Op: fake.OpPut, Key: endedKeys, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}}, nil, 1, true},
		"stray 412":     {[]fake.Rule{{Op: fake.OpPut, Key: endedKeys, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)}}, nil, 1, true},
		"read-back fails once": {[]fake.Rule{
			{Op: fake.OpPut, Key: endedKeys, Times: 1, Fault: fake.DropResponse()},
			{Op: fake.OpGet, Key: endedKeys, Skip: 1, Times: 1, Fault: fake.Fail(errStore)},
		}, nil, 1, true},
		"read-back always fails": {[]fake.Rule{
			{Op: fake.OpPut, Key: endedKeys, Times: 1, Fault: fake.DropResponse()},
			{Op: fake.OpGet, Key: endedKeys, Skip: 1, Fault: fake.Fail(errStore)},
		}, createonly.ErrUnknownOutcome, 1, true},
		"write never lands": {[]fake.Rule{{Op: fake.OpPut, Key: endedKeys, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}}, createonly.ErrUnknownOutcome, 1, false},
		"write refused":     {[]fake.Rule{{Op: fake.OpPut, Key: endedKeys, Fault: fake.Fail(errStore)}}, errStore, 1, false},
		"audit fails":       {[]fake.Rule{{Op: fake.OpPut, Key: auditKeys, Skip: 1, Fault: fake.Fail(errStore)}}, errStore, 0, false},
		"record unreadable": {[]fake.Rule{{Op: fake.OpGet, Key: recordKeys, Times: 1, Fault: fake.Fail(errStore)}}, errStore, 0, false},
		"marker unreadable": {[]fake.Rule{{Op: fake.OpGet, Key: endedKeys, Times: 1, Fault: fake.Fail(errStore)}}, errStore, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			// The bubble's clock skips the waits between tries.
			synctest.Test(t, func(t *testing.T) {
				st := sessionStore(t)
				for _, r := range tc.rules {
					st.Add(r)
				}
				s := newPod(st, key(t, 1), clock)
				id := createSession(t, s)
				if err := s.End(t.Context(), id, digestOf("secret")); !errors.Is(err, tc.want) || errors.Is(err, ErrInvalid) {
					t.Errorf("End: %v, want %v", err, tc.want)
				}
				if got := len(matching(t, st, auditKeys)) - 1; got != tc.events {
					t.Errorf("%d end events, want %d", got, tc.events)
				}
				if got := len(matching(t, st, endedKeys)) == 1; got != tc.marker {
					t.Errorf("marker %v, want %v", got, tc.marker)
				}
				if len(matching(t, st, recordKeys)) != 1 {
					t.Error("the record is gone")
				}
				_, err := s.Exchange(t.Context(), id, digestOf("secret"))
				if tc.marker && err == nil || !tc.marker && err != nil {
					t.Errorf("exchange: %v with marker %v", err, tc.marker)
				}
			})
		})
	}
}

// Logouts race on two pods, while both exchange the session. Every logout
// succeeds with one marker, and no exchange that starts after one succeeds.
func TestSessionEndRace(t *testing.T) {
	st, k := sessionStore(t), key(t, 1)
	pods := []*Sessions{newPod(st, k, clock), newPod(st, k, clock)}
	id, digest := createSession(t, pods[0]), digestOf("secret")
	st.Add(fake.Rule{Op: fake.OpPut, Key: endedKeys, Times: 2, Fault: fake.DropResponse()})

	const logouts = 8
	var ended atomic.Bool
	var wg sync.WaitGroup
	for i := range logouts {
		wg.Go(func() {
			if err := pods[i%2].End(t.Context(), id, digest); err != nil {
				t.Errorf("End: %v", err)
			}
			ended.Store(true)
		})
		wg.Go(func() {
			for range 50 {
				after := ended.Load()
				_, err := pods[i%2].Exchange(t.Context(), id, digest)
				if err != nil && !errors.Is(err, ErrInvalid) || after && err == nil {
					t.Errorf("exchange, after a logout %v: %v", after, err)
				}
			}
		})
	}
	wg.Wait()
	for i, s := range pods {
		if _, err := s.Exchange(t.Context(), id, digest); !errors.Is(err, ErrInvalid) {
			t.Errorf("pod %d after the logouts: %v, want ErrInvalid", i, err)
		}
	}
	if got := matching(t, st, endedKeys); len(got) != 1 {
		t.Errorf("markers %q, want one", got)
	}
	if n := len(matching(t, st, auditKeys)) - 1; n < 1 || n > logouts {
		t.Errorf("%d end events, want 1 to %d", n, logouts)
	}
}

// Concurrent creates get sessions of their own.
func TestSessionCreateRace(t *testing.T) {
	st := sessionStore(t)
	s := newPod(st, key(t, 1), clock)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			digest := digestOf(fmt.Sprint(i))
			id, _, err := s.Create(t.Context(), sessionSubject, nil, false, digest)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := s.Exchange(t.Context(), id, digest); err != nil {
				t.Error(err)
			}
			if _, err := s.Exchange(t.Context(), id, digestOf(fmt.Sprint(i+1))); !errors.Is(err, ErrInvalid) {
				t.Errorf("another session's secret: %v, want ErrInvalid", err)
			}
		})
	}
	wg.Wait()
	if r, e := len(matching(t, st, recordKeys)), len(matching(t, st, auditKeys)); r != 8 || e != 8 {
		t.Errorf("%d records and %d events, want 8 of each", r, e)
	}
}

// hangsUp cancels the request when the audit event is written, as a client
// that gives up before the marker does.
type hangsUp struct {
	*fake.Store
	cancel context.CancelFunc
}

func (h hangsUp) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if strings.HasPrefix(key, audit.Prefix) {
		h.cancel()
	}
	return h.Store.Put(ctx, key, body, size, cond)
}

func TestSessionEndClientGone(t *testing.T) {
	st, k := sessionStore(t), key(t, 1)
	id := createSession(t, newPod(st, k, clock))
	ctx, cancel := context.WithCancel(t.Context())
	s := newPod(hangsUp{st, cancel}, k, clock)
	if err := s.End(ctx, id, digestOf("secret")); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the client didn't hang up")
	}
	if got := matching(t, st, endedKeys); len(got) != 1 {
		t.Errorf("markers %q, want one", got)
	}
}

func browserSession(id string) *margitv1.BrowserSession {
	return &margitv1.BrowserSession{
		SchemaVersion: SessionSchemaVersion, Id: id, Digest: digestOf("secret"), Subject: sessionSubject,
		Scopes: []string{"acme/app:read", "beta/*:read"}, ExpiresAt: timestamppb.New(expiresForSession(id)),
	}
}

func seal(t *testing.T, k Key, sess *margitv1.BrowserSession) []byte {
	t.Helper()
	b, err := sealSession(k, sess)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSessionExpiry(t *testing.T) {
	k, other, id := key(t, 1), key(t, 2), ulid.New(now)
	keys := Keys{k.ID: k}
	good := seal(t, k, browserSession(id))
	want := now.Truncate(time.Millisecond).Add(8 * time.Hour)
	if got, err := SessionExpiry(keys, id, good); err != nil || !got.Equal(want) {
		t.Fatalf("got %v, %v, want %v", got, err, want)
	}

	with := func(f func(*margitv1.BrowserSession)) []byte {
		sess := browserSession(id)
		f(sess)
		return seal(t, k, sess)
	}
	for _, writable := range [][]uint32{{0}, {1}, {0, 1}} {
		record := with(func(s *margitv1.BrowserSession) { s.Writable = writable })
		if _, err := SessionExpiry(keys, id, record); err != nil {
			t.Errorf("writable %v: %v", writable, err)
		}
	}
	enveloped := func(f func(*margitv1.SignedToken)) []byte {
		var signed margitv1.SignedToken
		if err := proto.Unmarshal(good, &signed); err != nil {
			t.Fatal(err)
		}
		f(&signed)
		b, err := proto.Marshal(&signed)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, record := range map[string][]byte{
		"empty":          nil,
		"not a protobuf": {0xff},
		"cut short":      good[:len(good)-1],
		"unknown key":    seal(t, other, browserSession(id)),
		"flipped MAC":    enveloped(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }),
		"algorithm":      enveloped(func(s *margitv1.SignedToken) { s.GetMac().Algorithm = "HMAC-SHA-256" }),
		"access token MAC": enveloped(func(s *margitv1.SignedToken) {
			s.GetMac().Value = k.mac(s.GetToken())
		}),
		"login state MAC": enveloped(func(s *margitv1.SignedToken) {
			s.GetMac().Value = k.macWith(loginPrefix, s.GetToken())
		}),
		"body not a protobuf": enveloped(func(s *margitv1.SignedToken) {
			s.Token = []byte{0xff}
			s.GetMac().Value = k.macWith(sessionPrefix, s.GetToken())
		}),
		"schema version":           with(func(s *margitv1.BrowserSession) { s.SchemaVersion = 2 }),
		"another ID":               seal(t, k, browserSession(ulid.New(now))),
		"no subject":               with(func(s *margitv1.BrowserSession) { s.Subject = "" }),
		"short digest":             with(func(s *margitv1.BrowserSession) { s.Digest = s.GetDigest()[1:] }),
		"no expiry":                with(func(s *margitv1.BrowserSession) { s.ExpiresAt = nil }),
		"long lifetime":            with(func(s *margitv1.BrowserSession) { s.ExpiresAt = timestamppb.New(want.Add(time.Millisecond)) }),
		"short lifetime":           with(func(s *margitv1.BrowserSession) { s.ExpiresAt = timestamppb.New(want.Add(-time.Millisecond)) }),
		"write scope":              with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"acme/app:write"} }),
		"check scope":              with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"acme/app:check"} }),
		"status scope":             with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"acme/app:status"} }),
		"host:admin":               with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"host:admin"} }),
		"bad scope":                with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"acme"} }),
		"repeated scope":           with(func(s *margitv1.BrowserSession) { s.Scopes = []string{"acme/app:read", "acme/app:read"} }),
		"writable past the scopes": with(func(s *margitv1.BrowserSession) { s.Writable = []uint32{2} }),
		"largest writable":         with(func(s *margitv1.BrowserSession) { s.Writable = []uint32{0, math.MaxUint32} }),
		"repeated writable":        with(func(s *margitv1.BrowserSession) { s.Writable = []uint32{1, 1} }),
		"unordered writable":       with(func(s *margitv1.BrowserSession) { s.Writable = []uint32{1, 0} }),
		"writable without scopes":  with(func(s *margitv1.BrowserSession) { s.Scopes, s.Writable = nil, []uint32{0} }),
		"too large":                with(func(s *margitv1.BrowserSession) { s.Subject = strings.Repeat("s", maxSession) }),
	} {
		if got, err := SessionExpiry(keys, id, record); !errors.Is(err, ErrInvalid) || !got.IsZero() {
			t.Errorf("%s: %v, %v, want ErrInvalid", name, got, err)
		}
	}

	zero := Key{ID: k.ID}
	if _, err := SessionExpiry(Keys{k.ID: zero}, id, seal(t, zero, browserSession(id))); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
	lower := strings.ToLower(id)
	sess := browserSession(id)
	sess.Id = lower
	if _, err := SessionExpiry(keys, lower, seal(t, k, sess)); !errors.Is(err, ErrInvalid) {
		t.Errorf("lowercase ID: %v, want ErrInvalid", err)
	}

	// The MAC domains differ, so a record is no access token either.
	if _, err := Verify(keys, Prefix+encoding.EncodeToString(good), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("a record as an access token: %v, want ErrInvalid", err)
	}
}

// FuzzSessionExpiry opens each input as a record, and as the body of a record
// with a valid MAC, which no input could reach otherwise.
func FuzzSessionExpiry(f *testing.F) {
	k, err := NewKey(bytes.Repeat([]byte{1}, 48))
	if err != nil {
		f.Fatal(err)
	}
	const id = "01JF0000000000000000000001"
	sess := browserSession(id)
	sess.Writable = []uint32{0, 1}
	record, err := sealSession(k, sess)
	if err != nil {
		f.Fatal(err)
	}
	body, err := proto.Marshal(sess)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(record)
	f.Add(body)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		wrapped, err := proto.Marshal(&margitv1.SignedToken{
			Token: b, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(sessionPrefix, b)},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range [][]byte{b, wrapped} {
			expires, err := SessionExpiry(Keys{k.ID: k}, id, record)
			if err == nil && !expires.Equal(expiresForSession(id)) {
				t.Fatalf("expires %v, want %v", expires, expiresForSession(id))
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("%v, want ErrInvalid", err)
			}
		}
	})
}
