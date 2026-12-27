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

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func mergeTicket(deadline time.Time) *margitv1.MergeTicket {
	return &margitv1.MergeTicket{
		SchemaVersion: 1, Org: "acme", Repo: "app",
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
		OperationId:   "01JF0000000000000000000004",
		ForgeClientId: "web-1",
		Deadline:      timestamppb.New(deadline),
		RequestDigest: bytes.Repeat([]byte{5}, 48),
	}
}

// ticketString returns body with a valid MAC by k, whatever body holds.
func ticketString(tb testing.TB, k Key, body []byte) string {
	tb.Helper()
	return sign(tb, k, body, k.macWith(mergeTicketPrefix, body))
}

func TestMergeTicket(t *testing.T) {
	old, next := key(t, 1), key(t, 2)

	// The longest value of every field still fits the size limit.
	longest := mergeTicket(now.Add(15*time.Minute + 999_999_999))
	longest.Org, longest.Repo = strings.Repeat("o", 39), strings.Repeat("r", 100)
	longest.ForgeClientId = strings.Repeat("c", 64)

	for name, want := range map[string]*margitv1.MergeTicket{
		"usual": mergeTicket(now.Add(15 * time.Minute)), "longest": longest,
	} {
		s, err := SealMergeTicket(old, want, now)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		// A ticket outlives a rotation to the next key while the old one stays.
		got, err := OpenMergeTicket(Keys{old.ID: old, next.ID: next}, s, now)
		if err != nil || !proto.Equal(got, want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
		}
	}
}

func TestMergeTicketDeadline(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		ahead      time.Duration
		seal, open string
	}{
		"long past":           {-time.Hour, "deadline passed", "deadline passed"},
		"now":                 {0, "deadline passed", "deadline passed"},
		"last moment":         {1, "", ""},
		"16 minutes":          {16 * time.Minute, "", ""},
		"over 16 minutes":     {16*time.Minute + 1, "too far ahead", ""},
		"issuer a minute off": {17 * time.Minute, "too far ahead", ""},
		"issuer further off":  {17*time.Minute + 1, "too far ahead", "too far ahead"},
	} {
		mt := mergeTicket(now.Add(tc.ahead))
		s, err := SealMergeTicket(k, mt, now)
		if tc.seal == "" {
			if err != nil {
				t.Errorf("%s: seal: %v", name, err)
			}
		} else if s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.seal) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.seal)
		}

		got, err := OpenMergeTicket(Keys{k.ID: k}, ticketString(t, k, marshal(t, mt)), now)
		if tc.open == "" {
			if err != nil {
				t.Errorf("%s: open: %v", name, err)
			}
		} else if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.open) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.open)
		}
	}
}

