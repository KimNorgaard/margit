package accounts_test

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var modes = []accounts.Mode{accounts.ModeRestricted, accounts.ModeAutomatic, accounts.ModeDisabled}

func resolver(t *testing.T, r *accounts.Repository, m accounts.Mode) *accounts.Resolver {
	t.Helper()
	res, err := accounts.NewResolver(r, m)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// bindEvent returns the verified audit event of the live generation.
func (b *bucket) bindEvent(t *testing.T) *margitv1.AuditEvent {
	t.Helper()
	d := load(t, b.pod(t))
	_, e, err := audit.Read(t.Context(), b.st, b.opts.Verifier, audit.Prefix+d.GetEventId())
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestNewResolver(t *testing.T) {
	if accounts.DefaultMode != accounts.ModeRestricted {
		t.Errorf("default mode %q", accounts.DefaultMode)
	}
	r := newBucket(t).pod(t)
	for _, m := range modes {
		resolver(t, r, m)
	}
	for _, m := range []accounts.Mode{"", "Restricted", "automatic ", "open"} {
		if res, err := accounts.NewResolver(r, m); res != nil || !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("mode %q: got %v, %v, want ErrConfig", m, res, err)
		}
	}
}

func TestResolverPolicy(t *testing.T) {
	for _, tt := range []struct {
		mode            accounts.Mode
		signIn, operate bool
	}{
		{accounts.ModeRestricted, false, true},
		{accounts.ModeAutomatic, true, true},
		{accounts.ModeDisabled, false, false},
	} {
		t.Run(string(tt.mode), func(t *testing.T) {
			b := newBucket(t)
			r, _ := b.initialized(t)
			bob := getOrBind(t, r, "bob")
			res := resolver(t, b.pod(t), tt.mode)
			signIn := func(sub string) (string, error) { return res.SignIn(t.Context(), issuer, sub, id(50)) }
			operate := func(sub string) (string, error) { return res.Preprovision(t.Context(), issuer, sub) }

			for name, path := range map[string]struct {
				resolve func(sub string) (string, error)
				binds   bool
				sub     string
			}{
				"sign-in":  {signIn, tt.signIn, "alice"},
				"operator": {operate, tt.operate, "carol"},
			} {
				live, before := read(t, b.st, accounts.Key), events(t, b.st)
				if got, err := path.resolve("bob"); err != nil || got != bob {
					t.Errorf("%s, bound: got %q, %v, want %q", name, got, err, bob)
				}
				if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
					t.Errorf("%s: wrote something for a bound subject", name)
				}

				got, err := path.resolve(path.sub)
				if !path.binds {
					checkRefused(t, name, got, err, accounts.ErrRefused)
					if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
						t.Errorf("%s: wrote something for a refused subject", name)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				if want := b.boundTo(t, path.sub); got != want {
					t.Errorf("%s: got %q, want %q", name, got, want)
				}
				if again, err := path.resolve(path.sub); err != nil || again != got {
					t.Errorf("%s, repeated: got %q, %v, want %q", name, again, err, got)
				}
			}
		})
	}
}

// A subject that an operator bound can sign in, and one that only resembles it
// can't.
func TestResolverPreprovisioned(t *testing.T) {
	b := newBucket(t)
	b.initialized(t)
	alice, err := resolver(t, b.pod(t), accounts.ModeRestricted).Preprovision(t.Context(), issuer, "alice")
	if err != nil {
		t.Fatal(err)
	}
	res := resolver(t, b.pod(t), accounts.ModeRestricted)
	if got, err := res.SignIn(t.Context(), issuer, "alice", id(50)); err != nil || got != alice {
		t.Errorf("got %q, %v, want %q", got, err, alice)
	}
	for _, sub := range []string{"", "Alice", "alice ", alice} {
		got, err := res.SignIn(t.Context(), issuer, sub, id(50))
		checkRefused(t, "subject "+sub, got, err, accounts.ErrRefused)
	}
}

func TestResolverActor(t *testing.T) {
	b := newBucket(t)

	// The issuer key matches TestIssuerKey in internal/authn/oidc.
	const iss, login = "https://idp.example.com", "oidc-6e2977ae82314db30124ba2850e1a8d5:alice"
	b.opts.Config.Issuer = iss
	b.initialized(t)
	res := resolver(t, b.pod(t), accounts.ModeAutomatic)

	if _, err := res.SignIn(t.Context(), iss, "alice", id(50)); err != nil {
		t.Fatal(err)
	}
	e := b.bindEvent(t)
	if e.GetActor() != login || e.GetRequestId() != id(50) || e.GetActorTokenId() != "" {
		t.Errorf("sign-in: got %v", e)
	}
	if in := e.GetAccountDirectoryIntent(); in.GetIssuer() != iss || in.GetSubject() != "alice" {
		t.Errorf("sign-in: got intent %v", in)
	}

	if _, err := res.Preprovision(t.Context(), iss, "bob"); err != nil {
		t.Fatal(err)
	}
	e = b.bindEvent(t)
	if e.GetActor() != "operator" || e.GetRequestId() != "" || e.GetActorTokenId() != "" {
		t.Errorf("operator: got %v", e)
	}
	if in := e.GetAccountDirectoryIntent(); in.GetSubject() != "bob" {
		t.Errorf("operator: got intent %v", in)
	}
}

func TestResolverRejects(t *testing.T) {
	b := newBucket(t)
	r, _ := b.initialized(t)
	getOrBind(t, r, "alice")
	live, before := read(t, b.st, accounts.Key), events(t, b.st)
	for _, m := range modes {
		res := resolver(t, r, m)
		for _, sub := range []string{"alice", "bob"} {
			got, err := res.SignIn(t.Context(), issuer+"/", sub, id(50))
			checkRefused(t, string(m)+" sign-in, other issuer", got, err, accounts.ErrMismatch)
			got, err = res.Preprovision(t.Context(), issuer+"/", sub)
			checkRefused(t, string(m)+" operator, other issuer", got, err, accounts.ErrMismatch)
			for _, req := range []string{"", "request"} {
				got, err = res.SignIn(t.Context(), issuer, sub, req)
				checkRefused(t, string(m)+" sign-in, bad request ID", got, err, accounts.ErrIntent)
			}
		}
	}
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
		t.Error("wrote something")
	}
}

