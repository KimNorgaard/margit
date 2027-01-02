package decide_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const issuer = "https://idp.example.com"

var operator = wal.Actor{Subject: "serviceaccount:ops", TokenID: ulid.New(time.Now()), RequestID: ulid.New(time.Now())}

// directory is a stored and archived account directory.
type directory struct {
	t    *testing.T
	live *fake.Store
	repo *accounts.Repository
}

func newDirectory(t *testing.T) *directory {
	t.Helper()
	live, v := fake.New(nil), signingtest.Verifier(t, fake.New(time.Now))
	c := accounts.Config{
		DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 1,
		Issuer: issuer, BrowserClientID: "browser", CLIClientID: "cli",
	}
	archive, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: fake.New(nil), Verifier: v, Config: c})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := accounts.NewV2(accounts.Options{Store: live, Signer: signingtest.Signer(), Verifier: v, Archive: archive, Config: c, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Initialize(t.Context(), operator); err != nil {
		t.Fatal(err)
	}
	return &directory{t, live, repo}
}

// bind gives name an account, and returns them with a token issued now.
func (d *directory) bind(name string) wal.Actor {
	d.t.Helper()
	account, err := d.repo.GetOrBind(d.t.Context(), operator, issuer, name)
	if err != nil {
		d.t.Fatal(err)
	}
	return wal.Actor{Subject: authn.HumanSubject(issuer, name), AccountID: account, TokenID: ulid.New(time.Now())}
}

func (d *directory) suspend(a wal.Actor) (event string) {
	d.t.Helper()
	s, err := accounts.NewAdministrator(d.repo).Suspend(d.t.Context(), operator, a.Subject)
	if err != nil {
		d.t.Fatal(err)
	}
	return s.EventID
}

func (d *directory) reactivate(a wal.Actor, suspension string) {
	d.t.Helper()
	if _, err := accounts.NewAdministrator(d.repo).Reactivate(d.t.Context(), operator, a.Subject, suspension); err != nil {
		d.t.Fatal(err)
	}
}

// The merge asks the account directory whose approval counts. The opener, the pusher
// and the reviewer have accounts there unless a case leaves one out.
func TestMergeCountsAccounts(t *testing.T) {
	errRead := errors.New("read failed")
	refused, denied := reviewindex.ErrMergeRefused, admission.ErrDenied
	for name, tc := range map[string]struct {
		opener, pusher wal.Actor
		change         func(d *directory, reviewer wal.Actor)
		want           error
	}{
		"active reviewer":        {},
		"suspended reviewer":     {change: func(d *directory, bob wal.Actor) { d.suspend(bob) }, want: denied},
		"reactivated reviewer":   {change: func(d *directory, bob wal.Actor) { d.reactivate(bob, d.suspend(bob)) }, want: denied},
		"opener without account": {opener: alice, want: refused},
		"pusher without account": {pusher: carol, want: refused},
		"directory unavailable": {change: func(d *directory, _ wal.Actor) {
			d.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(errRead)})
		}, want: errRead},
	} {
		t.Run(name, func(t *testing.T) {
			d, e := newDirectory(t), newEnv(t)
			opener, pusher, reviewer := tc.opener, tc.pusher, d.bind("bob")
			if opener.AccountID == "" {
				opener = d.bind("alice")
			}
			if pusher.AccountID == "" {
				pusher = d.bind("carol")
			}

			// Someone without an account in d introduced the commits that dev has now.
			commits := e.chain(e.base, 2)
			e.move(pusher, commits, devRef, e.source, commits[1])
			e.source = commits[1]
			e.openSide(opener)
			e.protect(1)
			e.approveMerge(reviewer, op2)
			if tc.change != nil {
				tc.change(d, reviewer)
			}

			m := merger(e.pod(nil))
			m.CountApprovals = accounts.NewCredentialChecker(t.Context(), d.repo).CountApprovals
			b := e.binding(func(b *margitv1.MergeBinding) {
				b.ActorAccountId, b.ActorSubject = opener.AccountID, opener.Subject
			})
			send := func() (wal.ReviewReceipt, error) { return m.Merge(t.Context(), mergeBy(opener, b)) }
			if tc.want == nil {
				if got := e.must(send()); got.Operation.GetOutcome() != committed || e.side() != e.source {
					t.Errorf("receipt %v with side at %s, want a merge", got, e.side())
				}
				return
			}
			e.unchanged(name, func() {
				got, err := send()
				if !errors.Is(err, tc.want) || got.Operation != nil {
					t.Errorf("Merge = %v, %v, want %v", got, err, tc.want)
				}
				for _, other := range []error{refused, denied, decide.ErrInvalid} {
					if !errors.Is(tc.want, other) && errors.Is(err, other) {
						t.Errorf("Merge = %v, want only %v", err, tc.want)
					}
				}
			})
		})
	}
}

