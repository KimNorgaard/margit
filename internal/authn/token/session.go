package token

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// SessionLifetime is how long a browser session lasts. Nothing extends it.
	SessionLifetime = 8 * time.Hour
	// SessionTokenLifetime caps how long an access token of a browser session
	// is valid.
	SessionTokenLifetime = 5 * time.Minute
	// SessionSchemaVersion is the only BrowserSession schema version.
	SessionSchemaVersion = 1

	sessionPrefix = "margit.v1.BrowserSession\x00"

	// maxSession caps a session record. Create refuses a session whose access
	// tokens are over MaxLen in base64, so a record always fits.
	maxSession = MaxLen

	// sessionTimeout bounds one call to Sessions.
	sessionTimeout = 30 * time.Second
)

// Sessions creates browser sessions, exchanges them for access tokens and
// ends them. See docs/adr/0075-browser-sessions.md. Its methods fail with
// ErrInvalid when the session or an argument is refused, and with another
// error when the store, the audit log or the account check fails.
type Sessions struct {
	Store       getPutter
	Keys        Keys
	IssueKey    Key
	Revocations *RevocationCache

	// Accounts checks human sessions in Exchange and Principal, after Revocations. Nil turns
	// the check off. End never uses it, so a suspended person can log out.
	Accounts AccountChecker

	Audit *audit.Writer
	Now   func() time.Time
}