// In the directory alice is suspended, bob has a cutoff and carol has no record.
func TestConfirmSignIn(t *testing.T) {
	d := suspensions(t, 5, true)
	before := proto.CloneOf(d)
	cutoff := time.Unix(100, 0)
	early := cutoff.Add(-time.Millisecond)
	for name, tt := range map[string]struct {
		subject         string
		idToken, issued time.Time
		want            error
	}{
		"no state record":             {"carol", now(), now(), nil},
		"both at the cutoff":          {"bob", cutoff, cutoff, nil},
		"both after the cutoff":       {"bob", now(), now(), nil},
		"ID token before the cutoff":  {"bob", early, now(), accounts.ErrRefused},
		"credential before cutoff":    {"bob", now(), early, accounts.ErrRefused},
		"both before the cutoff":      {"bob", early, early, accounts.ErrRefused},
		"suspended":                   {"alice", now(), now(), accounts.ErrRefused},
		"unbound":                     {"dave", now(), now(), accounts.ErrRefused},
		"no subject":                  {"", now(), now(), accounts.ErrRefused},
		"other case":                  {"Carol", now(), now(), accounts.ErrRefused},
		"account ID":                  {id(12), now(), now(), accounts.ErrRefused},
		"no ID token time":            {"carol", time.Time{}, now(), accounts.ErrRefused},
		"no credential time":          {"carol", now(), time.Time{}, accounts.ErrRefused},
		"principal instead of a sub":  {authn.HumanSubject(issuer, "carol"), now(), now(), accounts.ErrRefused},
		"service account's principal": {"serviceaccount:carol", now(), now(), accounts.ErrRefused},
	} {
		if err := accounts.ConfirmSignIn(d, tt.subject, tt.idToken, tt.issued); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", name, err, tt.want)
		}
	}
	if !proto.Equal(d, before) {
		t.Error("changed the directory")
	}

	// A directory without account state is no decision, even for an unbound subject.
	for _, sub := range []string{"alice", "dave"} {
		for name, d := range map[string]*margitv1.AccountDirectory{"version 1": directory(resign), "no directory": nil} {
			err := accounts.ConfirmSignIn(d, sub, now(), now())
			if !errors.Is(err, accounts.ErrSchemaVersion) || errors.Is(err, accounts.ErrRefused) {
				t.Errorf("%s, %s: got %v, want ErrSchemaVersion", name, sub, err)
			}
		}
	}
}

