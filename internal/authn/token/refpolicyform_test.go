package token

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// refPolicyFormToken builds the MAC input without the reader's code, because
// pods of two releases share the format.
func refPolicyFormToken(tb testing.TB, k Key, cookie string, f RefPolicyForm) string {
	tb.Helper()
	body := cookie + "\x00" + f.Action + "\x00" + f.RepoID + "\x00" + f.Revision + "\x00" + string(f.Request)
	return formToken(tb, k, k.macWith("margit.v1.RefPolicyForm\x00", []byte(body)))
}

func formToken(tb testing.TB, k Key, mac []byte) string {
	tb.Helper()
	return encoding.EncodeToString(marshal(tb, &margitv1.Signature{Algorithm: "HMAC-SHA-384", KeyId: k.ID, Value: mac}))
}

func replaceForm(c *margitv1.RefPolicyConfirmation) RefPolicyForm {
	return RefPolicyForm{
		Action: "replace", RepoID: c.GetRepoId(), Revision: "01JF0000000000000000000003",
		Request: []byte(`{"revision":"01JF0000000000000000000003","rules":[],"ssh_signers_version":1}`),
	}
}

func TestCheckRefPolicyForm(t *testing.T) {
	// Rotation between the callback and the page leaves both keys usable.
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	c := refPolicyConfirmation()
	cookie := refPolicyCookie(t, old, marshal(t, c))
	end := c.GetExpiresAt().AsTime()

	replace := replaceForm(c)
	first, largest := replace, replace
	first.Revision = ""
	largest.Request = make([]byte, 64<<10)
	for name, f := range map[string]RefPolicyForm{
		"preview":         {Action: "preview", RepoID: c.GetRepoId(), Revision: replace.Revision},
		"preview first":   {Action: "preview", RepoID: c.GetRepoId()},
		"replace":         replace,
		"replace first":   first,
		"largest request": largest,
	} {
		value := refPolicyFormToken(t, next, cookie, f)
		if err := CheckRefPolicyForm(keys, cookie, f, value, end.Add(-time.Nanosecond)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err := CheckRefPolicyForm(keys, cookie, f, value, end); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s with an expired cookie: %v, want ErrInvalid", name, err)
		}
		for _, ks := range []Keys{{old.ID: old}, {next.ID: next}} {
			if err := CheckRefPolicyForm(ks, cookie, f, value, now); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s with a retired key: %v, want ErrInvalid", name, err)
			}
		}
	}
}

// Each changed form and cookie is valid on its own, so only the MAC refuses the
// original token.
func TestCheckRefPolicyFormBinding(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	c := refPolicyConfirmation()
	cookie := refPolicyCookie(t, k, marshal(t, c))
	f := replaceForm(c)
	value := refPolicyFormToken(t, k, cookie, f)

	check := func(name, cookie string, f RefPolicyForm) {
		t.Helper()
		if err := CheckRefPolicyForm(keys, cookie, f, refPolicyFormToken(t, k, cookie, f), now); err != nil {
			t.Errorf("changed %s with its own token: %v", name, err)
		}
		if err := CheckRefPolicyForm(keys, cookie, f, value, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("changed %s: %v, want ErrInvalid", name, err)
		}
	}
	for name, change := range map[string]func(*RefPolicyForm){
		"action":         func(f *RefPolicyForm) { f.Action, f.Request = "preview", nil },
		"revision":       func(f *RefPolicyForm) { f.Revision = "01JF0000000000000000000004" },
		"no revision":    func(f *RefPolicyForm) { f.Revision = "" },
		"signer version": func(f *RefPolicyForm) { f.Request = bytes.Replace(f.Request, []byte(":1}"), []byte(":2}"), 1) },
		"request end":    func(f *RefPolicyForm) { f.Request = append(bytes.Clone(f.Request), 0) },
	} {
		other := f
		change(&other)
		check(name, cookie, other)
	}
	for name, change := range map[string]func(*margitv1.RefPolicyConfirmation){
		"account":    func(c *margitv1.RefPolicyConfirmation) { c.AccountId = "01JF0000000000000000000009" },
		"sign-in":    func(c *margitv1.RefPolicyConfirmation) { c.TokenId = ulid.New(now) },
		"repository": func(c *margitv1.RefPolicyConfirmation) { c.RepoId = "01JF0000000000000000000009" },
	} {
		other := proto.CloneOf(c)
		change(other)
		form := f
		form.RepoID = other.GetRepoId()
		check(name, refPolicyCookie(t, k, marshal(t, other)), form)
	}
}

