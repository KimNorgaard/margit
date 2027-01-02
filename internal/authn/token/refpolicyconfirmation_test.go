package token

import (
	"errors"
	"slices"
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

// refPolicyConfirmation returns a confirmation with the longest names and subject.
func refPolicyConfirmation() *margitv1.RefPolicyConfirmation {
	id := ulid.New(now)
	return &margitv1.RefPolicyConfirmation{
		SchemaVersion: 1,
		Org:           strings.Repeat("o", 39), Repo: strings.Repeat("r", 100),
		RepoId:    "01JF0000000000000000000001",
		Subject:   authn.HumanSubject("https://idp.example", strings.Repeat("a", 255)),
		AccountId: "01JF0000000000000000000002",
		TokenId:   id,
		IssuedAt:  timestamppb.New(ulid.Time(id)),
		ExpiresAt: timestamppb.New(ulid.Time(id).Add(10 * time.Minute)),
	}
}

func refPolicyCookie(tb testing.TB, k Key, body []byte) string {
	tb.Helper()
	return sign(tb, k, body, k.macWith(refPolicyConfirmationPrefix, body))
}

func TestRefPolicyConfirmation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	want := refPolicyConfirmation()
	issued := want.GetIssuedAt().AsTime()
	s := refPolicyCookie(t, old, marshal(t, want))
	for name, tc := range map[string]struct {
		at   time.Time
		want string
	}{
		"over clock skew": {issued.Add(-MaxSkew - 1), "issued in the future"},
		"clock skew":      {issued.Add(-MaxSkew), ""},
		"issued":          {issued, ""},
		"last moment":     {issued.Add(10*time.Minute - 1), ""},
		"expired":         {issued.Add(10 * time.Minute), "expired"},
	} {
		got, err := OpenRefPolicyConfirmation(keys, s, tc.at)
		if tc.want == "" && (err != nil || !proto.Equal(got, want)) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
		}
		if tc.want != "" && (got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

// Pods of two releases share these cookies, so this one is built without the
// message type and constants that define the format.
func TestRefPolicyConfirmationFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	at := func(ts *timestamppb.Timestamp) string {
		b := num(nil, 1, uint64(ts.GetSeconds()))
		if ts.GetNanos() != 0 {
			b = num(b, 2, uint64(ts.GetNanos()))
		}
		return string(b)
	}
	k := key(t, 1)
	want := refPolicyConfirmation()
	body := num(nil, 1, 1)
	for i, v := range []string{
		want.GetOrg(), want.GetRepo(), want.GetRepoId(), want.GetSubject(), want.GetAccountId(), want.GetTokenId(),
		at(want.GetIssuedAt()), at(want.GetExpiresAt()),
	} {
		body = str(body, protowire.Number(i+2), v)
	}
	cookie := sign(t, k, body, k.macWith("margit.v1.RefPolicyConfirmation\x00", body))
	if got, err := OpenRefPolicyConfirmation(Keys{k.ID: k}, cookie, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

func TestRefPolicyConfirmationCookie(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	body := marshal(t, refPolicyConfirmation())
	s := refPolicyCookie(t, k, body)
	envelope := func(change func(*margitv1.SignedToken)) string {
		signed := &margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(refPolicyConfirmationPrefix, body)}}
		change(signed)
		return encoding.EncodeToString(marshal(t, signed))
	}
	for name, tc := range map[string]struct{ cookie, want string }{
		"empty":                     {"", "algorithm"},
		"oversize":                  {strings.Repeat("A", maxConfirmation+1), "cookie length"},
		"line break":                {s[:10] + "\n" + s[10:], "line break"},
		"padding":                   {s + "=", "base64"},
		"unknown key":               {refPolicyCookie(t, key(t, 2), body), "unknown key ID"},
		"login domain":              {sign(t, k, body, k.macWith(loginPrefix, body)), "MAC"},
		"review domain":             {sign(t, k, body, k.macWith(confirmationPrefix, body)), "MAC"},
		"merge domain":              {sign(t, k, body, k.macWith(mergeConfirmationPrefix, body)), "MAC"},
		"SSH domain":                {sign(t, k, body, k.macWith(sshConfirmationPrefix, body)), "MAC"},
		"access token domain":       {sign(t, k, body, k.mac(body)), "MAC"},
		"flipped MAC":               {envelope(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }), "MAC"},
		"algorithm":                 {envelope(func(s *margitv1.SignedToken) { s.GetMac().Algorithm = "HMAC-SHA-256" }), "algorithm"},
		"unknown field in envelope": {envelope(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in MAC":      {envelope(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"truncated message":         {refPolicyCookie(t, k, body[:len(body)-1]), "unexpected EOF"},
	} {
		got, err := OpenRefPolicyConfirmation(keys, tc.cookie, now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	// No other reader takes this cookie.
	_, access := Verify(keys, Prefix+s, now)
	_, login := OpenRefPolicyLogin(keys, refPolicyCookie(t, k, marshal(t, &margitv1.RefPolicyConfirmation{SchemaVersion: 1})), now)
	_, review := OpenConfirmation(keys, s, now)
	_, merge := OpenMergeConfirmation(keys, s, now)
	_, ssh := OpenSSHLoginConfirmation(keys, s, now)
	for name, err := range map[string]error{"access token": access, "login": login, "review": review, "merge": merge, "SSH": ssh} {
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("opened as %s: %v, want a refused MAC", name, err)
		}
	}
}

func TestRefPolicyConfirmationFields(t *testing.T) {
	k := key(t, 1)
	type confirmation = margitv1.RefPolicyConfirmation
	for name, tc := range map[string]struct {
		change func(*confirmation)
		want   string
	}{
		"no schema version":       {func(c *confirmation) { c.SchemaVersion = 0 }, "schema version 0"},
		"next schema version":     {func(c *confirmation) { c.SchemaVersion = 2 }, "schema version 2"},
		"unknown field":           {func(c *confirmation) { c.ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in issue":  {func(c *confirmation) { c.GetIssuedAt().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in expiry": {func(c *confirmation) { c.GetExpiresAt().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"no org":                  {func(c *confirmation) { c.Org = "" }, "organization"},
		"reserved org":            {func(c *confirmation) { c.Org = "api" }, "organization"},
		"no repo":                 {func(c *confirmation) { c.Repo = "" }, `repository ""`},
		"every repo":              {func(c *confirmation) { c.Repo = "*" }, `repository "*"`},
		"no repository ID":        {func(c *confirmation) { c.RepoId = "" }, "repository ID"},
		"lowercase repository ID": {func(c *confirmation) { c.RepoId = strings.ToLower(c.GetRepoId()) }, "repository ID"},
		"no subject":              {func(c *confirmation) { c.Subject = "" }, "subject"},
		"service account":         {func(c *confirmation) { c.Subject = "serviceaccount:flux" }, "subject"},
		"long subject":            {func(c *confirmation) { c.Subject += "a" }, "subject"},
		"no account ID":           {func(c *confirmation) { c.AccountId = "" }, "account ID"},
		"invalid account ID":      {func(c *confirmation) { c.AccountId = "alice" }, "account ID"},
		"no token ID":             {func(c *confirmation) { c.TokenId = "" }, "token ID"},
		"another token ID":        {func(c *confirmation) { c.TokenId = ulid.New(now.Add(time.Second)) }, "issue time"},
		"no issue time":           {func(c *confirmation) { c.IssuedAt = nil }, "issue time"},
		"another issue time":      {func(c *confirmation) { c.GetIssuedAt().Nanos++ }, "issue time"},
		"invalid issue time":      {func(c *confirmation) { c.GetIssuedAt().Seconds--; c.GetIssuedAt().Nanos += 1e9 }, "issue time"},
		"no expiry":               {func(c *confirmation) { c.ExpiresAt = nil }, "expiry"},
		"longer":                  {func(c *confirmation) { c.GetExpiresAt().Nanos++ }, "expiry"},
		"shorter":                 {func(c *confirmation) { c.GetExpiresAt().Seconds-- }, "expiry"},
		"invalid expiry":          {func(c *confirmation) { c.GetExpiresAt().Seconds--; c.GetExpiresAt().Nanos += 1e9 }, "expiry"},
	} {
		c := refPolicyConfirmation()
		tc.change(c)
		got, err := OpenRefPolicyConfirmation(Keys{k.ID: k}, refPolicyCookie(t, k, marshal(t, c)), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

// The low 32 bits of the stored version are version 1. The reader refuses it even
// if a version in range follows.
func TestRefPolicyConfirmationVersionOver32Bits(t *testing.T) {
	k := key(t, 1)
	body := marshal(t, refPolicyConfirmation())
	over := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1<<32+1)
	for name, b := range map[string][]byte{"first": slices.Concat(over, body), "last": slices.Concat(body, over)} {
		got, err := OpenRefPolicyConfirmation(Keys{k.ID: k}, refPolicyCookie(t, k, b), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "schema version 4294967297") {
			t.Errorf("%s: opened %v, %v, want ErrInvalid", name, got, err)
		}
	}
}

// FuzzOpenRefPolicyConfirmation opens each input as a cookie, and as a message
// with a valid MAC, which no input could reach otherwise.
func FuzzOpenRefPolicyConfirmation(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(marshal(f, refPolicyConfirmation()))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, s := range []string{string(data), refPolicyCookie(t, k, data)} {
			c, err := OpenRefPolicyConfirmation(Keys{k.ID: k}, s, now)
			if err != nil {
				if c != nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("got %v, %v, want ErrInvalid", c, err)
				}
				continue
			}
			if left := c.GetExpiresAt().AsTime().Sub(now); left <= 0 || left > RefPolicyConfirmationLifetime+MaxSkew {
				t.Fatalf("accepted a confirmation with %v left", left)
			}
			if got, err := OpenRefPolicyConfirmation(Keys{k.ID: k}, refPolicyCookie(t, k, marshal(t, c)), now); err != nil || !proto.Equal(got, c) {
				t.Fatalf("encoded again: %v, %v, want %v", got, err, c)
			}
		}
	})
}
