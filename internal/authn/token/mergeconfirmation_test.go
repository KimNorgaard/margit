package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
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

// mergeConfirmation returns a valid confirmation issued at issued, to the
// millisecond, whose deadline is ahead later than that.
func mergeConfirmation(issued time.Time, ahead time.Duration) *margitv1.MergeConfirmation {
	id := ulid.New(issued)
	return &margitv1.MergeConfirmation{
		SchemaVersion: 1,
		MergeTicket:   mergeTicket(ulid.Time(id).Add(ahead)),
		Subject:       authn.HumanSubject("https://idp.example", "alice"),
		TokenId:       id,
		IssuedAt:      timestamppb.New(ulid.Time(id)),
		FormToken:     encoding.EncodeToString(bytes.Repeat([]byte{6}, 32)),
		Scope:         "acme/app:write",
	}
}

// mergeConfirmationCookie returns body with a valid MAC by k, whatever body
// holds.
func mergeConfirmationCookie(tb testing.TB, k Key, body []byte) string {
	tb.Helper()
	return sign(tb, k, body, k.macWith(mergeConfirmationPrefix, body))
}

func TestMergeConfirmation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)

	// The longest value of every field still fits the size limit.
	longest := mergeConfirmation(now, 15*time.Minute+999_999)
	mt := longest.GetMergeTicket()
	mt.Org, mt.Repo = strings.Repeat("o", 39), strings.Repeat("r", 100)
	mt.ForgeClientId = strings.Repeat("c", 64)
	longest.Scope = mt.GetOrg() + "/" + mt.GetRepo() + ":write"
	longest.Subject = authn.HumanSubject("https://idp.example", strings.Repeat("s", 255))

	for name, want := range map[string]*margitv1.MergeConfirmation{
		"usual": mergeConfirmation(now, 15*time.Minute), "longest": longest,
	} {
		s, err := SealMergeConfirmation(old, want)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		// A confirmation outlives a rotation to the next key while the old one stays.
		got, err := OpenMergeConfirmation(Keys{old.ID: old, next.ID: next}, s, now)
		if err != nil || !proto.Equal(got, want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
		}
	}
}

// The deadline alone ends a confirmation, however late the person signed in.
func TestMergeConfirmationTime(t *testing.T) {
	k := key(t, 1)
	for name, ahead := range map[string]time.Duration{"early sign-in": 15 * time.Minute, "late sign-in": time.Minute} {
		mc := mergeConfirmation(now, ahead)
		s, err := SealMergeConfirmation(k, mc)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		issued, deadline := mc.GetIssuedAt().AsTime(), mc.GetMergeTicket().GetDeadline().AsTime()
		for at, tc := range map[string]struct {
			at   time.Time
			want string
		}{
			"issued":              {issued, ""},
			"last moment":         {deadline.Add(-1), ""},
			"deadline":            {deadline, "expired"},
			"after the deadline":  {deadline.Add(1), "expired"},
			"issuer a minute off": {issued.Add(-time.Minute), ""},
			"issuer further off":  {issued.Add(-time.Minute - 1), "in the future"},
		} {
			got, err := OpenMergeConfirmation(Keys{k.ID: k}, s, tc.at)
			if tc.want == "" {
				if err != nil {
					t.Errorf("%s, %s: %v", name, at, err)
				}
			} else if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s, %s: %v, %v, want ErrInvalid with %q", name, at, got, err, tc.want)
			}
		}
	}
}

