package decide_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var actionNames = map[authz.Action]string{authz.Read: "Read", authz.Write: "Write", authz.ReadSelf: "ReadSelf"}

// browser is a pod's BrowserAccess over an env and an account directory, for bob, who
// has an account and signed in with Write on the repository.
type browser struct {
	*env
	decide.BrowserAccess
	d           *directory
	revocations *fake.Store
	bob         wal.Actor
	version     decide.BrowserVersion

	// iat is the issue time of bob's ID token, in whole seconds as oidc.Login has it.
	iat time.Time

	// late is how far the clock of Check is ahead.
	late time.Duration

	// ahead is how far the clock of the revocations is ahead.
	ahead time.Duration

	// steps are the checks and reads so far, in order. on runs at each of them.
	steps []string
	on    func(step string)

	// denied holds the actions that the authorizer denies whatever the scopes say, and
	// authzErr is its failure.
	denied   map[authz.Action]bool
	authzErr error

	// uncovered says that the forge client has lost the repository.
	uncovered bool

	// runner runs git for the page. Nil means the real one.
	runner *gitexec.Runner
}

func newBrowser(t *testing.T) *browser {
	t.Helper()
	b := &browser{env: newEnv(t), d: newDirectory(t), revocations: fake.New(nil), denied: map[authz.Action]bool{}}
	b.iat = time.Now().Truncate(time.Second)
	b.bob = b.d.bind("bob")
	b.version = decide.BrowserVersion{Org: "acme", Repo: "app", RepositoryID: repoID, PullRequestID: pr1, VersionID: v1}
	claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: 1, RepoId: repoID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.Put(t.Context(), names.Key("acme", "app"), bytes.NewReader(claim), int64(len(claim)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if err := token.EnsureRevocations(t.Context(), b.revocations, time.Now()); err != nil {
		t.Fatal(err)
	}

	revoked := token.NewRevocationCache(b.revocations, func() time.Time { return time.Now().Add(b.ahead) })
	checker := accounts.NewCredentialChecker(t.Context(), b.d.repo)
	gets := stepGets{b.s, b.step}
	guard := wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	b.BrowserAccess = decide.BrowserAccess{
		Revoked: func(ctx context.Context, at *margitv1.AccessToken) (bool, error) {
			b.step("revocations")
			return revoked.Revoked(ctx, at)
		},
		RevokedBefore: func(ctx context.Context, subject string) (time.Time, bool, error) {
			b.step("revocations")
			return revoked.SubjectBefore(ctx, subject)
		},
		Accepts: func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
			b.step("account")
			return checker.Accepts(ctx, subject, issued)
		},
		Names: names.NewCache(gets),
		Guard: guard,
		WAL:   wal.NewWriter(b.s, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker}),
		Authz: authz.Func(func(ctx context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
			b.step(actionNames[act])
			if b.authzErr != nil {
				return true, b.authzErr
			}
			if b.denied[act] {
				return false, nil
			}
			return builtin.New().Check(ctx, p, accountID, act, res)
		}),
		Lifetime: token.ConfirmationLifetime,
		Now:      func() time.Time { return time.Now().Add(b.late) },
	}
	return b
}

func (b *browser) step(s string) {
	b.steps = append(b.steps, s)
	if b.on != nil {
		b.on(s)
	}
}

// principal is a with the one scope of a confirmation.
func principal(a wal.Actor) authn.Principal {
	return authn.Principal{Subject: a.Subject, TokenID: a.TokenID, Scopes: []string{"acme/app:write"}}
}

// signedIn is a at the callback, before a token ID exists.
func signedIn(a wal.Actor) authn.Principal {
	p := principal(a)
	p.TokenID = ""
	return p
}

// caller is bob with a confirmation that every authorization checks again.
func (b *browser) caller() decide.Caller {
	return decide.Caller{Actor: b.bob, Authorize: func(ctx context.Context, _ authz.Action) (wal.Actor, error) {
		a, _, err := b.Check(ctx, principal(b.bob), b.version)
		return a, err
	}}
}

// stepGets reports the reads of the name, the manifest and the review index.
type stepGets struct {
	objectstore.Getter
	step func(string)
}

func (g stepGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	switch {
	case key == names.Key("acme", "app"):
		g.step("name")
	case key == manifest.Key(repoID):
		g.step("manifest")
	case strings.Contains(key, "/review/"):
		g.step("index")
	}
	return g.Getter.Get(ctx, key, v)
}

