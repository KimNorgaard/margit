package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// confirmation returns a valid confirmation issued at issued, to the millisecond.
func confirmation(issued time.Time) *margitv1.ReviewConfirmation {
	id := ulid.New(issued)
	return &margitv1.ReviewConfirmation{
		SchemaVersion: 1, Org: "acme", Repo: "app",
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
		OperationId:   "01JF0000000000000000000004",

		LatestWithdrawalSeq: 7,
		Subject:             authn.HumanSubject("https://idp.example", "alice"),
		TokenId:             id,
		IssuedAt:            timestamppb.New(ulid.Time(id)),
		FormToken:           encoding.EncodeToString(bytes.Repeat([]byte{5}, 32)),
		Scope:               "acme/app:write",
	}
}

// confirmationCookie returns body with a valid MAC by k, whatever body holds.
func confirmationCookie(tb testing.TB, k Key, body []byte) string {
	tb.Helper()
	return sign(tb, k, body, k.macWith(confirmationPrefix, body))
}

func TestConfirmation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	first := confirmation(now)
	first.LatestWithdrawalSeq = 0

	// The longest value of every field still fits the size limit.
	longest := confirmation(now)
	longest.Org, longest.Repo = strings.Repeat("o", 39), strings.Repeat("r", 100)
	longest.Scope = longest.GetOrg() + "/" + longest.GetRepo() + ":write"
	longest.LatestWithdrawalSeq = math.MaxUint64
	longest.Subject = authn.HumanSubject("https://idp.example", strings.Repeat("s", 255))

	for name, want := range map[string]*margitv1.ReviewConfirmation{
		"later approval": confirmation(now), "no withdrawal": first, "longest": longest,
	} {
		s, err := SealConfirmation(old, want)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		// A confirmation outlives a rotation to the next key while the old one stays.
		got, err := OpenConfirmation(Keys{old.ID: old, next.ID: next}, s, now)
		if err != nil || !proto.Equal(got, want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
		}
	}
}

