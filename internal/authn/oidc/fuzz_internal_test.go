package oidc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// FuzzExactSubject checks that the subject is the string named exactly sub, or
// empty, whatever other members the claims hold.
func FuzzExactSubject(f *testing.F) {
	for _, s := range []string{
		`{"sub":"alice"}`,
		`{"sub":"alice","SUB":"mallory"}`,
		`{"SUB":"mallory","sub":"alice"}`,
		`{"sub":"alice","\u017fub":"mallory"}`,
		`{"SUB":"mallory"}`,
		`{"sub":"","SUB":"mallory"}`,
		`{"sub":null}`,
		`{"sub":1}`,
		`{"sub":"alice","sub":"bob"}`,
		`{}`,
		`null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var all map[string]json.RawMessage
		var values map[string]any
		if json.Unmarshal(b, &all) != nil || json.Unmarshal(b, &values) != nil {
			return
		}
		want, ok := values["sub"].(string)
		if !ok {
			want = ""
		}
		if got := exactSubject(all); got != want {
			t.Fatalf("subject %q, want %q", got, want)
		}
	})
}

func TestExactIssuedAt(t *testing.T) {
	const s = 1760000000
	zeros := strings.Repeat("0", 1000)
	for _, tt := range []struct {
		in string
		// issued is in seconds, and ceil is nsec after it.
		issued, nsec int64
	}{
		{`1760000000`, s, 0},
		{`"1760000000"`, s, 0},
		{`1760000000.9`, s, 900000000},
		{`1760000000.000000001`, s, 1},
		{`1760000000.999999999`, s, 999999999},
		{`"1760000000.999999999"`, s, 999999999},
		{`1760000000999999999e-9`, s, 999999999},
		{`1.760000000999999999e9`, s, 999999999},
		{`1.76E+9`, s, 0},
		{`176e0000007`, s, 0},
		{`0`, 0, 0},
		{`-0`, 0, 0},
		{`0e99999999999999999999`, 0, 0},
		{`-1.5`, -1, -500000000},
		{`-1.0000000001`, -1, 0},
		{`999999999999999999.9`, 999999999999999999, 900000000},

		// Digits past the ninth round ceil up.
		{`1760000000.0000000001`, s, 1},
		{`1760000000.0000000010`, s, 1},
		{`1760000000.0000000011`, s, 2},
		{`1760000000.9999999999`, s, 1000000000},
		{`1760000000.` + zeros + `1`, s, 1},
		{`1e-256`, 0, 1},
		{`1e-257`, 0, 1},
		{`1e-999999999`, 0, 1},
		{`1e-99999999999999999999`, 0, 1},

		// A long number or a large exponent can still name a current time.
		{`1760000000.` + zeros[:117], s, 0},
		{`1760000000.` + zeros[:118], s, 0},
		{`1760000000.` + zeros, s, 0},
		{`1760000000` + zeros + `e-1000`, s, 0},
		{`0.` + zeros + `1760000000e1010`, s, 0},
		{`0.` + zeros + `17600000005e1010`, s, 500000000},
	} {
		issued, ceil := exactIssuedAt(map[string]json.RawMessage{"iat": json.RawMessage(tt.in)})
		if !issued.Equal(time.Unix(tt.issued, 0)) || !ceil.Equal(time.Unix(tt.issued, tt.nsec)) {
			t.Errorf("%s: %v and %v, want %v and %v", tt.in, issued, ceil, time.Unix(tt.issued, 0), time.Unix(tt.issued, tt.nsec))
		}
	}
	for _, in := range []string{
		``, `null`, `true`, `{}`, `[1760000000]`, `""`, `"x"`, `" 1760000000"`, `"0x10"`, `"1/2"`,
		`1000000000000000000`, `-1000000000000000000`, `9223372036854775808`,
		`1e18`, `1e256`, `1e257`, `1e999999999`, `1e99999999999999999999`, `-1e99999999999999999999`,
	} {
		if issued, ceil := exactIssuedAt(map[string]json.RawMessage{"iat": json.RawMessage(in)}); !issued.IsZero() || !ceil.IsZero() {
			t.Errorf("%s: %v and %v, want the zero time", in, issued, ceil)
		}
	}
}

// wantIssuedAt returns whole seconds and both nanosecond bounds of a JSON
// number n. It uses rational arithmetic, which parseSeconds avoids. An exponent
// further from zero than its limit gives the same times as the limit.
func wantIssuedAt(t *testing.T, n string) (issued, floor, ceil time.Time) {
	t.Helper()
	mantissa, exponent := n, "0"
	if i := strings.IndexAny(n, "eE"); i >= 0 {
		mantissa, exponent = n[:i], n[i+1:]
	}
	exp, err := strconv.Atoi(exponent)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		t.Fatal(err)
	}
	limit := len(n) + 50
	r, ok := new(big.Rat).SetString(mantissa + "e" + strconv.Itoa(min(max(exp, -limit), limit)))
	if !ok {
		t.Fatalf("%s isn't a number", n)
	}
	sec := new(big.Int).Quo(r.Num(), r.Denom())
	if sec.CmpAbs(big.NewInt(1e18)) >= 0 {
		return time.Time{}, time.Time{}, time.Time{}
	}

	// DivMod rounds down for a positive divisor.
	r.Mul(r, big.NewRat(1e9, 1))
	nanos, rest := new(big.Int).DivMod(r.Num(), r.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		nanos.Add(nanos, big.NewInt(1))
	}
	whole, nsec := new(big.Int).DivMod(nanos, big.NewInt(1e9), new(big.Int))
	ceil = time.Unix(whole.Int64(), nsec.Int64())
	floor = ceil
	if rest.Sign() > 0 {
		floor = floor.Add(-time.Nanosecond)
	}
	return time.Unix(sec.Int64(), 0), floor, ceil
}

// FuzzExactIssuedAt checks that the issue time is the number named exactly iat,
// without its fraction and rounded up to a nanosecond, or the zero time.
func FuzzExactIssuedAt(f *testing.F) {
	zeros := strings.Repeat("0", 300)
	for _, s := range []string{
		`{"iat":1760000000}`,
		`{"iat":"1760000000"}`,
		`{"iat":1760000000.999999999}`,
		`{"iat":"1760000000.999999999"}`,
		`{"iat":1760000000999999999e-9}`,
		`{"iat":1.76E+9}`,
		`{"iat":-1.5e1}`,
		`{"iat":1e-256}`,
		`{"iat":1e256}`,
		`{"iat":0e256}`,
		`{"iat":1760000000,"IAT":1}`,
		`{"IAT":1760000000}`,
		`{"iat":-0.5}`,
		`{"iat":9223372036854775808}`,
		`{"iat":1e999999999}`,
		`{"iat":1e-999999999}`,
		`{"iat":1e99999999999999999999}`,
		`{"iat":-1e99999999999999999999}`,
		`{"iat":0e99999999999999999999}`,
		`{"iat":999999999999999999.9999999999}`,
		`{"iat":-1.0000000001}`,
		`{"iat":1760000000.0000000001}`,
		`{"iat":1760000000.9999999999}`,
		`{"iat":1760000000.` + zeros[:118] + `}`,
		`{"iat":1760000000.` + zeros + `1}`,
		`{"iat":1760000000` + zeros + `e-300}`,
		`{"iat":0.` + zeros + `1760000000e310}`,
		`{"iat":""}`,
		`{"iat":null}`,
		`{}`,
		`null`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var all map[string]json.RawMessage
		if json.Unmarshal(b, &all) != nil {
			return
		}
		issued, ceil := exactIssuedAt(all)
		var n json.Number
		if err := json.Unmarshal(all["iat"], &n); err != nil || n == "" {
			if !issued.IsZero() || !ceil.IsZero() {
				t.Fatalf("accepted %s as %v and %v", all["iat"], issued, ceil)
			}
			return
		}

		// The rational arithmetic of wantIssuedAt is slow on long numbers.
		if len(n) > 4096 {
			return
		}
		if wantIssued, _, wantCeil := wantIssuedAt(t, n.String()); !issued.Equal(wantIssued) || !ceil.Equal(wantCeil) {
			t.Fatalf("%s: %v and %v, want %v and %v", n, issued, ceil, wantIssued, wantCeil)
		}
	})
}

// FuzzSSHAuthTime checks both limits on auth_time and the time that starts
// the grant, including fractions between adjacent nanoseconds.
func FuzzSSHAuthTime(f *testing.F) {
	start, arrival := time.Unix(1760000060, 1), time.Unix(1760000120, 123456789)
	for _, s := range []string{
		`1760000000.0000000009`, `1760000000.000000001`, `1760000000.0000000019`,
		`17600001199999999999e-10`, `1760000120.123456789`, `1760000120.123456790`,
		`1760000180.123456789`, `1760000180.1234567891`, `1.760000010E+9`,
		`1760000060` + strings.Repeat("0", 300) + `e-300`,
		`1e99999999999999999999`, `1e-99999999999999999999`, `-1`, `"1760000060"`, `null`, `[]`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var raw json.RawMessage
		if json.Unmarshal(b, &raw) != nil || len(raw) > 4096 {
			return
		}
		var want time.Time
		if raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9' {
			_, floor, ceil := wantIssuedAt(t, string(raw))
			if !floor.Before(start.Add(-time.Minute)) && !ceil.After(arrival.Add(time.Minute)) {
				want = floor
				if want.After(arrival) {
					want = arrival
				}
			}
		}
		got, err := signedInAt(raw, start, arrival)
		if !got.Equal(want) || errors.Is(err, ErrInvalid) != want.IsZero() {
			t.Fatalf("auth_time %s: %v, %v, want %v", raw, got, err, want)
		}
	})
}

// FuzzParseJWKS checks that a key set either fails or holds at least one key,
// and that no key is empty.
func FuzzParseJWKS(f *testing.F) {
	const ec = `{"kty":"EC","crv":"P-256","kid":"1","use":"sig","alg":"ES256","key_ops":["verify"],"x":"MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4","y":"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM"}`
	f.Add([]byte(`{"keys":[` + ec + `]}`))
	f.Add([]byte(`{"keys":[` + ec + `,{"kty":"oct","alg":"HS256","k":"AA"},{"kty":"new"}]}`))
	f.Add([]byte(`{"keys":[{"kty":"RSA","n":"AQAB","e":"AQAB"}]}`))
	f.Add([]byte(`{"keys":[{"kty":"EC","crv":"P-256","x":"AA","y":"AA"}]}`))
	f.Add([]byte(`{"keys":[1]}`))
	f.Add([]byte(`{"keys":[{"key_ops":1}]}`))
	f.Add([]byte(`{"keys":[]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[`))
	f.Fuzz(func(t *testing.T, b []byte) {
		keys, err := parseJWKS(b)
		if (err == nil) != (len(keys) > 0) {
			t.Fatalf("%d keys with error %v", len(keys), err)
		}
		for _, k := range keys {
			if k.Key == nil {
				t.Fatalf("accepted the key %+v", k)
			}
		}
	})
}

// FuzzSessionCreateRequest checks every create request that parses against the
// members of its body.
func FuzzSessionCreateRequest(f *testing.F) {
	good := createBody("a.b.c", sessionNonce, b64(9))
	for _, s := range []string{
		good,
		`{"write":true,` + good[1:],
		`{"write":false,` + good[1:],
		`{"write":null,` + good[1:],
		`{"write":"true",` + good[1:],
		`{"write": true ,"write":false,` + good[1:],
		`{"WRITE":true,` + good[1:],
		createBody("", sessionNonce, b64(9)),
		createBody("a.b.c", "", b64(9)),
		createBody("a.b.c", sessionNonce, b64(9)[:42]+"F"),
		good + good,
		`null`,
		``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := parseCreate(b)
		if err != nil {
			if !reflect.DeepEqual(req, createRequest{}) {
				t.Fatalf("%+v with error %v", req, err)
			}
			return
		}
		want := map[string]any{"id_token": req.idToken, "nonce": req.nonce, "digest": base64.RawURLEncoding.EncodeToString(req.digest)}
		got := members(t, b)
		if _, ok := got["write"]; ok || req.write {
			want["write"] = req.write
		}
		if !reflect.DeepEqual(got, want) || req.idToken == "" || req.nonce == "" || len(req.digest) != secretLen {
			t.Fatalf("%q parsed as %+v", b, req)
		}
	})
}

// FuzzSessionWriteAccessRequest checks every write access request that parses
// against the members of its body.
func FuzzSessionWriteAccessRequest(f *testing.F) {
	good := writeAccessBody(sessionULID, b64(9), "acme", "app")
	for _, s := range []string{
		good,
		`{"write":true,` + good[1:],
		`{"org":"other",` + good[1:],
		writeAccessBody("x", b64(9), "acme", "app"),
		writeAccessBody(sessionULID, "", "acme", "app"),
		writeAccessBody(sessionULID, b64(9), "../acme", "app"),
		writeAccessBody(sessionULID, b64(9), "acme", "app.git"),
		writeAccessBody(sessionULID, b64(9), "acme", "*"),
		`{"id":null,"digest":null,"org":null,"repo":null}`,
		`null`,
		``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := parseWriteAccess(b)
		if err != nil {
			if !reflect.DeepEqual(req, writeAccessRequest{}) {
				t.Fatalf("%+v with error %v", req, err)
			}
			return
		}
		want := map[string]any{"id": req.id, "digest": base64.RawURLEncoding.EncodeToString(req.digest), "org": req.org, "repo": req.repo}
		if !reflect.DeepEqual(members(t, b), want) || !ulid.Valid(req.id) || len(req.digest) != secretLen ||
			names.CheckOrg(req.org) != nil || names.CheckRepo(req.repo) != nil {
			t.Fatalf("%q parsed as %+v", b, req)
		}
	})
}

// FuzzSessionActiveAccountsRequest checks every active accounts request that
// parses against the members of its body.
func FuzzSessionActiveAccountsRequest(f *testing.F) {
	good := activeBody(accountULID, sessionULID)
	for _, s := range []string{
		good,
		activeBody(),
		activeBody(accountULID, accountULID),
		activeBody("x"),
		activeBody(accountULIDs(maxAccountIDs + 1)...),
		`{"account_ids":null,` + writeAccessBody(sessionULID, b64(9), "acme", "app")[1:],
		`{"account_ids":[null],` + writeAccessBody(sessionULID, b64(9), "acme", "app")[1:],
		`{"account_ids":[],` + good[1:],
		writeAccessBody(sessionULID, b64(9), "acme", "app"),
		`null`,
		``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := parseActiveAccounts(b)
		if err != nil {
			if !reflect.DeepEqual(req, activeAccountsRequest{}) {
				t.Fatalf("%+v with error %v", req, err)
			}
			return
		}
		ids, seen := []any{}, map[string]bool{}
		for _, id := range req.accountIDs {
			if !ulid.Valid(id) || seen[id] {
				t.Fatalf("%q parsed with account %q", b, id)
			}
			ids, seen[id] = append(ids, id), true
		}
		want := map[string]any{"id": req.id, "digest": base64.RawURLEncoding.EncodeToString(req.digest), "org": req.org, "repo": req.repo, "account_ids": ids}
		if !reflect.DeepEqual(members(t, b), want) || len(ids) > maxAccountIDs || !ulid.Valid(req.id) || len(req.digest) != secretLen ||
			names.CheckOrg(req.org) != nil || names.CheckRepo(req.repo) != nil {
			t.Fatalf("%q parsed as %+v", b, req)
		}
	})
}

// FuzzSessionRegisterRequest checks every registration that parses against the
// members of its body.
func FuzzSessionRegisterRequest(f *testing.F) {
	for _, s := range []string{
		openBody,
		versionBody,
		`{"account_id":"` + accountULID + `",` + versionBody[1:],
		`{"author_account_id":"` + accountULID + `",` + versionBody[1:],
		strings.Replace(versionBody, accountULID, "x", 1),
		strings.Replace(versionBody, `"s"`, "null", 1),
		strings.Replace(openBody, "cmVmcy9oZWFkcy9kZXY=", "cmVmcy9oZWFkcy9kZXY", 1),
		strings.Replace(openBody, `"cmVmcy9oZWFkcy9kZXY="`, "null", 1),
		`null`,
		``,
	} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	f.Fuzz(func(t *testing.T, b []byte, later bool) {
		parse := parseRegisterPullRequest
		if later {
			parse = parseRegisterVersion
		}
		req, err := parse(b)
		if err != nil {
			if !reflect.DeepEqual(req, SessionRegistration{}) {
				t.Fatalf("%+v with error %v", req, err)
			}
			return
		}
		v := req.Values
		want := map[string]any{
			"id": req.ID, "digest": base64.RawURLEncoding.EncodeToString(req.Digest), "org": req.Org, "repo": req.Repo, "account_id": req.AccountID,
			"repository_id": v.RepositoryId, "marker": v.Marker, "pull_request_id": v.PullRequestId, "version_id": v.VersionId,
			"source_oid": v.SourceOid, "target_oid": v.TargetOid, "merge_base": v.MergeBase,
		}
		if !later {
			want["source_ref_raw"], want["target_ref_raw"] = string(v.SourceRefRaw), string(v.TargetRefRaw)
		}

		// The registrar refuses an empty ref or commit, which a missing or null member
		// leaves.
		got := members(t, b)
		for _, name := range []string{"source_ref_raw", "target_ref_raw", "source_oid", "target_oid", "merge_base"} {
			if _, ok := want[name]; ok && got[name] == nil {
				got[name] = ""
			}
		}

		// Several spellings of base64 decode to the same bytes, and only the bytes count.
		for _, name := range []string{"source_ref_raw", "target_ref_raw"} {
			if raw, ok := got[name].(string); ok {
				ref, err := base64.StdEncoding.DecodeString(raw)
				if err != nil {
					t.Fatalf("%q parsed with %s: %v", b, name, err)
				}
				got[name] = string(ref)
			}
		}
		if !reflect.DeepEqual(got, want) || req.Later != later || v.Marker == "" || len(req.Digest) != secretLen ||
			names.CheckOrg(req.Org) != nil || names.CheckRepo(req.Repo) != nil {
			t.Fatalf("%q parsed as %+v", b, req)
		}
		for _, id := range []string{req.ID, req.AccountID, v.RepositoryId, v.PullRequestId, v.VersionId} {
			if !ulid.Valid(id) {
				t.Fatalf("%q parsed with ID %q", b, id)
			}
		}
	})
}

func members(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%q parsed, but isn't an object: %v", b, err)
	}
	return m
}