// Pods of two releases share these tickets, so this one is built without the
// message types and constants that define the format.
func TestMergeTicketFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	k := key(t, 1)
	want := mergeTicket(now.Add(15*time.Minute + 1000))
	deadline := num(num(nil, 1, uint64(want.GetDeadline().GetSeconds())), 2, uint64(want.GetDeadline().GetNanos()))

	body := str(str(num(nil, 1, 1), 2, "acme"), 3, "app")
	body = str(str(str(body, 4, want.GetRepoId()), 5, want.GetPullRequestId()), 6, want.GetVersionId())
	body = str(str(body, 7, want.GetOperationId()), 8, "web-1")
	body = str(str(body, 9, string(deadline)), 10, strings.Repeat("\x05", 48))
	h := hmac.New(sha512.New384, bytes.Repeat([]byte{1}, 48))
	h.Write([]byte("margit.v1.MergeTicket\x00"))
	h.Write(body)
	mac := str(str(str(nil, 1, "HMAC-SHA-384"), 2, k.ID), 3, string(h.Sum(nil)))
	ticket := encoding.EncodeToString(str(str(nil, 1, string(body)), 2, string(mac)))

	if got, err := OpenMergeTicket(Keys{k.ID: k}, ticket, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

// Both directions refuse a ticket with an invalid field.
func TestMergeTicketFields(t *testing.T) {
	const lower = "01jf0000000000000000000009"
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.MergeTicket)
		want   string
	}{
		"empty":                     {func(mt *margitv1.MergeTicket) { proto.Reset(mt) }, "schema version 0"},
		"schema version":            {func(mt *margitv1.MergeTicket) { mt.SchemaVersion = 2 }, "schema version 2"},
		"unknown field":             {func(mt *margitv1.MergeTicket) { mt.ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in deadline": {func(mt *margitv1.MergeTicket) { mt.GetDeadline().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"no org":                    {func(mt *margitv1.MergeTicket) { mt.Org = "" }, "organization"},
		"invalid org":               {func(mt *margitv1.MergeTicket) { mt.Org = "Acme" }, "organization"},
		"no repo":                   {func(mt *margitv1.MergeTicket) { mt.Repo = "" }, "repository"},
		"every repo":                {func(mt *margitv1.MergeTicket) { mt.Repo = "*" }, "repository"},
		"no repository ID":          {func(mt *margitv1.MergeTicket) { mt.RepoId = "" }, "repository ID"},
		"repository ID":             {func(mt *margitv1.MergeTicket) { mt.RepoId = lower }, "repository ID"},
		"no pull request ID":        {func(mt *margitv1.MergeTicket) { mt.PullRequestId = "" }, "pull request ID"},
		"pull request ID":           {func(mt *margitv1.MergeTicket) { mt.PullRequestId = lower }, "pull request ID"},
		"no version ID":             {func(mt *margitv1.MergeTicket) { mt.VersionId = "" }, "version ID"},
		"version ID":                {func(mt *margitv1.MergeTicket) { mt.VersionId = lower }, "version ID"},
		"no operation ID":           {func(mt *margitv1.MergeTicket) { mt.OperationId = "" }, "operation ID"},
		"operation ID":              {func(mt *margitv1.MergeTicket) { mt.OperationId = lower }, "operation ID"},
		"no forge client ID":        {func(mt *margitv1.MergeTicket) { mt.ForgeClientId = "" }, "forge client ID"},
		"forge client ID":           {func(mt *margitv1.MergeTicket) { mt.ForgeClientId = "Web" }, "forge client ID"},
		"long forge client ID":      {func(mt *margitv1.MergeTicket) { mt.ForgeClientId = strings.Repeat("c", 65) }, "forge client ID"},
		"no request digest":         {func(mt *margitv1.MergeTicket) { mt.RequestDigest = nil }, "request digest"},
		"short request digest":      {func(mt *margitv1.MergeTicket) { mt.RequestDigest = make([]byte, 47) }, "request digest"},
		"long request digest":       {func(mt *margitv1.MergeTicket) { mt.RequestDigest = make([]byte, 49) }, "request digest"},
		"no deadline":               {func(mt *margitv1.MergeTicket) { mt.Deadline = nil }, "deadline"},
		"invalid deadline":          {func(mt *margitv1.MergeTicket) { mt.GetDeadline().Nanos = 1e9 }, "invalid deadline"},
	} {
		mt := mergeTicket(now.Add(15 * time.Minute))
		tc.change(mt)
		if s, err := SealMergeTicket(k, mt, now); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenMergeTicket(Keys{k.ID: k}, ticketString(t, k, marshal(t, mt)), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
	if _, err := SealMergeTicket(k, nil, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("nil: %v, want ErrInvalid", err)
	}
}

func TestOpenMergeTicketRefused(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	valid := mergeTicket(now.Add(15 * time.Minute))
	body := marshal(t, valid)
	good := ticketString(t, k, body)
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

	for name, tc := range map[string]struct{ ticket, want string }{
		"empty":           {"", "algorithm"},
		"not base64":      {"!!!", "base64"},
		"padded":          {good + "=", "base64"},
		"line break":      {good[:10] + "\n" + good[10:], "line break"},
		"carriage return": {good + "\r", "line break"},
		"too large":       {strings.Repeat("A", maxMergeTicket+1), "over 1024 bytes"},
		"not a protobuf":  {encoding.EncodeToString([]byte{0xff}), "proto"},
		"unknown key":     {ticketString(t, other, body), "unknown key ID"},
		"flipped MAC":     {enveloped(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }), "MAC"},
		"short MAC":       {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = s.GetMac().GetValue()[:47] }), "MAC"},
		"no MAC":          {enveloped(func(s *margitv1.SignedToken) { s.Mac = nil }), "algorithm"},
		"algorithm":       {enveloped(func(s *margitv1.SignedToken) { s.Mac.Algorithm = "HMAC-SHA-256" }), "algorithm"},

		"unknown field in envelope": {enveloped(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in MAC":      {enveloped(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"body not a protobuf":       {ticketString(t, k, []byte{0xff}), "proto"},
	} {
		got, err := OpenMergeTicket(Keys{k.ID: k}, tc.ticket, now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	// Another valid value in any field needs another MAC.
	for name, change := range map[string]func(*margitv1.MergeTicket){
		"org":             func(mt *margitv1.MergeTicket) { mt.Org = "other" },
		"repo":            func(mt *margitv1.MergeTicket) { mt.Repo = "other" },
		"repository ID":   func(mt *margitv1.MergeTicket) { mt.RepoId = otherULID },
		"pull request ID": func(mt *margitv1.MergeTicket) { mt.PullRequestId = otherULID },
		"version ID":      func(mt *margitv1.MergeTicket) { mt.VersionId = otherULID },
		"operation ID":    func(mt *margitv1.MergeTicket) { mt.OperationId = otherULID },
		"forge client ID": func(mt *margitv1.MergeTicket) { mt.ForgeClientId = "other" },
		"deadline":        func(mt *margitv1.MergeTicket) { mt.GetDeadline().Seconds++ },
		"request digest":  func(mt *margitv1.MergeTicket) { mt.GetRequestDigest()[0] ^= 1 },
	} {
		mt := proto.CloneOf(valid)
		change(mt)
		ticket := enveloped(func(s *margitv1.SignedToken) { s.Token = marshal(t, mt) })
		if got, err := OpenMergeTicket(Keys{k.ID: k}, ticket, now); got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("changed %s: %v, %v, want a refused MAC", name, got, err)
		}
	}

	zero := Key{ID: k.ID}
	if _, err := SealMergeTicket(zero, valid, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("seal with a zero key: %v, want ErrInvalid", err)
	}
	if _, err := OpenMergeTicket(Keys{k.ID: zero}, ticketString(t, zero, body), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("open with a zero key: %v, want ErrInvalid", err)
	}
}

// No other reader of the token keys accepts a ticket, and OpenMergeTicket
// accepts no MAC of another domain.
func TestMergeTicketNotInterchangeable(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	mt := mergeTicket(now.Add(15 * time.Minute))
	s, err := SealMergeTicket(k, mt, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]func() error{
		"access token":   func() error { _, err := Verify(keys, Prefix+s, now); return err },
		"login":          func() error { _, err := OpenLogin(keys, s, now); return err },
		"approval login": func() error { _, err := OpenApprovalLogin(keys, s, now); return err },
		"merge login":    func() error { _, err := OpenMergeLogin(keys, s, now); return err },
		"confirmation":   func() error { _, err := OpenConfirmation(keys, s, now); return err },
		"observation":    func() error { _, err := OpenObservation(keys, obsRepo, obsID, obsMarker, raw); return err },
	} {
		if err := open(); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("as %s: %v, want a refused MAC", name, err)
		}
	}

	body := marshal(t, mt)
	for _, prefix := range []string{macPrefix, loginPrefix, confirmationPrefix, sessionPrefix, observationPrefix} {
		if _, err := OpenMergeTicket(keys, sign(t, k, body, k.macWith(prefix, body)), now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "MAC") {
			t.Errorf("MAC of %q: %v, want a refused MAC", prefix, err)
		}
	}
}

// FuzzOpenMergeTicket opens each input as a ticket, and as the body of a ticket
// with a valid MAC, which no input could reach otherwise.
func FuzzOpenMergeTicket(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s, err := SealMergeTicket(k, mergeTicket(now.Add(15*time.Minute)), now)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s)
	f.Add("")
	for _, mt := range []*margitv1.MergeTicket{
		mergeTicket(now.Add(15 * time.Minute)), mergeTicket(now), mergeTicket(now.Add(time.Hour)), {SchemaVersion: 1}, {SchemaVersion: 2},
	} {
		f.Add(string(marshal(f, mt)))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, ticket := range []string{s, ticketString(t, k, []byte(s))} {
			mt, err := OpenMergeTicket(Keys{k.ID: k}, ticket, now)
			if err != nil {
				if mt != nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("got %v, %v, want ErrInvalid alone", mt, err)
				}
				continue
			}

			// Whatever opens could have been sealed by a pod whose clock runs
			// MaxSkew ahead, and stays the same.
			at := now
			if mt.GetDeadline().AsTime().After(now.Add(MaxMergeDeadline)) {
				at = now.Add(MaxSkew)
			}
			again, err := SealMergeTicket(k, mt, at)
			if err != nil {
				t.Fatalf("opened %v, which SealMergeTicket refuses: %v", mt, err)
			}
			if got, err := OpenMergeTicket(Keys{k.ID: k}, again, now); err != nil || !proto.Equal(got, mt) {
				t.Fatalf("got %v, %v, want %v", got, err, mt)
			}
		}
	})
}