// Both directions compare the deadline with the issue time.
func TestMergeConfirmationDeadline(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		ahead time.Duration
		want  string
	}{
		"before the issue time": {-1, "deadline passed"},
		"at the issue time":     {0, "deadline passed"},
		"just after":            {1, ""},
		"17 minutes":            {17 * time.Minute, ""},
		"over 17 minutes":       {17*time.Minute + 1, "too far ahead"},
	} {
		mc := mergeConfirmation(now, tc.ahead)
		_, sealErr := SealMergeConfirmation(k, mc)
		_, openErr := OpenMergeConfirmation(Keys{k.ID: k}, mergeConfirmationCookie(t, k, marshal(t, mc)), mc.GetIssuedAt().AsTime())
		for dir, err := range map[string]error{"seal": sealErr, "open": openErr} {
			if tc.want == "" {
				if err != nil {
					t.Errorf("%s: %s: %v", name, dir, err)
				}
			} else if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %s: %v, want ErrInvalid with %q", name, dir, err, tc.want)
			}
		}
	}
}

// Pods of two releases share these cookies, so this one is built without the
// message types and constants that define the format.
func TestMergeConfirmationFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	stamp := func(ts *timestamppb.Timestamp) string {
		return string(num(num(nil, 1, uint64(ts.GetSeconds())), 2, uint64(ts.GetNanos())))
	}
	k := key(t, 1)
	at := now.Truncate(time.Second).Add(5 * time.Millisecond)
	want := mergeConfirmation(at, 15*time.Minute)
	mt := want.GetMergeTicket()

	ticket := str(str(num(nil, 1, 1), 2, "acme"), 3, "app")
	ticket = str(str(str(ticket, 4, mt.GetRepoId()), 5, mt.GetPullRequestId()), 6, mt.GetVersionId())
	ticket = str(str(ticket, 7, mt.GetOperationId()), 8, "web-1")
	ticket = str(str(ticket, 9, stamp(mt.GetDeadline())), 10, strings.Repeat("\x05", 48))
	body := str(str(num(nil, 1, 1), 2, string(ticket)), 3, want.GetSubject())
	body = str(str(body, 4, want.GetTokenId()), 5, stamp(want.GetIssuedAt()))
	body = str(str(body, 6, want.GetFormToken()), 7, "acme/app:write")
	h := hmac.New(sha512.New384, bytes.Repeat([]byte{1}, 48))
	h.Write([]byte("margit.v1.MergeConfirmation\x00"))
	h.Write(body)
	mac := str(str(str(nil, 1, "HMAC-SHA-384"), 2, k.ID), 3, string(h.Sum(nil)))
	cookie := encoding.EncodeToString(str(str(nil, 1, string(body)), 2, string(mac)))

	if got, err := OpenMergeConfirmation(Keys{k.ID: k}, cookie, at); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