// The authorizer gets the account that Accepts returned, at the callback and after it.
func TestBrowserAccessChecksAccount(t *testing.T) {
	b := newBrowser(t)
	checks := 0
	b.Authz = authz.Func(func(_ context.Context, _ authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		checks++
		want := authz.Resource{Org: "acme", Repo: "app", RepoID: repoID}
		if act == authz.ReadSelf {
			want = authz.Resource{}
		}
		if accountID != b.bob.AccountID || accountID == "" || res != want {
			t.Errorf("action %d checked for account %q on %+v, want %q on %+v", act, accountID, res, b.bob.AccountID, want)
		}
		return true, nil
	})
	if _, _, err := b.Check(t.Context(), principal(b.bob), b.version); err != nil {
		t.Fatal(err)
	}
	if err := b.CheckSignIn(t.Context(), signedIn(b.bob), b.iat, b.version); err != nil {
		t.Fatal(err)
	}
	if checks != 6 {
		t.Errorf("%d checks, want 6", checks)
	}
}

// The callback has no token ID yet. The index is read last, and a second call makes
// every check again. Only the name, which never leads to another repository, is kept.
func TestLatestWithdrawal(t *testing.T) {
	b := newBrowser(t)
	latest := func(a wal.Actor) uint64 {
		t.Helper()
		seq, err := b.LatestWithdrawal(t.Context(), signedIn(a), b.iat, b.version)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	if seq := latest(b.bob); seq != 0 {
		t.Errorf("seq %d without a withdrawal, want 0", seq)
	}
	order := []string{"revocations", "account", "name", "manifest", "Read", "Write", "ReadSelf", "index"}
	if !slices.Equal(b.steps, order) {
		t.Errorf("steps %v, want %v", b.steps, order)
	}

	pod := b.pod(nil)
	b.must(b.withdraw(pod, dave, withdrawal(op1, b.bob)))
	second := b.must(b.withdraw(pod, b.bob, withdrawal(op2, b.bob)))
	b.steps = nil
	if seq := latest(b.bob); seq != second.Seq {
		t.Errorf("seq %d, want the second withdrawal's, %d", seq, second.Seq)
	}
	if want := slices.DeleteFunc(order, func(s string) bool { return s == "name" }); !slices.Equal(slices.Compact(b.steps), want) {
		t.Errorf("steps %v of the second call, want %v", b.steps, want)
	}
	if seq := latest(b.d.bind("erin")); seq != 0 {
		t.Errorf("seq %d for another reviewer, want 0", seq)
	}

	// The use case takes the sequence as it is.
	r := b.approval(op3, second.Seq)
	b.must(pod.Approve(t.Context(), b.caller(), repoID, here, r))
}

// The callback of a sign-in for a merge makes the checks of LatestWithdrawal and reads
// no index.
func TestCheckSignIn(t *testing.T) {
	b := newBrowser(t)
	if err := b.CheckSignIn(t.Context(), signedIn(b.bob), b.iat, b.version); err != nil {
		t.Fatal(err)
	}
	if want := []string{"revocations", "account", "name", "manifest", "Read", "Write", "ReadSelf"}; !slices.Equal(b.steps, want) {
		t.Errorf("steps %v, want %v", b.steps, want)
	}
}

func TestBrowserAccessRefused(t *testing.T) {
	errBoom := errors.New("boom")
	deny := func(act authz.Action) func(*browser, *authn.Principal) {
		return func(b *browser, _ *authn.Principal) { b.denied[act] = true }
	}
	unreadable := func(key string, scopes ...string) func(*browser, *authn.Principal) {
		return func(b *browser, p *authn.Principal) {
			p.Scopes = scopes
			b.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(errBoom)})
		}
	}
	revoke := func(fn func(context.Context, *browser) error) func(*browser, *authn.Principal) {
		return func(b *browser, _ *authn.Principal) {
			if err := fn(b.t.Context(), b); err != nil {
				b.t.Fatal(err)
			}
		}
	}
	const (
		write = "acme/app:write"
		check = "Check"
	)
	for name, tc := range map[string]struct {
		change func(*browser, *authn.Principal)
		want   error

		// last is the last step that may run.
		last string

		// only is the one operation that the case applies to, or empty for all.
		only string
	}{
		"revoked token": {revoke(func(ctx context.Context, b *browser) error {
			return token.RevokeID(ctx, b.revocations, b.bob.TokenID, time.Now())
		}), authn.ErrUnauthenticated, "revocations", check},
		"revoked subject": {revoke(func(ctx context.Context, b *browser) error {
			return token.RevokeSubject(ctx, b.revocations, b.bob.Subject, time.Now().Add(time.Minute), time.Now())
		}), authn.ErrUnauthenticated, "revocations", ""},
		"revocations unreadable": {func(b *browser, _ *authn.Principal) {
			b.revocations.Add(fake.Rule{Op: fake.OpGet, Key: token.RevocationsKey, Fault: fake.Fail(errBoom)})
		}, errBoom, "revocations", ""},
		"suspended": {func(b *browser, _ *authn.Principal) { b.d.suspend(b.bob) }, decide.ErrAccountRefused, "account", ""},
		"issued before cutoff": {func(b *browser, _ *authn.Principal) {
			b.d.reactivate(b.bob, b.d.suspend(b.bob))

			// The cutoff is about a minute ahead. Only the issue time may count.
			b.late = 3 * time.Minute
		}, decide.ErrAccountRefused, "account", ""},
		"directory unreadable": {func(b *browser, _ *authn.Principal) {
			b.d.live.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(errBoom)})

			// The first checker may still use its copy, which is under 10 seconds old.
			accepts := accounts.NewCredentialChecker(b.t.Context(), b.d.repo).Accepts
			b.Accepts = func(ctx context.Context, subject string, issued time.Time) (string, bool, error) {
				b.step("account")
				return accepts(ctx, subject, issued)
			}
		}, errBoom, "account", ""},
		"no account":      {func(_ *browser, p *authn.Principal) { p.Subject = authn.HumanSubject(issuer, "mallory") }, decide.ErrNoAccount, "account", ""},
		"service account": {func(_ *browser, p *authn.Principal) { p.Subject = "serviceaccount:ci" }, decide.ErrNoAccount, "revocations", ""},
		"no issue time":   {func(_ *browser, p *authn.Principal) { p.TokenID = "x" }, decide.ErrNoIssueTime, "", check},
		"expired":         {func(b *browser, _ *authn.Principal) { b.late = token.ConfirmationLifetime }, authn.ErrUnauthenticated, "", check},

		"no repository":       {func(b *browser, p *authn.Principal) { b.version.Repo, p.Scopes = "gone", []string{"acme/*:write"} }, decide.ErrNoAccess, "ReadSelf", ""},
		"other repository ID": {func(b *browser, _ *authn.Principal) { b.version.RepositoryID = pr2 }, decide.ErrNoAccess, "ReadSelf", ""},
		"Read denied":         {deny(authz.Read), decide.ErrNoAccess, "Read", ""},
		"Write denied":        {deny(authz.Write), decide.ErrNoAccess, "Write", ""},
		"ReadSelf denied":     {deny(authz.ReadSelf), decide.ErrNoAccess, "ReadSelf", ""},
		"signed in with read": {func(_ *browser, p *authn.Principal) { p.Scopes = []string{"acme/app:read"} }, decide.ErrNoAccess, "Write", ""},
		"public, no scope": {func(b *browser, p *authn.Principal) {
			p.Scopes = nil
			if _, err := b.w.SetVisibility(b.t.Context(), wal.Actor{}, repoID, b.snapshot(), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
				b.t.Fatal(err)
			}
		}, decide.ErrNoAccess, "Write", ""},
		"authorizer fails": {func(b *browser, _ *authn.Principal) { b.authzErr = errBoom }, errBoom, "Read", ""},
		"authorizer fails, no repository": {func(b *browser, _ *authn.Principal) {
			b.authzErr, b.version.Repo = errBoom, "gone"
		}, errBoom, "Read", ""},

		// Only someone with access learns that a read failed.
		"name unreadable":               {unreadable(names.Key("acme", "app"), write), errBoom, "ReadSelf", ""},
		"name unreadable, no scope":     {unreadable(names.Key("acme", "app")), decide.ErrNoAccess, "Read", ""},
		"manifest unreadable":           {unreadable(manifest.Key(repoID), write), errBoom, "ReadSelf", ""},
		"manifest unreadable, no scope": {unreadable(manifest.Key(repoID)), decide.ErrNoAccess, "Read", ""},
		"manifest missing, name claimed": {func(b *browser, _ *authn.Principal) {
			b.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(repoID), Fault: fake.Fail(objectstore.ErrNotFound)})
		}, objectstore.ErrNotFound, "ReadSelf", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			p := principal(b.bob)
			b.must(b.withdraw(b.pod(nil), dave, withdrawal(op1, b.bob)))

			// The refusal must hold right after an answer that let bob in.
			if _, _, err := b.Check(t.Context(), p, b.version); err != nil {
				t.Fatal(err)
			}
			b.Names, b.ahead = names.NewCache(stepGets{b.s, b.step}), token.MaxStale
			tc.change(b, &p)

			for op, call := range map[string]func() (bool, error){
				check: func() (bool, error) {
					a, snap, err := b.Check(t.Context(), p, b.version)
					return a == wal.Actor{} && snap.Manifest == nil, err
				},
				"LatestWithdrawal": func() (bool, error) {
					p := p
					p.TokenID = ""
					seq, err := b.LatestWithdrawal(t.Context(), p, b.iat, b.version)
					return seq == 0, err
				},
				"CheckSignIn": func() (bool, error) {
					p := p
					p.TokenID = ""
					return true, b.CheckSignIn(t.Context(), p, b.iat, b.version)
				},
			} {
				if tc.only != "" && tc.only != op {
					continue
				}
				b.steps = nil
				empty, err := call()
				if !errors.Is(err, tc.want) || !empty {
					t.Errorf("%s: %v with an empty result %t, want %v", op, err, empty, tc.want)
				}
				if tc.want == decide.ErrNoAccess && err.Error() != decide.ErrNoAccess.Error() { //nolint:errorlint // The answer may not say more than ErrNoAccess.
					t.Errorf("%s: %v tells more than ErrNoAccess", op, err)
				}
				for _, other := range []error{authn.ErrUnauthenticated, decide.ErrAccountRefused, decide.ErrNoAccount, decide.ErrNoAccess} {
					if !errors.Is(tc.want, other) && errors.Is(err, other) {
						t.Errorf("%s: %v, want only %v", op, err, tc.want)
					}
				}
				last := ""
				if len(b.steps) > 0 {
					last = b.steps[len(b.steps)-1]
				}
				if last != tc.last {
					t.Errorf("%s: steps %v, want the last one to be %q", op, b.steps, tc.last)
				}
			}
		})
	}
}