func TestMergeTwoSubjectsOneReviewer(t *testing.T) {
	d, e := newDirectory(t), newEnv(t)
	opener, pusher := d.bind("alice"), d.bind("carol")
	reviewer, other := d.bind("bob"), d.bind("dave")

	// The proposed commits need an introducer in this directory.
	commits := e.chain(e.base, 2)
	e.move(pusher, commits, devRef, e.source, commits[1])
	e.source = commits[1]
	e.openSide(opener)
	e.protect(2)

	// Simulate a second login already resolved to Bob's account. The directory
	// currently allows only one subject per account.
	second := reviewer
	second.Subject, second.TokenID = authn.HumanSubject(issuer, "bob-second"), ulid.New(time.Now())
	approve := func(a wal.Actor, op string) {
		t.Helper()
		e.approveMerge(a, op)
		entry := e.last()
		approval := entry.GetApprove().GetApproval()
		if entry.GetApprove().GetOperationId() != op || entry.GetActorAccountId() != reviewer.AccountID ||
			approval.GetReviewerSubject() != a.Subject || approval.GetTokenId() != a.TokenID {
			t.Fatalf("entry %v, want approval %s by %v", entry, op, a)
		}
	}
	approve(reviewer, op2)
	approve(second, op3)

	m := merger(e.pod(nil))
	m.CountApprovals = accounts.NewCredentialChecker(t.Context(), d.repo).CountApprovals
	r := mergeBy(opener, e.binding(func(b *margitv1.MergeBinding) {
		b.ActorAccountId, b.ActorSubject = opener.AccountID, opener.Subject
	}))
	e.unchanged("one reviewer", func() {
		if got, err := m.Merge(t.Context(), r); !errors.Is(err, admission.ErrDenied) || got.Operation != nil {
			t.Errorf("Merge = %v, %v, want denial for one reviewer", got, err)
		}
	})
	e.approveMerge(other, op4)
	if got := e.must(m.Merge(t.Context(), r)); got.Operation.GetOutcome() != committed || e.side() != e.source {
		t.Errorf("receipt %v with side at %s, want a merge to %s", got, e.side(), e.source)
	}
}

// idp answers discovery and key requests in-process.
type idp struct{ keys jose.JSONWebKeySet }

func (p idp) RoundTrip(r *http.Request) (*http.Response, error) {
	var doc any = map[string]string{
		"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
	}
	if r.URL.Path == "/keys" {
		doc = p.keys
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(b)), Request: r,
	}, nil
}

// logins signs people in and checks their tokens, as a pod does.
type logins struct {
	d           *directory
	signer      jose.Signer
	provider    *oidc.Provider
	key         token.Key
	revocations *fake.Store
	auth        *token.Authenticator

	// ahead is how far the clock that judges tokens is ahead.
	ahead time.Duration

	// noWrite holds the subjects without Write.
	noWrite map[string]bool
}

var errNoWrite = errors.New("no write access")

