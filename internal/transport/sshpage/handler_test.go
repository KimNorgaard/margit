package sshpage

import (
	"bytes"
	"context"
	"errors"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	storage = "https://git.example.com"
	account = "01JF000000000000000000000A"
	// Made with the command on the page and a disposable Ed25519 key.
	public = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIG++sbC/COGYlca6Z5ZTUsJHJEhaN+p7PiM4CYE6vK0T synthetic"
	proof  = `-----BEGIN SSH SIGNATURE-----
U1NIU0lHAAAAAQAAADMAAAALc3NoLWVkMjU1MTkAAAAgb76xsL8I4ZiVxrpnllNSwkckSF
o36ns+IzgJgTq8rRMAAAAQbWFyZ2l0LXNzaC1sb2dpbgAAAAAAAAAGc2hhNTEyAAAAUwAA
AAtzc2gtZWQyNTUxOQAAAEC8hHqnLpfSshkxd3c/8vfUsDEXwNphVuaZW1eunZijzA8UyZ
1rIjJHbGYv6eaYwL9yNDkPzTdW1KHAqBbWqe8L
-----END SSH SIGNATURE-----
`
)

type fixture struct {
	store *fake.Store
	cfg   Config
	key   token.Key
	login *margitv1.SSHLoginConfirmation
}

func setup(t *testing.T) *fixture {
	t.Helper()
	st := fake.New(nil)
	w := sshlogin.NewWriter(st, signingtest.Signer(), signingtest.Verifier(t, fake.New(nil)), "01JF000000000000000000000B")
	if err := w.Initialize(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	reg, _, err := w.Reader().Read(t.Context(), sshlogin.Browser)
	if err != nil {
		t.Fatal(err)
	}
	k, err := token.NewKey(bytes.Repeat([]byte{7}, 48))
	if err != nil {
		t.Fatal(err)
	}
	keys := token.Keys{k.ID: k}
	now := time.Now()
	c := &margitv1.SSHLoginConfirmation{
		SchemaVersion: 1, Epoch: reg.GetEpoch(), AccountId: account, Subject: authn.HumanSubject("https://idp.example", "alice"),
		TokenId: ulid.New(now), SignedInAt: timestamppb.New(now.Add(-time.Minute)), Scopes: []string{"acme/app:read"},
	}
	checked := authz.Func(func(ctx context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		if accountID != c.GetAccountId() {
			t.Errorf("checked account %q, want %q", accountID, c.GetAccountId())
		}
		return builtin.New().Check(ctx, p, accountID, act, res)
	})
	cfg := Config{
		Origin: storage, Writer: w, Log: slog.New(slog.DiscardHandler), Authz: checked,
		Signatures: []string{"ssh-ed25519", "ssh-mldsa44-ed25519", "rsa-sha2-512"},
		Start: func(w http.ResponseWriter, r *http.Request) error {
			http.Redirect(w, r, "https://idp.example/login", http.StatusFound)
			return nil
		},
		Account: func(context.Context, string, string) (string, error) { return c.GetAccountId(), nil },
		Revoked: func(context.Context, *margitv1.AccessToken) (bool, error) { return false, nil },
		Open: func(s string) (*margitv1.SSHLoginConfirmation, error) {
			return token.OpenSSHLoginConfirmation(keys, s, time.Now())
		},
		Seal: func(s, action string, key sshsig.Key, event string) (string, error) {
			return token.SealSSHLoginForm(k, keys, s, token.SSHLoginForm{Action: action, Key: key, EventID: event}, time.Now())
		},
		Check: func(s, action string, key sshsig.Key, event, value string) error {
			return token.CheckSSHLoginForm(keys, s, token.SSHLoginForm{Action: action, Key: key, EventID: event}, value, time.Now())
		},
	}
	return &fixture{st, cfg, k, c}
}

type response struct{ *httptest.ResponseRecorder }

func (response) SetReadDeadline(time.Time) error { return nil }

func (f *fixture) request(t *testing.T, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, keysPath, nil)
	if form != nil {
		r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, keysPath, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", storage)
	}
	cookie, err := token.SealSSHLoginConfirmation(f.key, f.login)
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(&http.Cookie{Name: "__Host-margit-ssh", Value: cookie})
	return r
}