// Another commit wins the first CAS, and access is gone by the retry.
func TestBrowserAccessLostBeforeRetry(t *testing.T) {
	for name, tc := range map[string]struct {
		lose func(*browser)
		want error
	}{
		"kept":      {func(*browser) {}, nil},
		"Read":      {func(b *browser) { b.denied[authz.Read] = true }, decide.ErrNoAccess},
		"Write":     {func(b *browser) { b.denied[authz.Write] = true }, decide.ErrNoAccess},
		"ReadSelf":  {func(b *browser) { b.denied[authz.ReadSelf] = true }, decide.ErrNoAccess},
		"suspended": {func(b *browser) { b.d.suspend(b.bob) }, decide.ErrAccountRefused},
		"expired":   {func(b *browser) { b.late = token.ConfirmationLifetime }, authn.ErrUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			cas := 0
			pod := b.pod(func() {
				if cas++; cas == 1 {
					b.move(dave, nil, sideRef, b.base, b.target)
					tc.lose(b)
				}
			})
			_, err := pod.Approve(t.Context(), b.caller(), repoID, here, b.approval(op1, 0))
			wantCAS := 1
			if tc.want == nil {
				wantCAS = 2
			}
			if !errors.Is(err, tc.want) || cas != wantCAS {
				t.Errorf("%v after %d CASes, want %v after %d", err, cas, tc.want, wantCAS)
			}
		})
	}
}