func newLogins(t *testing.T, d *directory) *logins {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES384, Key: priv}, (&jose.SignerOptions{}).WithHeader("kid", "k"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := token.NewKey(bytes.Repeat([]byte{1}, 48))
	if err != nil {
		t.Fatal(err)
	}
	l := &logins{d: d, signer: signer, key: key, revocations: fake.New(nil), noWrite: map[string]bool{}}
	if err := token.EnsureRevocations(t.Context(), l.revocations, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Now().Add(l.ahead) }
	cache := token.NewRevocationCache(l.revocations, now)
	l.auth = &token.Authenticator{
		Keys: token.Keys{key.ID: key}, Revocations: cache, Accounts: accounts.NewCredentialChecker(t.Context(), d.repo), Now: now,
	}
	keys := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: priv.Public(), KeyID: "k", Algorithm: string(jose.ES384), Use: "sig"}}}
	l.provider, err = oidc.Discover(t.Context(), oidc.Config{
		Issuer: issuer, Algorithms: oidc.DefaultAlgorithms, GroupsClaim: "groups", ScopeMap: oidc.ScopeMap{"dev": {"acme/app:write"}, "ops": {"acme/*:admin"}},
		RevokedBefore: cache.SubjectBefore, Now: time.Now, HTTPClient: &http.Client{Transport: idp{keys}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// signIn returns a token for the login sub, whose ID token also has the claims in
// profile.
func (l *logins) signIn(sub string, profile map[string]any, ttl time.Duration) string {
	t := l.d.t
	t.Helper()
	now := time.Now()
	claims := map[string]any{"iss": issuer, "aud": "cli", "sub": sub, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	maps.Copy(claims, profile)
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	jws, err := l.signer.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	id, err := l.provider.Verify(t.Context(), raw, "cli", "")
	if err != nil {
		t.Fatal(err)
	}
	if id.Email != profile["email"] {
		t.Fatalf("signed in with email %q, want %v", id.Email, profile["email"])
	}
	resolver, err := accounts.NewResolver(l.d.repo, accounts.ModeAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.SignIn(t.Context(), id.Login.Issuer, id.Login.Subject, ulid.New(now)); err != nil {
		t.Fatal(err)
	}
	tok, _, err := token.Issue(l.key, token.Claims(id.Claims), now, ttl)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// check returns whose token tok is, if it is still good and its login has Write.
func (l *logins) check(ctx context.Context, tok string) (wal.Actor, error) {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	p, account, err := l.auth.Authenticate(r)
	if err != nil {
		return wal.Actor{}, err
	}
	if l.noWrite[p.Subject] {
		return wal.Actor{}, errNoWrite
	}
	return wal.Actor{Subject: p.Subject, AccountID: account, TokenID: p.TokenID}, nil
}

func (l *logins) caller(tok string) decide.Caller {
	l.d.t.Helper()
	a, err := l.check(l.d.t.Context(), tok)
	if err != nil {
		l.d.t.Fatal(err)
	}
	return decide.Caller{Actor: a, Authorize: func(ctx context.Context, _ authz.Action) (wal.Actor, error) { return l.check(ctx, tok) }}
}

// An approval outlives the credential and the access it was made with. Bob approves,
// something about bob changes, and alice merges. See the table in
// docs/adr/0086-approval-attestations.md.
func TestMergeKeepsApproval(t *testing.T) {
	const ttl = time.Hour
	aliceProfile := map[string]any{"email": "alice@example.com"}
	oldProfile := map[string]any{"email": "bob@example.com", "preferred_username": "bob", "groups": []string{"dev"}}
	newProfile := map[string]any{"email": "robert@example.org", "preferred_username": "robert", "groups": []string{"ops"}}
	for name, tc := range map[string]struct {
		change func(l *logins, bob wal.Actor)

		// refused is what bob's token gives after the change.
		refused error
	}{
		"token expired": {func(l *logins, _ wal.Actor) { l.ahead = ttl }, authn.ErrUnauthenticated},
		"token revoked": {func(l *logins, bob wal.Actor) {
			if err := token.RevokeID(l.d.t.Context(), l.revocations, bob.TokenID, time.Now()); err != nil {
				l.d.t.Fatal(err)
			}
			l.ahead = token.MaxStale
		}, authn.ErrUnauthenticated},
		"lost Write": {func(l *logins, bob wal.Actor) { l.noWrite[bob.Subject] = true }, errNoWrite},
		"new email and profile": {func(l *logins, bob wal.Actor) {
			again := l.caller(l.signIn("bob", newProfile, ttl)).Actor
			if again.TokenID == bob.TokenID || again.AccountID != bob.AccountID || again.Subject != bob.Subject {
				l.d.t.Errorf("signed in again as %v, want a new token for %v", again, bob)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d, e := newDirectory(t), newEnv(t)
			l := newLogins(t, d)
			aliceToken, bobToken := l.signIn("alice", aliceProfile, 2*ttl), l.signIn("bob", oldProfile, ttl)
			carol := d.bind("carol")
			opener, reviewer := l.caller(aliceToken), l.caller(bobToken)
			if opener.Actor.AccountID == "" || reviewer.Actor.AccountID == "" || opener.Actor.AccountID == reviewer.Actor.AccountID {
				t.Fatalf("alice is %v and bob %v, want two accounts", opener.Actor, reviewer.Actor)
			}

			// Someone without an account in d introduced the commits that dev has now.
			commits := e.chain(e.base, 2)
			e.move(carol, commits, devRef, e.source, commits[1])
			e.source = commits[1]
			e.openSide(opener.Actor)
			e.protect(1)
			approval := &margitv1.Approve{
				OperationId: op2, PullRequestId: pr2, VersionId: v2,
				SourceRef: []byte(devRef), TargetRef: []byte(sideRef), SourceOid: e.source, TargetOid: e.base, MergeBase: e.base,
			}
			e.must(e.pod(nil).Approve(t.Context(), reviewer, repoID, here, approval))

			tc.change(l, reviewer.Actor)
			if _, err := reviewer.Authorize(t.Context(), authz.Write); !errors.Is(err, tc.refused) {
				t.Fatalf("bob's token gives %v, want %v", err, tc.refused)
			}

			m := merger(e.pod(nil))
			m.Admit = policy.New(authz.Func(func(_ context.Context, p authn.Principal, _ string, act authz.Action, _ authz.Resource) (bool, error) {
				return act == authz.Write && !l.noWrite[p.Subject], nil
			}))
			m.CountApprovals = accounts.NewCredentialChecker(t.Context(), d.repo).CountApprovals
			r := mergeBy(opener.Actor, e.binding(func(b *margitv1.MergeBinding) {
				b.ActorAccountId, b.ActorSubject = opener.Actor.AccountID, opener.Actor.Subject
			}))
			r.By = opener
			if got := e.must(m.Merge(t.Context(), r)); got.Operation.GetOutcome() != committed || e.side() != e.source {
				t.Errorf("receipt %v with side at %s, want a merge to %s", got, e.side(), e.source)
			}
		})
	}
}