func (f *fixture) serve(t *testing.T, r *http.Request, want int) string {
	t.Helper()
	w := response{httptest.NewRecorder()}
	requestid.Middleware(NewHandler(f.cfg)).ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("status %d, want %d", w.Code, want)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Content-Security-Policy") != policy {
		t.Fatal("missing page protections")
	}
	if w.Code >= 300 && w.Code < 400 {
		return w.Header().Get("Location")
	}
	return html.UnescapeString(w.Body.String())
}

func (f *fixture) page(t *testing.T, form url.Values, want int) string {
	t.Helper()
	return f.serve(t, f.request(t, form), want)
}

func (f *fixture) registry(t *testing.T) *margitv1.SSHLoginKeys {
	t.Helper()
	reg, _, err := f.cfg.Writer.Reader().Read(t.Context(), sshlogin.Browser)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func upload() url.Values {
	return url.Values{"action": {add}, "public_key": {public}, "proof": {strings.ReplaceAll(proof, "\n", "\r\n")}}
}

func fields(page string) url.Values {
	fields := url.Values{}
	for _, m := range regexp.MustCompile(`type="hidden" name="([a-z_]+)" value="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		fields.Add(m[1], m[2])
	}
	return fields
}

func TestSSHPage(t *testing.T) {
	f := setup(t)
	list := f.page(t, nil, 200)

	// The policy allows only the hash of this style.
	if !strings.Contains(list, "<style>"+style+"</style>") {
		t.Error("the template changed the style")
	}
	for _, s := range []string{"ssh-ed25519", "ssh-mldsa44-ed25519", "3072 or 4096", "'margit-ssh-login-v1' '" + storage + "' '" + account + "'", "-n margit-ssh-login"} {
		if !strings.Contains(list, s) {
			t.Errorf("missing help %q", s)
		}
	}
	bad := upload()
	bad.Set("proof", "secret")
	if strings.Contains(f.page(t, bad, 400), "secret") {
		t.Error("echoed proof")
	}
	confirm := f.page(t, upload(), 200)
	addForm := fields(confirm)
	for _, s := range []string{account, f.login.GetSubject(), addForm.Get("fingerprint"), "acme/app:read", until(grant(f.login))} {
		if !strings.Contains(confirm, s) {
			t.Errorf("missing confirmation field %q", s)
		}
	}
	if strings.Contains(confirm, public) || strings.Contains(confirm, "BEGIN SSH") || len(f.registry(t).GetKeys()) != 0 {
		t.Fatal("leaked or committed unconfirmed key")
	}
	if f.page(t, addForm, 303) != keysPath {
		t.Fatal("missing redirect")
	}
	f.page(t, addForm, 409)
	if !proto.Equal(f.registry(t).GetKeys()[0].GetGrant(), grant(f.login)) {
		t.Fatal("wrong grant")
	}
	list = f.page(t, nil, 200)
	if strings.Contains(list, "Renew</button>") {
		t.Error("offered renewal from same sign-in")
	}
	edit := fields(list)
	edit.Set("action", renew)
	f.page(t, edit, 409)
	f.login.SignedInAt = timestamppb.Now()
	f.login.TokenId = ulid.New(time.Now())
	f.login.Scopes = []string{"acme/*:write"}
	confirmation := f.page(t, edit, 200)
	if !strings.Contains(confirmation, "acme/*:write") {
		t.Fatal("missing replacement scopes")
	}
	edit.Set("action", revoke)
	earlier := fields(f.page(t, edit, 200))
	renewal := fields(confirmation)
	f.page(t, renewal, 303)
	f.page(t, earlier, 409)
	if !proto.Equal(f.registry(t).GetKeys()[0].GetGrant(), grant(f.login)) {
		t.Fatal("renewal lost")
	}

	f.login.Scopes = nil
	f.cfg.Signatures = []string{"rsa-sha2-256"}
	list = f.page(t, nil, 200)
	if strings.Contains(list, "Review key") || strings.Contains(list, "Renew</button>") {
		t.Fatal("offered a grant without scopes")
	}
	f.page(t, upload(), 409)
	edit = fields(list)
	edit.Set("action", renew)
	f.page(t, edit, 409)
	edit.Set("action", revoke)
	confirmation = f.page(t, edit, 200)
	if !strings.Contains(confirmation, "acme/*:write") || !strings.Contains(confirmation, "permanently") {
		t.Fatal("missing revocation details")
	}
	f.page(t, fields(confirmation), 303)
	if !strings.Contains(f.page(t, nil, 200), "Permanently revoked") {
		t.Fatal("key still active")
	}
	f.login.Scopes = []string{"acme/app:read"}
	f.cfg.Signatures = []string{"ssh-ed25519"}
	f.page(t, upload(), 409)
}

func TestSSHPageExpiredGrant(t *testing.T) {
	f := setup(t)
	confirm := fields(f.page(t, upload(), 200))
	f.page(t, confirm, 303)
	fingerprint := "<code>" + confirm.Get("fingerprint") + "</code>"
	old := f.backdate(t, time.Now().Add(-9*time.Hour))

	list := f.page(t, nil, 200)
	for _, s := range []string{fingerprint, `<p><span class="tag">Expired</span> <time datetime="` + until(old) + `">`, "Renew</button>"} {
		if !strings.Contains(list, s) {
			t.Errorf("expired grant: missing %q", s)
		}
	}

	edit := fields(list)
	edit.Set("action", renew)
	f.page(t, fields(f.page(t, edit, 200)), 303)
	if !proto.Equal(f.registry(t).GetKeys()[0].GetGrant(), grant(f.login)) {
		t.Error("grant not renewed")
	}
	list = f.page(t, nil, 200)
	for _, s := range []string{fingerprint, `<p>Expires <time datetime="` + until(grant(f.login)) + `">`} {
		if !strings.Contains(list, s) {
			t.Errorf("renewed grant: missing %q", s)
		}
	}
	if strings.Contains(list, ">Expired<") {
		t.Error("renewed grant shown as expired")
	}
}

// until formats a grant's expiry as the page shows it.
func until(g *margitv1.SSHGrant) string {
	return g.GetExpiresAt().AsTime().UTC().Format(time.RFC3339Nano)
}

// backdate moves the only key's grant to an earlier sign-in. It signs the
// registry directly because the writer refuses to store an expired grant.
func (f *fixture) backdate(t *testing.T, signedIn time.Time) *margitv1.SSHGrant {
	t.Helper()
	reg, version, err := f.cfg.Writer.Reader().Read(t.Context(), sshlogin.Browser)
	if err != nil {
		t.Fatal(err)
	}
	reg.Generation++
	g := reg.GetKeys()[0].GetGrant()
	g.TokenId = ulid.New(signedIn)
	g.SignedInAt, g.ExpiresAt = timestamppb.New(signedIn), timestamppb.New(signedIn.Add(8*time.Hour))
	b, err := sshlogin.Encode(t.Context(), signingtest.Signer(), signingtest.Verifier(t, fake.New(nil)), reg.GetDirectoryId(), reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Put(t.Context(), sshlogin.Key, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(version)); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestSSHPageAuthority(t *testing.T) {
	f := setup(t)
	confirm := fields(f.page(t, upload(), 200))
	cfg := f.cfg
	f.cfg.Account = func(context.Context, string, string) (string, error) { return "", nil }
	const hint = "wait 10 seconds and reload"
	if !strings.Contains(f.page(t, nil, 403), hint) || strings.Contains(f.page(t, confirm, 403), hint) {
		t.Error("only a GET refusal should suggest reloading after the account cache expires")
	}
	f.cfg = cfg
	f.cfg.Authz = authz.DenyAll
	f.page(t, confirm, 403)
	f.cfg = cfg
	f.cfg.Signatures = []string{"rsa-sha2-256"}
	f.page(t, confirm, 400)
	f.cfg = cfg
	f.cfg.Account = func(context.Context, string, string) (string, error) {
		return "", errors.New("private account failure")
	}
	if strings.Contains(f.page(t, nil, 503), "private account failure") {
		t.Fatal("echoed internal error")
	}
	f.cfg = cfg
	f.cfg.Revoked = func(_ context.Context, tok *margitv1.AccessToken) (bool, error) {
		return tok.GetSubject() == f.login.GetSubject() && tok.GetId() == f.login.GetTokenId(), nil
	}
	f.page(t, nil, 403)
	f.cfg = cfg
	checked := 0
	f.cfg.Account = func(context.Context, string, string) (string, error) {
		checked++
		if checked > 2 {
			return "", nil
		}
		return account, nil
	}
	f.page(t, confirm, 403)
	f.cfg = cfg
	epoch := f.login.GetEpoch()
	f.login.Epoch = ulid.New(time.Now())
	f.page(t, nil, 403)
	f.login.Epoch = epoch
	confirm.Set("algorithm", "ssh-rsa")
	f.page(t, confirm, 400)
	confirm.Set("algorithm", "ssh-ed25519")
	f.login.TokenId = ulid.New(time.Now())
	f.page(t, confirm, 400)
	if len(f.registry(t).GetKeys()) != 0 {
		t.Fatal("unauthorized change")
	}
	f.page(t, fields(f.page(t, upload(), 200)), 303)
	edit := fields(f.page(t, nil, 200))
	f.login.AccountId = ulid.New(time.Now())
	if strings.Contains(f.page(t, nil, 200), edit.Get("fingerprint")) {
		t.Fatal("listed another owner's key")
	}
	edit.Set("action", revoke)
	f.page(t, edit, 409)
}

func TestSSHPageUnavailable(t *testing.T) {
	f := setup(t)
	var log bytes.Buffer
	f.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	f.cfg.Start = func(http.ResponseWriter, *http.Request) error { return errors.New("private login error") }
	r := f.request(t, nil)
	r.URL.Path = loginPath
	f.serve(t, r, 503)
	const empty = "No keys registered."
	if !strings.Contains(f.page(t, nil, 200), empty) {
		t.Fatal("missing empty list message")
	}
	if err := f.store.Delete(t.Context(), sshlogin.Key); err != nil {
		t.Fatal(err)
	}
	read := f.page(t, nil, 503)
	// Once the first failed read disables the registry, the cached epoch
	// is unavailable on every subsequent request.
	epoch := f.page(t, nil, 503)
	for reason, body := range map[string]string{"registry read": read, "registry epoch": epoch} {
		if !strings.Contains(body, "SSH login keys are unavailable.") || strings.Contains(body, empty) {
			t.Errorf("%s: page must report unavailable keys, not an empty list", reason)
		}
	}
	for _, s := range []string{"sign-in", "registry read", "registry epoch"} {
		if !strings.Contains(log.String(), s) {
			t.Errorf("missing reason %q", s)
		}
	}
	if strings.Contains(log.String(), "private") || strings.Contains(log.String(), f.login.GetSubject()) {
		t.Error("private details in log")
	}
}

type deadlineResponse struct {
	*httptest.ResponseRecorder
	deadline func(time.Time) error
}

func (w deadlineResponse) SetReadDeadline(d time.Time) error { return w.deadline(d) }

func TestSSHFormTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body, peer := net.Pipe()
		defer func() { _ = body.Close() }()
		defer func() { _ = peer.Close() }()
		w := deadlineResponse{httptest.NewRecorder(), body.SetReadDeadline}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, keysPath, body)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		start := time.Now()
		if _, err := readForm(w, r); !errors.Is(err, errForm) || time.Since(start) != 30*time.Second {
			t.Fatalf("stalled body: %v after %v", err, time.Since(start))
		}
	})
}

func TestSSHFormDeadlineUnavailable(t *testing.T) {
	f := setup(t)
	var log bytes.Buffer
	f.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	h := NewHandler(f.cfg)
	for _, clearDeadline := range []bool{false, true} {
		rec := httptest.NewRecorder()
		var w http.ResponseWriter = rec
		if clearDeadline {
			w = deadlineResponse{rec, func(d time.Time) error {
				if d.IsZero() {
					return errors.New("private deadline error")
				}
				return nil
			}}
		}
		log.Reset()
		h.ServeHTTP(w, f.request(t, upload()))
		if rec.Code != 503 || !strings.Contains(log.String(), "read deadline") || strings.Contains(log.String(), "private") {
			t.Errorf("clear deadline %t: got status %d, want 503 and a safe deadline diagnostic", clearDeadline, rec.Code)
		}
	}
}

func TestSSHPageRoutes(t *testing.T) {
	f := setup(t)
	for path, allow := range map[string]string{loginPath: "GET", keysPath: "GET, POST"} {
		w := httptest.NewRecorder()
		NewHandler(f.cfg).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodHead, path, nil))
		if w.Code != 405 || w.Header().Get("Allow") != allow {
			t.Errorf("HEAD %s: got %d with Allow %q, want 405 with %q", path, w.Code, w.Header().Get("Allow"), allow)
		}
	}
	r := f.request(t, nil)
	r.Header.Del("Cookie")
	r.Header.Set("Authorization", "Bearer test")
	if f.serve(t, r, 303) != loginPath {
		t.Fatal("expected login")
	}
	r.URL.Path = loginPath
	if f.serve(t, r, 302) != "https://idp.example/login" {
		t.Fatal("did not start fresh sign-in")
	}
	r.URL.Path = keysPath + "/"
	f.serve(t, r, 404)
	r = f.request(t, upload())
	r.Header.Del("Cookie")
	f.serve(t, r, 400)
	r = f.request(t, upload())
	r.Header.Set("Origin", "https://forge.example.com")
	f.serve(t, r, 403)
	r = f.request(t, upload())
	r.Header.Set("Origin", "null")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	f.serve(t, r, 200)
	r = f.request(t, nil)
	r.URL.RawQuery = "action=add"
	f.serve(t, r, 400)
	r = f.request(t, nil)
	r.Header.Add("Cookie", r.Header.Get("Cookie"))
	f.serve(t, r, 400)
	bad := upload()
	bad.Add("action", revoke)
	f.page(t, bad, 400)
	bad = upload()
	bad.Set("proof", strings.Repeat("a", 64<<10))
	f.page(t, bad, 400)
}

func FuzzSSHForm(f *testing.F) {
	f.Add(upload().Encode())
	f.Add("action=renew&event_id=01JF000000000000000000000A&fingerprint=SHA256%3A" + strings.Repeat("A", 43))
	f.Add("action=add&form_token=x&fingerprint=SHA256%3A" + strings.Repeat("A", 43) + "&rsa_bits=0&algorithm=ssh-ed25519&event_id=")
	f.Fuzz(func(t *testing.T, body string) {
		if len(body) > 64<<10 {
			return
		}
		s, err := parseForm(body)
		if err != nil {
			return
		}
		if s.action == add && s.event != "" || s.action != add && s.event == "" || (s.token == "") != (s.key.Algorithm == "") {
			t.Fatal("inconsistent form")
		}
		if _, err := parseForm(body + "&action=" + s.action); err == nil {
			t.Fatal("accepted duplicate action")
		}
	})
}