// A suspension and a cutoff hold for every subject of the account. The directory is
// synthetic, because EncodeV2 and DecodeV2 refuse two subjects of one account.
func TestSuspensionTwoSubjects(t *testing.T) {
	d := suspensions(t, 5, true)
	bindings := make([]*margitv1.AccountBinding, 0, 2*len(d.GetBindings()))
	for _, b := range d.GetBindings() {
		second := proto.CloneOf(b)
		second.Subject += "-cli"
		bindings = append(bindings, b, second)
	}
	d.Bindings = bindings
	live := &liveV2{d: d}
	c := accounts.NewTestCredentialChecker(&accounts.Repository{}, live.load, time.Now)

	cutoff := time.Unix(100, 0)
	early := cutoff.Add(-time.Millisecond)
	for _, tt := range []struct {
		person, account string
		issued          time.Time
		want            bool
	}{
		{"alice", aliceAccount, now(), false},
		{"bob", bobAccount, early, false},
		{"bob", bobAccount, cutoff, true},
		{"carol", carolAccount, early, true},
	} {
		var wantErr error
		wantAccount := tt.account
		if !tt.want {
			wantErr, wantAccount = accounts.ErrRefused, ""
		}
		for _, sub := range []string{tt.person, tt.person + "-cli"} {
			if err := accounts.ConfirmSignIn(d, sub, tt.issued, tt.issued); !errors.Is(err, wantErr) {
				t.Errorf("%s at %v, sign-in: got %v, want %v", sub, tt.issued, err, wantErr)
			}
			account, got, err := c.Accepts(t.Context(), authn.HumanSubject(issuer, sub), tt.issued)
			if err != nil || got != tt.want || account != wantAccount {
				t.Errorf("%s at %v, credential: got %q, %t, %v, want %q, %t", sub, tt.issued, account, got, err, wantAccount, tt.want)
			}
		}
	}
}

// With a real Repository no sign-in is confirmed yet. Each call reads the live
// directory, and none binds a subject.
func TestResolverConfirm(t *testing.T) {
	boom := errors.New("boom")
	for _, m := range modes {
		b := newBucket(t)
		check := func(name string, r *accounts.Repository, iss string, want error) {
			t.Helper()
			for _, sub := range []string{"alice", "bob"} {
				err := resolver(t, r, m).Confirm(t.Context(), iss, sub, now(), now())
				if !errors.Is(err, want) || errors.Is(err, accounts.ErrRefused) {
					t.Errorf("%s, %s, %s: got %v, want %v", m, name, sub, err, want)
				}
			}
		}
		check("no directory", b.pod(t), issuer, accounts.ErrMissing)

		warm, _ := b.initialized(t)
		getOrBind(t, warm, "alice")
		live, before := read(t, b.st, accounts.Key), events(t, b.st)
		check("version 1", warm, issuer, accounts.ErrSchemaVersion)
		check("other issuer", warm, "https://other.example", accounts.ErrMismatch)
		check("other spelling of issuer", warm, issuer+"/", accounts.ErrMismatch)
		b.arch.down = true
		check("archive down", b.pod(t), issuer, accounts.ErrArchiveUnavailable)
		b.arch.down = false
		if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
			t.Errorf("%s: wrote something", m)
		}

		// A pod that has just loaded the directory still depends on the next read.
		load(t, warm)
		b.st.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(boom)})
		check("store down", warm, issuer, boom)
	}
}