// Every form here has a token with a matching MAC, so only the field checks
// refuse it.
func TestCheckRefPolicyFormFields(t *testing.T) {
	k := key(t, 1)
	c := refPolicyConfirmation()
	cookie := refPolicyCookie(t, k, marshal(t, c))
	for name, change := range map[string]func(*RefPolicyForm){
		"unknown action":       func(f *RefPolicyForm) { f.Action = "replace\x00" },
		"another repository":   func(f *RefPolicyForm) { f.RepoID = "01JF0000000000000000000009" },
		"malformed revision":   func(f *RefPolicyForm) { f.Revision = strings.ToLower(f.Revision) },
		"preview with request": func(f *RefPolicyForm) { f.Action = "preview" },
		"replace without one":  func(f *RefPolicyForm) { f.Request = nil },
		"oversize request":     func(f *RefPolicyForm) { f.Request = make([]byte, 64<<10+1) },
	} {
		f := replaceForm(c)
		change(&f)
		if err := CheckRefPolicyForm(Keys{k.ID: k}, cookie, f, refPolicyFormToken(t, k, cookie, f), now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

func TestCheckRefPolicyFormToken(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	c := refPolicyConfirmation()
	body := marshal(t, c)
	cookie := refPolicyCookie(t, k, body)
	f := replaceForm(c)
	value := refPolicyFormToken(t, k, cookie, f)
	message, err := f.message(keys, cookie, now)
	if err != nil {
		t.Fatal(err)
	}
	altered := func(change func(*margitv1.Signature)) string {
		sig := &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(refPolicyFormPrefix, message)}
		change(sig)
		return encoding.EncodeToString(marshal(t, sig))
	}
	for name, s := range map[string]string{
		"empty":               "",
		"cookie":              cookie,
		"line break":          value + "\r\n",
		"unknown key":         refPolicyFormToken(t, key(t, 2), cookie, f),
		"SSH form domain":     formToken(t, k, k.macWith(sshFormPrefix, message)),
		"confirmation domain": formToken(t, k, k.macWith(refPolicyConfirmationPrefix, message)),
		"access token domain": formToken(t, k, k.mac(message)),
		"flipped MAC":         altered(func(s *margitv1.Signature) { s.GetValue()[0] ^= 1 }),
		"algorithm":           altered(func(s *margitv1.Signature) { s.Algorithm = "HMAC-SHA-256" }),
		"unknown field":       altered(func(s *margitv1.Signature) { s.ProtoReflect().SetUnknown(unknown()) }),
	} {
		if err := CheckRefPolicyForm(keys, cookie, f, s, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}

	// An earlier algorithm field pads the token without changing what it decodes
	// to, so only the length limit refuses the longer one.
	raw, err := encoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{256, 258} {
		pad := strings.Repeat("x", encoding.DecodedLen(size)-len(raw)-2)
		s := encoding.EncodeToString(append(marshal(t, &margitv1.Signature{Algorithm: pad}), raw...))
		if len(s) != size {
			t.Fatalf("built %d bytes, want %d", len(s), size)
		}
		if err := CheckRefPolicyForm(keys, cookie, f, s, now); (err == nil) != (size == 256) {
			t.Errorf("%d-byte token: %v", size, err)
		}
	}

	// A cookie for another purpose fails even with a form token made for it.
	ssh := sign(t, k, body, k.macWith(sshConfirmationPrefix, body))
	if err := CheckRefPolicyForm(keys, ssh, f, refPolicyFormToken(t, k, ssh, f), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("SSH cookie: %v, want ErrInvalid", err)
	}
}

func FuzzCheckRefPolicyForm(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	keys := Keys{k.ID: k}
	// Keep the signed inputs stable across corpus replays.
	c := refPolicyConfirmation()
	c.TokenId = "01JF0000000000000000000004"
	at := ulid.Time(c.GetTokenId())
	c.IssuedAt, c.ExpiresAt = timestamppb.New(at), timestamppb.New(at.Add(10*time.Minute))
	cookie := refPolicyCookie(f, k, marshal(f, c))
	form := replaceForm(c)
	value := refPolicyFormToken(f, k, cookie, form)
	if err := CheckRefPolicyForm(keys, cookie, form, value, at); err != nil {
		f.Fatal(err)
	}
	other := form
	other.Request = append(bytes.Clone(form.Request), ' ')
	f.Add(value)
	f.Add("")
	f.Add(cookie)
	f.Fuzz(func(t *testing.T, s string) {
		if CheckRefPolicyForm(keys, cookie, form, s, at) == nil && CheckRefPolicyForm(keys, cookie, other, s, at) == nil {
			t.Fatal("one token confirmed two requests")
		}
	})
}