// A confirmation that expires while git prepares the approval is refused before the
// first CAS. The last instant of its lifetime still counts.
func TestBrowserAccessExpiresDuringPreparation(t *testing.T) {
	b := newBrowser(t)
	issued := ulid.Time(b.bob.TokenID)
	for _, tc := range []struct {
		second time.Time
		want   error
		cas    int
	}{
		{issued.Add(token.ConfirmationLifetime), authn.ErrUnauthenticated, 0},
		{issued.Add(token.ConfirmationLifetime - time.Nanosecond), nil, 1},
	} {
		calls, cas := 0, 0
		b.Now = func() time.Time {
			if calls++; calls == 1 {
				return issued
			}
			return tc.second
		}
		_, err := b.pod(func() { cas++ }).Approve(t.Context(), b.caller(), repoID, here, b.approval(op1, 0))
		if !errors.Is(err, tc.want) || calls != 2 || cas != tc.cas {
			t.Errorf("%v after %d checks and %d CASes, want %v after 2 and %d", err, calls, cas, tc.want, tc.cas)
		}
	}
}

// A cutoff refuses an ID token from before it. It also refuses every sign-in until the
// pod's clock reaches it, because the token ID gets its time from that clock and the
// IdP's can be ahead.
func TestLatestWithdrawalCutoff(t *testing.T) {
	b := newBrowser(t)
	cutoff := b.iat
	if err := token.RevokeSubject(t.Context(), b.revocations, b.bob.Subject, cutoff, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		iat, now time.Duration // From the cutoff.
		want     error
	}{
		{-time.Second, 0, authn.ErrUnauthenticated},
		{0, 0, nil},
		{30 * time.Second, -time.Millisecond, authn.ErrUnauthenticated},
		{30 * time.Second, 0, nil},
	} {
		b.Now = func() time.Time { return cutoff.Add(tc.now) }
		if _, err := b.LatestWithdrawal(t.Context(), signedIn(b.bob), cutoff.Add(tc.iat), b.version); !errors.Is(err, tc.want) {
			t.Errorf("ID token %v and clock %v from the cutoff: %v, want %v", tc.iat, tc.now, err, tc.want)
		}
	}
}