// Logins and operator commands race for one subject on separate pods.
func TestResolverConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pods = 6
		b := newBucket(t)
		b.initialized(t)
		var (
			wg   sync.WaitGroup
			got  [pods]string
			errs [pods]error
		)
		for i := range pods {
			res := resolver(t, b.pod(t), accounts.ModeAutomatic)
			wg.Go(func() {
				if i%2 == 0 {
					got[i], errs[i] = res.SignIn(t.Context(), issuer, "alice", id(50+i))
				} else {
					got[i], errs[i] = res.Preprovision(t.Context(), issuer, "alice")
				}
			})
		}
		wg.Wait()

		want := b.boundTo(t, "alice")
		for i, err := range errs {
			if err != nil || got[i] != want {
				t.Errorf("pod %d: got %q, %v, want %q", i, got[i], err, want)
			}
		}
		if d := load(t, b.pod(t)); d.GetGeneration() != 2 || subjects(d) != "alice " {
			t.Errorf("got %v", d)
		}

		// The winner's event names one caller, with a request ID only for a login.
		if e := b.bindEvent(t); (e.GetActor() == "operator") != (e.GetRequestId() == "") {
			t.Errorf("got event %v", e)
		}
	})
}

// A full directory still resolves its subjects in every mode.
func TestResolverFull(t *testing.T) {
	b := newFullBucket(t)
	r := b.pod(t)
	bound := load(t, r).GetBindings()[0]
	for _, m := range modes {
		got, err := resolver(t, r, m).SignIn(t.Context(), issuer, bound.GetSubject(), id(50))
		if err != nil || got != bound.GetAccountId() {
			t.Errorf("%s: got %q, %v, want %q", m, got, err, bound.GetAccountId())
		}
	}
	res := resolver(t, r, accounts.ModeAutomatic)
	got, err := res.SignIn(t.Context(), issuer, "alice", id(50))
	checkRefused(t, "sign-in", got, err, accounts.ErrFull)
	got, err = res.Preprovision(t.Context(), issuer, "alice")
	checkRefused(t, "operator", got, err, accounts.ErrFull)
	if n := events(t, b.st); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}

// A failure isn't a policy refusal, because the caller answers the two
// differently.
func TestResolverFailure(t *testing.T) {
	boom := errors.New("boom")
	for name, tt := range map[string]struct {
		rule fake.Rule
		want error

		// writes limits the case to the mode that binds at sign-in.
		writes bool
	}{
		"directory unavailable": {fake.Rule{Op: fake.OpGet, Key: accounts.Key, Fault: fake.Fail(boom)}, boom, false},
		"audit unavailable":     {fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)}, boom, true},
		"unknown outcome":       {fake.Rule{Op: fake.OpPut, Key: accounts.Key, Fault: fake.Fail(objectstore.ErrUnknownOutcome)}, accounts.ErrUnknownOutcome, true},
	} {
		for _, m := range modes {
			if tt.writes && m != accounts.ModeAutomatic {
				continue
			}
			b := newBucket(t)
			r, _ := b.initialized(t)
			b.st.Add(tt.rule)
			got, err := resolver(t, r, m).SignIn(t.Context(), issuer, "alice", id(50))
			checkRefused(t, name+", "+string(m), got, err, tt.want)
			if errors.Is(err, accounts.ErrRefused) {
				t.Errorf("%s, %s: got ErrRefused", name, m)
			}
		}
	}

	// A cold pod can't confirm even a binding that exists.
	b := newBucket(t)
	r, _ := b.initialized(t)
	getOrBind(t, r, "alice")
	b.arch.down = true
	for _, m := range modes {
		got, err := resolver(t, b.pod(t), m).SignIn(t.Context(), issuer, "alice", id(50))
		checkRefused(t, "archive unavailable, "+string(m), got, err, accounts.ErrArchiveUnavailable)
	}
}
