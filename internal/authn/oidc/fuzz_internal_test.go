package oidc

import (
	"encoding/json"
	"testing"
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