// A confirmation from a pod whose clock is MaxSkew ahead is good at once, as it is for
// token.OpenConfirmation, but never without a lifetime.
func TestBrowserAccessClockBehind(t *testing.T) {
	b := newBrowser(t)
	b.Now = func() time.Time { return ulid.Time(b.bob.TokenID).Add(-token.MaxSkew) }
	for _, tc := range []struct {
		lifetime time.Duration
		want     error
	}{
		{token.ConfirmationLifetime, nil},
		{0, authn.ErrUnauthenticated},
		{-time.Second, authn.ErrUnauthenticated},
	} {
		b.Lifetime = tc.lifetime
		if _, _, err := b.Check(t.Context(), principal(b.bob), b.version); !errors.Is(err, tc.want) {
			t.Errorf("lifetime %v: %v, want %v", tc.lifetime, err, tc.want)
		}
	}
}

// A request that ends during a step gets no answer, even if the rest would come from
// memory, and nothing after the access check starts.
func TestBrowserAccessCanceled(t *testing.T) {
	for _, step := range []string{"before", "revocations", "account", "manifest", "Read", "ReadSelf", "index"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			if _, err := b.LatestWithdrawal(t.Context(), signedIn(b.bob), b.iat, b.version); err != nil {
				t.Fatal(err)
			}
			b.steps = nil
			var cancel context.CancelFunc
			b.on = func(s string) {
				if s == step {
					cancel()
				}
			}
			start := func() (ctx context.Context) {
				ctx, cancel = context.WithCancel(t.Context())
				if step == "before" {
					cancel()
				}
				return ctx
			}
			seq, err := b.LatestWithdrawal(start(), signedIn(b.bob), b.iat, b.version)
			cancel()
			if !errors.Is(err, context.Canceled) || errors.Is(err, decide.ErrNoAccess) || seq != 0 {
				t.Errorf("%d, %v, want only context.Canceled", seq, err)
			}

			// Check reads no index, so nothing after it can notice the end.
			if step != "index" {
				a, snap, err := b.Check(start(), principal(b.bob), b.version)
				cancel()
				if !errors.Is(err, context.Canceled) || a != (wal.Actor{}) || snap.Manifest != nil {
					t.Errorf("Check: %v, %v, want context.Canceled", a, err)
				}
			}
			if step != "index" && slices.Contains(b.steps, "index") {
				t.Errorf("steps %v, want no read of the index", b.steps)
			}
		})
	}
}

// An index that can't answer is never an index without a withdrawal.
func TestLatestWithdrawalUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*browser)
		want   error
	}{
		"gap": {func(b *browser) { b.leaveGap() }, wal.ErrReviewUnavailable},
		"other marker": {func(b *browser) {
			b.WAL = wal.NewWriter(b.s, b.Guard, signingtest.Signer(), time.Now)
		}, wal.ErrReviewUnavailable},
		"damaged": {func(b *browser) {
			b.s.Add(fake.Rule{Op: fake.OpGet, Key: b.snapshot().Manifest.GetReview().GetRoot().GetKey(), Fault: fake.Corrupt()})
		}, reviewindex.ErrNode},
		"malformed record": {func(b *browser) {
			key, err := reviewindex.WithdrawalKey(pr1, v1, b.bob.AccountID)
			if err != nil {
				b.t.Fatal(err)
			}
			waltest.AddReviewRecord(b.t, b.s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("garbage")})
		}, reviewindex.ErrRecord},
		"invalid ID": {func(b *browser) { b.version.VersionID = "x" }, reviewindex.ErrKey},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			b.must(b.withdraw(b.pod(nil), dave, withdrawal(op1, b.bob)))
			tc.change(b)
			seq, err := b.LatestWithdrawal(t.Context(), signedIn(b.bob), b.iat, b.version)
			if !errors.Is(err, tc.want) || seq != 0 {
				t.Errorf("%d, %v, want %v", seq, err, tc.want)
			}
		})
	}
}