// Create records and stores a new session of subject, and returns its ID and
// expiry. It reduces scopes to read. With write, the session also records which
// of them had write or admin. digest is the SHA-256 of the session secret.
func (s *Sessions) Create(ctx context.Context, subject string, scopes []string, write bool, digest []byte) (id string, expires time.Time, err error) {
	if subject == "" || len(digest) != sha256.Size {
		return "", time.Time{}, fmt.Errorf("%w: session subject or digest", ErrInvalid)
	}
	scopes, writable, err := reduceScopes(scopes)
	if err != nil {
		return "", time.Time{}, err
	}
	if !write {
		writable = nil
	}
	id = ulid.New(s.Now())
	expires = expiresForSession(id)
	sess := &margitv1.BrowserSession{
		SchemaVersion: SessionSchemaVersion,
		Id:            id,
		Digest:        digest,
		Subject:       subject,
		Scopes:        scopes,
		ExpiresAt:     timestamppb.New(expires),
		Writable:      writable,
	}

	// Every exchange would fail for a session whose tokens are too long. The
	// session's own expiry gives its longest token.
	if _, err := signToken(s.IssueKey, sessionToken(sess, expires)); err != nil {
		return "", time.Time{}, err
	}
	record, err := sealSession(s.IssueKey, sess)
	if err != nil {
		return "", time.Time{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()
	err = s.Audit.Write(ctx, &margitv1.AuditEvent{
		Actor: subject, RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_SessionGrant{SessionGrant: &margitv1.SessionGrant{
			SessionId: id, Subject: subject, Scopes: scopes, Expires: timestamppb.New(expires), Writable: writable,
		}},
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("record session: %w", err)
	}

	// An unknown outcome fails the login. The next one gets a new ID and secret,
	// so nobody holds the secret of a record that landed anyway.
	if _, err := s.Store.Put(ctx, sessionRecordKey(id), bytes.NewReader(record), int64(len(record)), objectstore.CreateOnly()); err != nil {
		return "", time.Time{}, fmt.Errorf("token: create session: %w", err)
	}
	return id, expires, nil
}

// Exchange returns a short-lived access token for the session id, whose
// secret has the SHA-256 digest. The token keeps the session's ID, so its
// issue time is the session's and a revocation of either covers both.
func (s *Sessions) Exchange(ctx context.Context, id string, digest []byte) (string, error) {
	_, t, _, err := s.check(ctx, id, digest)
	if err != nil {
		return "", err
	}
	return signToken(s.IssueKey, t)
}

// Principal makes every check of Exchange and returns the principal of the
// session id, with the session's ID as its token ID and write in place of read
// on the scopes that the session records as writable. accountID is as in
// Authenticator.Authenticate. The principal is for a decision inside storage,
// so never issue a token from it. See docs/adr/0090-browser-review-actions.md.
func (s *Sessions) Principal(ctx context.Context, id string, digest []byte) (p authn.Principal, accountID string, err error) {
	sess, _, accountID, err := s.check(ctx, id, digest)
	if err != nil {
		return authn.Principal{}, "", err
	}
	scopes := slices.Clone(sess.GetScopes())
	for _, pos := range sess.GetWritable() {
		scopes[pos] = strings.TrimSuffix(scopes[pos], ":read") + ":write"
	}
	return authn.Principal{Subject: sess.GetSubject(), Scopes: scopes, TokenID: id}, accountID, nil
}

// check makes every check of a live session. It returns the session, the claims
// of an access token for it, and the account that the account check accepted.
func (s *Sessions) check(ctx context.Context, id string, digest []byte) (sess *margitv1.BrowserSession, t *margitv1.AccessToken, accountID string, err error) {
	ctx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()
	sess, err = s.load(ctx, id, digest)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil, nil, "", fmt.Errorf("%w: no such session", ErrInvalid)
	}
	if err != nil {
		return nil, nil, "", err
	}

	now, expires := s.Now(), sess.GetExpiresAt().AsTime()
	// Whole seconds never encode longer than the expiry that Create checked.
	if e := now.Add(SessionTokenLifetime).Truncate(time.Second); e.Before(expires) {
		expires = e
	}
	t = sessionToken(sess, expires)
	switch {
	case !now.Before(sess.GetExpiresAt().AsTime()):
		return nil, nil, "", fmt.Errorf("%w: %w", ErrInvalid, refusedToken(t, "belongs to an expired session"))
	case ulid.Time(id).After(now.Add(MaxSkew)):
		return nil, nil, "", fmt.Errorf("%w: %w", ErrInvalid, refusedToken(t, "belongs to a session from the future"))
	}
	revoked, err := s.Revocations.Revoked(ctx, t)
	if err != nil {
		return nil, nil, "", err
	}
	if revoked {
		return nil, nil, "", fmt.Errorf("%w: %w", ErrInvalid, refusedToken(t, "is revoked"))
	}
	accountID, accepted, err := accountAccepts(ctx, s.Accounts, t)
	if err != nil {
		return nil, nil, "", err
	}
	if !accepted {
		return nil, nil, "", fmt.Errorf("%w: %w", ErrInvalid, refusedToken(t, "is refused by its account"))
	}

	// The marker is read last and never cached, so an exchange that starts
	// after a confirmed logout fails on every pod.
	ended, err := s.ended(ctx, id)
	if err != nil {
		return nil, nil, "", err
	}
	if ended {
		return nil, nil, "", fmt.Errorf("%w: %w", ErrInvalid, refusedToken(t, "belongs to an ended session"))
	}
	return sess, t, accountID, nil
}

// End ends the session id, whose secret has the SHA-256 digest. It succeeds
// for a session that is absent, expired or already ended. An error means the
// session may still be live, and the caller can try again.
func (s *Sessions) End(ctx context.Context, id string, digest []byte) error {
	// The ID holds the issue time and the lifetime is fixed, so this also covers
	// a record whose token key was retired after the session expired.
	// Even if this pod considers the session expired, a slower pod may
	// still exchange it. Allow for clocks on either side of the store.
	if ulid.Valid(id) && !s.Now().Before(expiresForSession(id).Add(2*MaxSkew)) {
		return nil
	}

	// A client that disconnects must not stop the logout it asked for.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionTimeout)
	defer cancel()
	sess, err := s.load(ctx, id, digest)
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	ended, err := s.ended(ctx, id)
	if err != nil || ended {
		return err
	}
	err = s.Audit.Write(ctx, &margitv1.AuditEvent{
		Actor: sess.GetSubject(), RequestId: requestid.FromContext(ctx),
		Body: &margitv1.AuditEvent_SessionEndRequested{SessionEndRequested: &margitv1.SessionEndRequested{
			SessionId: id, Subject: sess.GetSubject(),
		}},
	})
	if err != nil {
		return fmt.Errorf("record session end: %w", err)
	}

	// Every marker is the same empty object, so any marker found on read-back
	// counts, and sending the write again is safe.
	err = createonly.Put(ctx, s.Store, sessionEndedKey(id), nil, func([]byte) (bool, error) { return true, nil })
	if err != nil {
		return fmt.Errorf("token: end session: %w", err)
	}
	return nil
}

// SessionExpiry checks all of a session record from the key of session id
// except its expiry against a clock, and returns the expiry. Every failure
// wraps ErrInvalid.
func SessionExpiry(keys Keys, id string, record []byte) (time.Time, error) {
	sess, err := openSession(keys, id, record)
	if err != nil {
		return time.Time{}, err
	}
	return sess.GetExpiresAt().AsTime(), nil
}

// load reads and checks the record of session id, compares its digest and
// refuses a reserved subject. It doesn't check the expiry. A missing record
// fails with objectstore.ErrNotFound.
func (s *Sessions) load(ctx context.Context, id string, digest []byte) (*margitv1.BrowserSession, error) {
	if !ulid.Valid(id) || len(digest) != sha256.Size {
		return nil, fmt.Errorf("%w: session ID or digest", ErrInvalid)
	}
	o, err := s.Store.Get(ctx, sessionRecordKey(id), "")
	if err != nil {
		return nil, fmt.Errorf("token: read session: %w", err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, maxSession+1))
	if err != nil {
		return nil, fmt.Errorf("token: read session: %w", err)
	}
	sess, err := openSession(s.Keys, id, b)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(sess.GetDigest(), digest) {
		return nil, fmt.Errorf("%w: session digest", ErrInvalid)
	}

	// openSession accepts such a record, so garbage collection can still read its
	// expiry and delete it.
	if authn.IsForgeActor(sess.GetSubject()) {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, &authn.RefusedError{Subject: sess.GetSubject(), TokenID: id, Reason: "has a reserved subject"})
	}
	return sess, nil
}

// ended reports whether session id has an end marker. Only a definite "not
// found" means it has none.
func (s *Sessions) ended(ctx context.Context, id string) (bool, error) {
	o, err := s.Store.Get(ctx, sessionEndedKey(id), "")
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("token: read session end: %w", err)
	}
	_ = o.Body.Close()
	return true, nil
}