func TestConfirmationTime(t *testing.T) {
	k := key(t, 1)
	rc := confirmation(now)
	s, err := SealConfirmation(k, rc)
	if err != nil {
		t.Fatal(err)
	}
	issued := rc.GetIssuedAt().AsTime()
	for name, tc := range map[string]struct {
		at   time.Time
		want string
	}{
		"issued":              {issued, ""},
		"last moment":         {issued.Add(30*time.Minute - 1), ""},
		"expired":             {issued.Add(30 * time.Minute), "expired"},
		"issuer a minute off": {issued.Add(-time.Minute), ""},
		"issuer further off":  {issued.Add(-time.Minute - 1), "in the future"},
	} {
		got, err := OpenConfirmation(Keys{k.ID: k}, s, tc.at)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		} else if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

// Pods of two releases share these cookies, so this one is built without the
// message types and constants that define the format.
func TestConfirmationFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	k := key(t, 1)
	want := confirmation(now)
	issued := num(num(nil, 1, uint64(want.GetIssuedAt().GetSeconds())), 2, uint64(want.GetIssuedAt().GetNanos()))

	body := str(str(num(nil, 1, 1), 2, "acme"), 3, "app")
	body = str(str(str(body, 4, want.GetRepoId()), 5, want.GetPullRequestId()), 6, want.GetVersionId())
	body = str(num(str(body, 7, want.GetOperationId()), 8, 7), 9, want.GetSubject())
	body = str(str(body, 10, want.GetTokenId()), 11, string(issued))
	body = str(str(body, 12, want.GetFormToken()), 13, "acme/app:write")
	h := hmac.New(sha512.New384, bytes.Repeat([]byte{1}, 48))
	h.Write([]byte("margit.v1.ReviewConfirmation\x00"))
	h.Write(body)
	mac := str(str(str(nil, 1, "HMAC-SHA-384"), 2, k.ID), 3, string(h.Sum(nil)))
	cookie := encoding.EncodeToString(str(str(nil, 1, string(body)), 2, string(mac)))

	if got, err := OpenConfirmation(Keys{k.ID: k}, cookie, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

// Both directions refuse a confirmation with an invalid field.
func TestConfirmationFields(t *testing.T) {
	const lower = "01jf0000000000000000000009"
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.ReviewConfirmation)
		want   string
	}{
		"empty":                    {func(rc *margitv1.ReviewConfirmation) { proto.Reset(rc) }, "schema version 0"},
		"schema version":           {func(rc *margitv1.ReviewConfirmation) { rc.SchemaVersion = 2 }, "schema version 2"},
		"unknown field":            {func(rc *margitv1.ReviewConfirmation) { rc.ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in time":    {func(rc *margitv1.ReviewConfirmation) { rc.GetIssuedAt().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"no org":                   {func(rc *margitv1.ReviewConfirmation) { rc.Org, rc.Scope = "", "/app:write" }, "organization"},
		"invalid org":              {func(rc *margitv1.ReviewConfirmation) { rc.Org, rc.Scope = "Acme", "Acme/app:write" }, "organization"},
		"no repo":                  {func(rc *margitv1.ReviewConfirmation) { rc.Repo, rc.Scope = "", "acme/:write" }, "repository"},
		"every repo":               {func(rc *margitv1.ReviewConfirmation) { rc.Repo, rc.Scope = "*", "acme/*:write" }, "repository"},
		"no repository ID":         {func(rc *margitv1.ReviewConfirmation) { rc.RepoId = "" }, "repository ID"},
		"repository ID":            {func(rc *margitv1.ReviewConfirmation) { rc.RepoId = lower }, "repository ID"},
		"no pull request ID":       {func(rc *margitv1.ReviewConfirmation) { rc.PullRequestId = "" }, "pull request ID"},
		"pull request ID":          {func(rc *margitv1.ReviewConfirmation) { rc.PullRequestId = lower }, "pull request ID"},
		"no version ID":            {func(rc *margitv1.ReviewConfirmation) { rc.VersionId = "" }, "version ID"},
		"version ID":               {func(rc *margitv1.ReviewConfirmation) { rc.VersionId = lower }, "version ID"},
		"no operation ID":          {func(rc *margitv1.ReviewConfirmation) { rc.OperationId = "" }, "operation ID"},
		"operation ID":             {func(rc *margitv1.ReviewConfirmation) { rc.OperationId = lower }, "operation ID"},
		"withdrawal at seq 1":      {func(rc *margitv1.ReviewConfirmation) { rc.LatestWithdrawalSeq = 1 }, "seq 1"},
		"no subject":               {func(rc *margitv1.ReviewConfirmation) { rc.Subject = "" }, "subject"},
		"service account":          {func(rc *margitv1.ReviewConfirmation) { rc.Subject = "serviceaccount:flux" }, "subject"},
		"forge":                    {func(rc *margitv1.ReviewConfirmation) { rc.Subject = "forge:web" }, "subject"},
		"long subject":             {func(rc *margitv1.ReviewConfirmation) { rc.Subject = authn.HumanSubject("i", strings.Repeat("s", 256)) }, "subject"},
		"no token ID":              {func(rc *margitv1.ReviewConfirmation) { rc.TokenId = "" }, "token ID"},
		"token ID":                 {func(rc *margitv1.ReviewConfirmation) { rc.TokenId = strings.ToLower(rc.GetTokenId()) }, "token ID"},
		"no issue time":            {func(rc *margitv1.ReviewConfirmation) { rc.IssuedAt = nil }, "issue time"},
		"another issue time":       {func(rc *margitv1.ReviewConfirmation) { rc.IssuedAt.Nanos++ }, "issue time"},
		"invalid issue time":       {func(rc *margitv1.ReviewConfirmation) { rc.IssuedAt.Seconds--; rc.IssuedAt.Nanos += 1e9 }, "issue time"},
		"no form token":            {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = "" }, "form token"},
		"short form token":         {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = encoding.EncodeToString(make([]byte, 31)) }, "form token"},
		"long form token":          {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = encoding.EncodeToString(make([]byte, 33)) }, "form token"},
		"form token not base64url": {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = strings.Repeat("+", 43) }, "form token"},
		"form token trailing bits": {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = strings.Repeat("A", 42) + "B" }, "form token"},
		"form token line break":    {func(rc *margitv1.ReviewConfirmation) { rc.FormToken += "\n" }, "form token"},
		"short form token padded":  {func(rc *margitv1.ReviewConfirmation) { rc.FormToken = encoding.EncodeToString(make([]byte, 31)) + "\n" }, "form token"},
		"no scope":                 {func(rc *margitv1.ReviewConfirmation) { rc.Scope = "" }, "scope"},
		"read scope":               {func(rc *margitv1.ReviewConfirmation) { rc.Scope = "acme/app:read" }, "scope"},
		"admin scope":              {func(rc *margitv1.ReviewConfirmation) { rc.Scope = "acme/app:admin" }, "scope"},
		"scope of every repo":      {func(rc *margitv1.ReviewConfirmation) { rc.Scope = "acme/*:write" }, "scope"},
		"scope of another repo":    {func(rc *margitv1.ReviewConfirmation) { rc.Scope = "acme/web:write" }, "scope"},
	} {
		rc := confirmation(now)
		tc.change(rc)
		if s, err := SealConfirmation(k, rc); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenConfirmation(Keys{k.ID: k}, confirmationCookie(t, k, marshal(t, rc)), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	// Protobuf can't encode this subject, so only sealing can see it.
	rc := confirmation(now)
	rc.Subject += "\xff"
	if _, err := SealConfirmation(k, rc); !errors.Is(err, ErrInvalid) {
		t.Errorf("subject that isn't UTF-8: %v, want ErrInvalid", err)
	}
	if _, err := SealConfirmation(k, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("nil: %v, want ErrInvalid", err)
	}
}

func TestOpenConfirmationRefused(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	body := marshal(t, confirmation(now))
	good := confirmationCookie(t, k, body)
	enveloped := func(f func(*margitv1.SignedToken)) string {
		raw, err := encoding.DecodeString(good)
		if err != nil {
			t.Fatal(err)
		}
		var signed margitv1.SignedToken
		if err := proto.Unmarshal(raw, &signed); err != nil {
			t.Fatal(err)
		}
		f(&signed)
		return encoding.EncodeToString(marshal(t, &signed))
	}

	for name, tc := range map[string]struct{ cookie, want string }{
		"empty":            {"", "algorithm"},
		"not base64":       {"!!!", "base64"},
		"padded":           {good + "=", "base64"},
		"line break":       {good[:10] + "\n" + good[10:], "line break"},
		"carriage return":  {good + "\r", "line break"},
		"too large":        {good + strings.Repeat("A", maxConfirmation), "over 2048 bytes"},
		"not a protobuf":   {encoding.EncodeToString([]byte{0xff}), "proto"},
		"unknown key":      {confirmationCookie(t, other, body), "unknown key ID"},
		"flipped MAC":      {enveloped(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }), "MAC"},
		"short MAC":        {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = s.GetMac().GetValue()[:47] }), "MAC"},
		"no MAC":           {enveloped(func(s *margitv1.SignedToken) { s.Mac = nil }), "algorithm"},
		"algorithm":        {enveloped(func(s *margitv1.SignedToken) { s.Mac.Algorithm = "HMAC-SHA-256" }), "algorithm"},
		"access token MAC": {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.mac(body) }), "MAC"},
		"login state MAC":  {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.macWith(loginPrefix, body) }), "MAC"},
		"session MAC":      {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.macWith(sessionPrefix, body) }), "MAC"},
		"observation MAC":  {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.macWith(observationPrefix, body) }), "MAC"},
		"changed body": {enveloped(func(s *margitv1.SignedToken) {
			rc := confirmation(now)
			rc.VersionId = otherULID
			s.Token = marshal(t, rc)
		}), "MAC"},
		"unknown field in envelope": {enveloped(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in MAC":      {enveloped(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"body not a protobuf":       {confirmationCookie(t, k, []byte{0xff}), "proto"},
	} {
		got, err := OpenConfirmation(Keys{k.ID: k}, tc.cookie, now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	zero := Key{ID: k.ID}
	if _, err := SealConfirmation(zero, confirmation(now)); !errors.Is(err, ErrInvalid) {
		t.Errorf("seal with a zero key: %v, want ErrInvalid", err)
	}
	if _, err := OpenConfirmation(Keys{k.ID: zero}, confirmationCookie(t, zero, body), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("open with a zero key: %v, want ErrInvalid", err)
	}
}

// No other reader of the token keys accepts a confirmation, and OpenConfirmation
// accepts nothing that they do.
func TestConfirmationNotInterchangeable(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	s, err := SealConfirmation(k, confirmation(now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(keys, Prefix+s, now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
		t.Errorf("as an access token: %v, want a refused MAC", err)
	}
	if _, err := OpenLogin(keys, s, now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
		t.Errorf("as a login state: %v, want a refused MAC", err)
	}

	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := SealLogin(k, login(now.Add(LoginLifetime)))
	if err != nil {
		t.Fatal(err)
	}
	for name, cookie := range map[string]string{"access token": strings.TrimPrefix(tok, Prefix), "login state": ls} {
		if _, err := OpenConfirmation(keys, cookie, now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("%s: %v, want a refused MAC", name, err)
		}
	}
}

// FuzzOpenConfirmation opens each input as a cookie, and as the confirmation of
// a cookie with a valid MAC, which no input could reach otherwise.
func FuzzOpenConfirmation(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s, err := SealConfirmation(k, confirmation(now))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s)
	f.Add("")
	for _, rc := range []*margitv1.ReviewConfirmation{
		confirmation(now), confirmation(now.Add(-time.Hour)), confirmation(now.Add(time.Hour)), {SchemaVersion: 1}, {SchemaVersion: 2},
	} {
		f.Add(string(marshal(f, rc)))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, cookie := range []string{s, confirmationCookie(t, k, []byte(s))} {
			rc, err := OpenConfirmation(Keys{k.ID: k}, cookie, now)
			if err != nil {
				if rc != nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("got %v, %v, want ErrInvalid alone", rc, err)
				}
				continue
			}

			// Whatever opens can be sealed again and stays the same.
			again, err := SealConfirmation(k, rc)
			if err != nil {
				t.Fatalf("opened %v, which SealConfirmation refuses: %v", rc, err)
			}
			if got, err := OpenConfirmation(Keys{k.ID: k}, again, now); err != nil || !proto.Equal(got, rc) {
				t.Fatalf("got %v, %v, want %v", got, err, rc)
			}
		}
	})
}