// Both directions refuse a confirmation with an invalid field. The ticket and
// the credential each have one case per rule, because TestMergeTicketFields and
// TestConfirmationFields have the rest.
func TestMergeConfirmationFields(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.MergeConfirmation)
		want   string
	}{
		"empty":                   {func(mc *margitv1.MergeConfirmation) { proto.Reset(mc) }, "schema version 0"},
		"schema version":          {func(mc *margitv1.MergeConfirmation) { mc.SchemaVersion = 2 }, "schema version 2"},
		"unknown field":           {func(mc *margitv1.MergeConfirmation) { mc.ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in time":   {func(mc *margitv1.MergeConfirmation) { mc.GetIssuedAt().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in ticket": {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"no ticket":               {func(mc *margitv1.MergeConfirmation) { mc.MergeTicket, mc.Scope = nil, "/:write" }, "merge ticket: schema version 0"},
		"ticket schema version":   {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().SchemaVersion = 2 }, "merge ticket: schema version 2"},
		"every repo":              {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().Repo, mc.Scope = "*", "acme/*:write" }, "repository"},
		"operation ID":            {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().OperationId = "" }, "operation ID"},
		"forge client ID":         {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().ForgeClientId = "" }, "forge client ID"},
		"request digest":          {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().RequestDigest = nil }, "request digest"},
		"no deadline":             {func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().Deadline = nil }, "deadline"},
		"no subject":              {func(mc *margitv1.MergeConfirmation) { mc.Subject = "" }, "subject"},
		"service account":         {func(mc *margitv1.MergeConfirmation) { mc.Subject = "serviceaccount:flux" }, "subject"},
		"no token ID":             {func(mc *margitv1.MergeConfirmation) { mc.TokenId = "" }, "token ID"},
		"no issue time":           {func(mc *margitv1.MergeConfirmation) { mc.IssuedAt = nil }, "issue time"},
		"another issue time":      {func(mc *margitv1.MergeConfirmation) { mc.IssuedAt.Nanos++ }, "issue time"},
		"no form token":           {func(mc *margitv1.MergeConfirmation) { mc.FormToken = "" }, "form token"},
		"no scope":                {func(mc *margitv1.MergeConfirmation) { mc.Scope = "" }, "scope"},
		"admin scope":             {func(mc *margitv1.MergeConfirmation) { mc.Scope = "acme/app:admin" }, "scope"},
		"scope of another repo":   {func(mc *margitv1.MergeConfirmation) { mc.Scope = "acme/web:write" }, "scope"},
	} {
		mc := mergeConfirmation(now, 15*time.Minute)
		tc.change(mc)
		if s, err := SealMergeConfirmation(k, mc); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenMergeConfirmation(Keys{k.ID: k}, mergeConfirmationCookie(t, k, marshal(t, mc)), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
	if _, err := SealMergeConfirmation(k, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("nil: %v, want ErrInvalid", err)
	}
}

func TestOpenMergeConfirmationRefused(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	valid := mergeConfirmation(now, 15*time.Minute)
	body := marshal(t, valid)
	good := mergeConfirmationCookie(t, k, body)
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
	changed := func(f func(*margitv1.MergeConfirmation)) string {
		return enveloped(func(s *margitv1.SignedToken) {
			mc := proto.CloneOf(valid)
			f(mc)
			s.Token = marshal(t, mc)
		})
	}

	for name, tc := range map[string]struct{ cookie, want string }{
		"empty":           {"", "algorithm"},
		"not base64":      {"!!!", "base64"},
		"padded":          {good + "=", "base64"},
		"line break":      {good[:10] + "\n" + good[10:], "line break"},
		"carriage return": {good + "\r", "line break"},
		"too large":       {strings.Repeat("A", 2049), "over 2048 bytes"},
		"not a protobuf":  {encoding.EncodeToString([]byte{0xff}), "proto"},
		"unknown key":     {mergeConfirmationCookie(t, other, body), "unknown key ID"},
		"flipped MAC":     {enveloped(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }), "MAC"},
		"short MAC":       {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = s.GetMac().GetValue()[:47] }), "MAC"},
		"no MAC":          {enveloped(func(s *margitv1.SignedToken) { s.Mac = nil }), "algorithm"},
		"algorithm":       {enveloped(func(s *margitv1.SignedToken) { s.Mac.Algorithm = "HMAC-SHA-256" }), "algorithm"},

		"unknown field in envelope": {enveloped(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in MAC":      {enveloped(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"body not a protobuf":       {mergeConfirmationCookie(t, k, []byte{0xff}), "proto"},

		"changed ticket":     {changed(func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().VersionId = otherULID }), "MAC"},
		"changed deadline":   {changed(func(mc *margitv1.MergeConfirmation) { mc.GetMergeTicket().GetDeadline().Seconds++ }), "MAC"},
		"changed subject":    {changed(func(mc *margitv1.MergeConfirmation) { mc.Subject += "x" }), "MAC"},
		"changed token ID":   {changed(func(mc *margitv1.MergeConfirmation) { mc.TokenId = otherULID }), "MAC"},
		"changed issue time": {changed(func(mc *margitv1.MergeConfirmation) { mc.GetIssuedAt().Seconds++ }), "MAC"},
		"changed form token": {changed(func(mc *margitv1.MergeConfirmation) { mc.FormToken = encoding.EncodeToString(make([]byte, 32)) }), "MAC"},
		"changed scope":      {changed(func(mc *margitv1.MergeConfirmation) { mc.Scope = "acme/web:write" }), "MAC"},
	} {
		got, err := OpenMergeConfirmation(Keys{k.ID: k}, tc.cookie, now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	zero := Key{ID: k.ID}
	if _, err := SealMergeConfirmation(zero, valid); !errors.Is(err, ErrInvalid) {
		t.Errorf("seal with a zero key: %v, want ErrInvalid", err)
	}
	if _, err := OpenMergeConfirmation(Keys{k.ID: zero}, mergeConfirmationCookie(t, zero, body), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("open with a zero key: %v, want ErrInvalid", err)
	}
}

// No other reader of the token keys accepts a merge confirmation, and
// OpenMergeConfirmation accepts no MAC of another domain.
func TestMergeConfirmationNotInterchangeable(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	mc := mergeConfirmation(now, 15*time.Minute)
	s, err := SealMergeConfirmation(k, mc)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() error{
		"access token":          func() error { _, err := Verify(keys, Prefix+s, now); return err },
		"approval confirmation": func() error { _, err := OpenConfirmation(keys, s, now); return err },
		"observation":           func() error { _, err := OpenObservation(keys, obsRepo, obsID, obsMarker, raw); return err },
	} {
		if err := open(); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("as %s: %v, want a refused MAC", name, err)
		}
	}

	// A merge confirmation can be over the size limit of a login state and a
	// ticket, so these get a short body to reach the MAC.
	short := mergeConfirmationCookie(t, k, []byte{8, 1})
	for name, open := range map[string]func() error{
		"login":          func() error { _, err := OpenLogin(keys, short, now); return err },
		"approval login": func() error { _, err := OpenApprovalLogin(keys, short, now); return err },
		"merge login":    func() error { _, err := OpenMergeLogin(keys, short, now); return err },
		"merge ticket":   func() error { _, err := OpenMergeTicket(keys, short, now); return err },
	} {
		if err := open(); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("as %s: %v, want a refused MAC", name, err)
		}
	}

	body := marshal(t, mc)
	for _, prefix := range []string{macPrefix, loginPrefix, confirmationPrefix, sessionPrefix, observationPrefix, mergeTicketPrefix} {
		if _, err := OpenMergeConfirmation(keys, sign(t, k, body, k.macWith(prefix, body)), now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("MAC of %q: %v, want a refused MAC", prefix, err)
		}
	}
}