func sessionRecordKey(id string) string { return "sessions/" + id + "/record" }

func sessionEndedKey(id string) string { return "sessions/" + id + "/ended" }

func expiresForSession(id string) time.Time { return ulid.Time(id).Add(SessionLifetime).UTC() }

// sessionToken returns the claims of an access token for sess.
func sessionToken(sess *margitv1.BrowserSession, expires time.Time) *margitv1.AccessToken {
	return &margitv1.AccessToken{
		SchemaVersion: SchemaVersion,
		Id:            sess.GetId(),
		Subject:       sess.GetSubject(),
		Scopes:        sess.GetScopes(),
		ExpiresAt:     timestamppb.New(expires),
	}
}

// sealSession returns the record of sess, with its MAC by k.
func sealSession(k Key, sess *margitv1.BrowserSession) ([]byte, error) {
	body, err := proto.Marshal(sess)
	if err != nil {
		return nil, fmt.Errorf("token: encode session: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedToken{
		Token: body,
		Mac:   &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(sessionPrefix, body)},
	})
	if err != nil {
		return nil, fmt.Errorf("token: encode session: %w", err)
	}
	return b, nil
}

// openSession checks a record from sealSession with one of keys, and that it
// is the record of session id. It doesn't check the expiry against a clock.
// Every failure wraps ErrInvalid.
func openSession(keys Keys, id string, record []byte) (*margitv1.BrowserSession, error) {
	if len(record) > maxSession {
		return nil, fmt.Errorf("%w: session record over %d bytes", ErrInvalid, maxSession)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(record, &signed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	mac := signed.GetMac()
	k, ok := keys[mac.GetKeyId()]
	switch {
	case mac.GetAlgorithm() != Algorithm:
		return nil, fmt.Errorf("%w: algorithm %q", ErrInvalid, mac.GetAlgorithm())
	case !ok || !k.valid():
		return nil, fmt.Errorf("%w: unknown key ID", ErrInvalid)
	case !hmac.Equal(k.macWith(sessionPrefix, signed.GetToken()), mac.GetValue()):
		return nil, fmt.Errorf("%w: MAC", ErrInvalid)
	}

	sess := &margitv1.BrowserSession{}
	if err := proto.Unmarshal(signed.GetToken(), sess); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	scopes, _, err := reduceScopes(sess.GetScopes())
	switch {
	case sess.GetSchemaVersion() != SessionSchemaVersion:
		return nil, fmt.Errorf("%w: session schema version %d", ErrInvalid, sess.GetSchemaVersion())
	case !ulid.Valid(sess.GetId()) || sess.GetId() != id:
		return nil, fmt.Errorf("%w: the record is of another session", ErrInvalid)
	case sess.GetSubject() == "" || len(sess.GetDigest()) != sha256.Size:
		return nil, fmt.Errorf("%w: session subject or digest", ErrInvalid)
	case !sess.GetExpiresAt().AsTime().Equal(expiresForSession(id)):
		return nil, fmt.Errorf("%w: session lifetime isn't %v", ErrInvalid, SessionLifetime)
	case err != nil:
		return nil, err
	case !slices.Equal(scopes, sess.GetScopes()):
		return nil, fmt.Errorf("%w: session scopes aren't reduced to read", ErrInvalid)
	}
	if err := checkWritable(sess.GetWritable(), len(scopes)); err != nil {
		return nil, err
	}
	return sess, nil
}

// checkWritable refuses writable unless it holds strictly ascending positions
// in a list of n scopes.
func checkWritable(writable []uint32, n int) error {
	for i, pos := range writable {
		if int64(pos) >= int64(n) || i > 0 && pos <= writable[i-1] {
			return fmt.Errorf("%w: writable positions %v of %d session scopes", ErrInvalid, writable, n)
		}
	}
	return nil
}

// reduceScopes maps every repository scope to read on the same target, sorts
// and deduplicates the result, and drops host:admin. writable holds the
// ascending positions in the result whose exact target had write or admin. It
// refuses a scope that isn't valid under Spec 9, section 8.2.
func reduceScopes(scopes []string) (reduced []string, writable []uint32, err error) {
	out := make([]string, 0, len(scopes))
	canWrite := map[string]bool{}
	for _, s := range scopes {
		if s == "host:admin" {
			continue
		}
		target, action, _ := strings.Cut(s, ":")
		org, repo, _ := strings.Cut(target, "/")
		if action != "read" && action != "write" && action != "admin" {
			return nil, nil, fmt.Errorf("%w: scope %q", ErrInvalid, s)
		}
		if err := names.CheckOrg(org); err != nil {
			return nil, nil, fmt.Errorf("%w: scope %q: %w", ErrInvalid, s, err)
		}
		if repo != "*" {
			if err := names.CheckRepo(repo); err != nil {
				return nil, nil, fmt.Errorf("%w: scope %q: %w", ErrInvalid, s, err)
			}
		}
		read := target + ":read"
		out = append(out, read)
		if action != "read" {
			canWrite[read] = true
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)

	var pos uint32
	for _, s := range out {
		if canWrite[s] {
			writable = append(writable, pos)
		}
		pos++
	}
	return out, writable, nil
}
