package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestVerifyIssuedAt checks that only a claim named exactly iat sets the issue
// time, and that it is read without rounding. It fixes the order of the
// members, as TestVerifySubject does.
func TestVerifyIssuedAt(t *testing.T) {
	p := newIdP(t)
	c := newTestClock()
	v := testVerifier(t, p, c.now)
	now := c.now().Unix()
	oldest, newest := now-int64(maxTokenAge/time.Second), now+int64(maxTokenSkew/time.Second)
	stale := oldest - 1
	check := func(members string, ok bool) {
		t.Helper()
		claims := fmt.Sprintf(`{"iss":%q,"sub":"alice","aud":"forge","exp":%d,"nonce":"n",%s}`, p.URL, now+3600, members)
		raw, err := p.sign(rs256Header, jsontext.Value(claims))
		if err != nil {
			t.Fatal(err)
		}
		checkVerdict(t, members, verifyErr(t.Context(), v, raw), ok)
	}
	for _, tt := range []struct {
		members string
		ok      bool
	}{
		{fmt.Sprintf(`"iat":%d`, now), true},
		{fmt.Sprintf(`"iat":"%d"`, now), true},
		{fmt.Sprintf(`"iat":%d.9`, now), true},
		{fmt.Sprintf(`"iat":%de0`, now), true},
		{fmt.Sprintf(`"iat":%d999999999e-9`, now), true},
		{fmt.Sprintf(`"iat":%d,"IAT":%d`, now, stale), true},
		{fmt.Sprintf(`"IAT":%d,"iat":%d`, stale, now), true},
		{`"name":"alice"`, false},
		{fmt.Sprintf(`"IAT":%d`, now), false},
		{fmt.Sprintf(`"Iat":%d`, now), false},
		{fmt.Sprintf(`"iat":null,"IAT":%d`, now), false},
		{fmt.Sprintf(`"IAT":%d,"iat":null`, now), false},
		{fmt.Sprintf(`"iat":%d,"IAT":%d`, stale, now), false},
		{fmt.Sprintf(`"IAT":%d,"iat":%d`, now, stale), false},

		// go-oidc refuses an IAT that isn't a number or a string that holds one.
		{fmt.Sprintf(`"iat":%d,"IAT":[%d]`, now, now), false},
		{fmt.Sprintf(`"iat":%d,"IAT":true`, now), false},
		{fmt.Sprintf(`"iat":%d,"IAT":"today"`, now), false},

		// Any fraction past the skew limit counts.
		{fmt.Sprintf(`"iat":%d`, newest), true},
		{fmt.Sprintf(`"iat":%d.9999999999`, newest-1), true},
		{fmt.Sprintf(`"iat":%d.0000000001`, newest), false},
		{fmt.Sprintf(`"iat":%d.000000001`, newest), false},
		{fmt.Sprintf(`"iat":%d.999999999`, newest), false},
		{fmt.Sprintf(`"iat":"%d.999999999"`, newest), false},
		{fmt.Sprintf(`"iat":%d999999999e-9`, newest), false},

		// A float64 rounds each of these up to the next second.
		{fmt.Sprintf(`"iat":%d.999999999`, oldest), true},
		{fmt.Sprintf(`"iat":%d.999999999`, stale), false},
		{fmt.Sprintf(`"iat":"%d.999999999"`, stale), false},
		{fmt.Sprintf(`"iat":%d999999999e-9`, stale), false},

		// Neither the length nor the exponent has a limit of its own.
		{fmt.Sprintf(`"iat":%d.%s`, now, strings.Repeat("0", 118)), true},
		{fmt.Sprintf(`"iat":"%d.%s"`, now, strings.Repeat("0", 118)), true},
		{fmt.Sprintf(`"iat":%d%se-300`, now, strings.Repeat("0", 300)), true},
		{fmt.Sprintf(`"iat":0.%s%de310`, strings.Repeat("0", 300), now), true},
		{fmt.Sprintf(`"iat":%d.%s`, newest, strings.Repeat("0", 300)), true},
		{fmt.Sprintf(`"iat":%d.%s1`, newest, strings.Repeat("0", 300)), false},
		{`"iat":1e257`, false},
		{`"iat":1e-257`, false},
	} {
		check(tt.members, tt.ok)
	}

	// The limit keeps the fraction of the forge's clock too.
	c.advance(time.Second / 2)
	check(fmt.Sprintf(`"iat":%d.5`, newest), true)
	check(fmt.Sprintf(`"iat":%d.5000000001`, newest), false)
}

// TestExactIssuedAt has the cases of the test with the same name in
// internal/authn/oidc, because the forge and storage must read iat alike.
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

// wantIssuedAt returns the times that exactIssuedAt must read from the JSON
// number n. It uses rational arithmetic, which exactIssuedAt avoids. An exponent
// further from zero than its limit gives the same times as the limit.
func wantIssuedAt(t *testing.T, n string) (issued, ceil time.Time) {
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
		return time.Time{}, time.Time{}
	}

	// DivMod rounds down for a positive divisor.
	r.Mul(r, big.NewRat(1e9, 1))
	nanos, rest := new(big.Int).DivMod(r.Num(), r.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		nanos.Add(nanos, big.NewInt(1))
	}
	whole, nsec := new(big.Int).DivMod(nanos, big.NewInt(1e9), new(big.Int))
	return time.Unix(sec.Int64(), 0), time.Unix(whole.Int64(), nsec.Int64())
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
		if wantIssued, wantCeil := wantIssuedAt(t, n.String()); !issued.Equal(wantIssued) || !ceil.Equal(wantCeil) {
			t.Fatalf("%s: %v and %v, want %v and %v", n, issued, ceil, wantIssued, wantCeil)
		}
	})
}