// FuzzOpenMergeConfirmation opens each input as a cookie, and as the confirmation
// of a cookie with a valid MAC, which no input could reach otherwise.
func FuzzOpenMergeConfirmation(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s, err := SealMergeConfirmation(k, mergeConfirmation(now, 15*time.Minute))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s)
	f.Add("")
	for _, mc := range []*margitv1.MergeConfirmation{
		mergeConfirmation(now, 15*time.Minute), mergeConfirmation(now.Add(-time.Hour), 15*time.Minute),
		mergeConfirmation(now.Add(time.Hour), 15*time.Minute),
		{SchemaVersion: 1},
		{SchemaVersion: 2},
	} {
		f.Add(string(marshal(f, mc)))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, cookie := range []string{s, mergeConfirmationCookie(t, k, []byte(s))} {
			mc, err := OpenMergeConfirmation(Keys{k.ID: k}, cookie, now)
			if err != nil {
				if mc != nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("got %v, %v, want ErrInvalid alone", mc, err)
				}
				continue
			}

			// Whatever opens can be sealed again and stays the same.
			again, err := SealMergeConfirmation(k, mc)
			if err != nil {
				t.Fatalf("opened %v, which SealMergeConfirmation refuses: %v", mc, err)
			}
			if got, err := OpenMergeConfirmation(Keys{k.ID: k}, again, now); err != nil || !proto.Equal(got, mc) {
				t.Fatalf("got %v, %v, want %v", got, err, mc)
			}
		}
	})
}
