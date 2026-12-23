package profiles_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/profiles"
)

const (
	// The hash is the published SHA-256 test vector for "abc".
	account        = "abc"
	defaultAccount = "user-xj4bnp4pahh6uqkb"
)

func TestDefaultHandle(t *testing.T) {
	if got := profiles.DefaultHandle(account); got != defaultAccount {
		t.Errorf("got %q, want %q", got, defaultAccount)
	}
	if profiles.DefaultHandle("abd") == defaultAccount {
		t.Error("two accounts share a default handle")
	}
}

func TestSelect(t *testing.T) {
	long := strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		claim  string
		format profiles.Format
		claims string
		want   string
	}{
		"off":                     {"", "", `{"email":"kn@netic.dk","email_verified":true,"":"x"}`, defaultAccount},
		"example":                 {"email", profiles.Full, `{"email":"kn@netic.dk","email_verified":true}`, "kn_netic_dk"},
		"email local part":        {"email", profiles.LocalPart, `{"email":"kn@netic.dk","email_verified":true}`, "kn"},
		"email not verified":      {"email", profiles.Full, `{"email":"kn@netic.dk","email_verified":false}`, defaultAccount},
		"email_verified string":   {"email", profiles.Full, `{"email":"kn@netic.dk","email_verified":"true"}`, defaultAccount},
		"email_verified number":   {"email", profiles.Full, `{"email":"kn@netic.dk","email_verified":1}`, defaultAccount},
		"email_verified null":     {"email", profiles.Full, `{"email":"kn@netic.dk","email_verified":null}`, defaultAccount},
		"email_verified missing":  {"email", profiles.Full, `{"email":"kn@netic.dk"}`, defaultAccount},
		"other claim, no email":   {"name", profiles.Full, `{"name":"kn"}`, "kn"},
		"case and runs":           {"name", profiles.Full, `{"name":"Ada  B.-Lovelace_9"}`, "ada_b_lovelace_9"},
		"trimmed":                 {"name", profiles.Full, `{"name":"__ada!\n"}`, "ada"},
		"no @":                    {"name", profiles.LocalPart, `{"name":"ada.l"}`, "ada_l"},
		"two @":                   {"name", profiles.LocalPart, `{"name":"\"a@b\"@example.com"}`, "a_b"},
		"empty local part":        {"name", profiles.LocalPart, `{"name":"@example.com"}`, defaultAccount},
		"missing":                 {"name", profiles.Full, `{}`, defaultAccount},
		"claim name case":         {"name", profiles.Full, `{"Name":"ada"}`, defaultAccount},
		"null":                    {"name", profiles.Full, `{"name":null}`, defaultAccount},
		"list":                    {"name", profiles.Full, `{"name":["ada"]}`, defaultAccount},
		"empty":                   {"name", profiles.Full, `{"name":""}`, defaultAccount},
		"only separators":         {"name", profiles.Full, `{"name":"._-"}`, defaultAccount},
		"not ASCII":               {"name", profiles.Full, `{"name":"kim_nørgaard"}`, defaultAccount},
		"lowers to ASCII":         {"name", profiles.Full, `{"name":"\u212aim"}`, defaultAccount},
		"domain not ASCII":        {"name", profiles.LocalPart, `{"name":"ada@exämple.com"}`, defaultAccount},
		"64 characters":           {"name", profiles.Full, `{"name":"` + long + `"}`, long},
		"65 characters":           {"name", profiles.Full, `{"name":"` + long + `a"}`, defaultAccount},
		"64 after normalization":  {"name", profiles.Full, `{"name":"--` + long + `--"}`, long},
		"built-in admin":          {"name", profiles.Full, `{"name":"Admin"}`, defaultAccount},
		"built-in margit":         {"name", profiles.LocalPart, `{"name":"margit@example.com"}`, defaultAccount},
		"reserved local part":     {"email", profiles.LocalPart, `{"email":"support@example.com","email_verified":true}`, defaultAccount},
		"operator entry":          {"name", profiles.Full, `{"name":"it.support"}`, defaultAccount},
		"part of a reserved name": {"name", profiles.Full, `{"name":"support"}`, "support"},
		"another default handle":  {"name", profiles.Full, `{"name":"` + defaultAccount + `"}`, "user_xj4bnp4pahh6uqkb"},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := profiles.NewHandles(tc.claim, tc.format, []string{"IT-Support", "Support@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			var claims map[string]any
			if err := json.Unmarshal([]byte(tc.claims), &claims); err != nil {
				t.Fatal(err)
			}
			if got := h.Select(account, claims); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewHandlesRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		format   profiles.Format
		reserved []string
	}{
		"no format":               {"", nil},
		"unknown format":          {"Full", nil},
		"empty reserved name":     {profiles.Full, []string{""}},
		"separators only":         {profiles.Full, []string{"ops", "--"}},
		"reserved name not ASCII": {profiles.Full, []string{"drøft"}},
		"reserved name too long":  {profiles.Full, []string{strings.Repeat("a", 65)}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := profiles.NewHandles("name", tc.format, tc.reserved); err == nil {
				t.Error("no error")
			}
		})
	}
}
