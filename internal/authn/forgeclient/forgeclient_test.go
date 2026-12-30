package forgeclient_test

import (
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/token"
)

const (
	repoA = "01JF0000000000000000000001"
	repoB = "01JF0000000000000000000002"
)

func secret(c byte) []byte { return bytes.Repeat([]byte{c}, 32) }

func encoded(c byte) string { return base64.RawURLEncoding.EncodeToString(secret(c)) }

func digest(c byte) string {
	d := sha512.Sum384(secret(c))
	return hex.EncodeToString(d[:])
}

// entry returns a client of the file. digests and repos are JSON lists without
// their brackets.
func entry(id, digests, repos string) string {
	return fmt.Sprintf(`{"id": %q, "secret_sha384": [%s], "repositories": [%s]}`, id, digests, repos)
}

// automatic returns the client e with list, which is JSON, as its automatic_versions.
func automatic(e, list string) string {
	return strings.TrimSuffix(e, "}") + `, "automatic_versions": ` + list + "}"
}

func file(entries ...string) string {
	return `{"clients": [` + strings.Join(entries, ", ") + `]}`
}

func quote(s string) string { return `"` + s + `"` }

func parse(t *testing.T, s string) *forgeclient.Clients {
	t.Helper()
	c, err := forgeclient.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func header(v ...string) http.Header { return http.Header{forgeclient.Header: v} }

func TestAuthenticate(t *testing.T) {
	c := parse(t, file(
		entry("one", quote(digest(1))+","+quote(digest(2)), quote(repoA)),
		entry("two", quote(digest(3)), quote(repoA)+","+quote(repoB)),
	))
	good := "one:" + encoded(1)
	for name, tc := range map[string]struct {
		h    http.Header
		repo string
		id   string
		err  error
	}{
		"current secret":           {header(good), repoA, "one", nil},
		"second secret":            {header("one:" + encoded(2)), repoA, "one", nil},
		"another client":           {header("two:" + encoded(3)), repoB, "two", nil},
		"another repository":       {header(good), repoB, "", forgeclient.ErrRepository},
		"no repository":            {header(good), "", "", forgeclient.ErrRepository},
		"wrong secret":             {header("one:" + encoded(9)), repoA, "", forgeclient.ErrCredential},
		"secret of another client": {header("one:" + encoded(3)), repoA, "", forgeclient.ErrCredential},
		"unknown client":           {header("three:" + encoded(1)), repoA, "", forgeclient.ErrCredential},
		"uppercase client":         {header("ONE:" + encoded(1)), repoA, "", forgeclient.ErrCredential},
		"wrong secret and repo":    {header("one:" + encoded(9)), repoB, "", forgeclient.ErrCredential},
		"no header":                {http.Header{}, repoA, "", forgeclient.ErrCredential},
		"empty header":             {header(""), repoA, "", forgeclient.ErrCredential},
		"two headers":              {header(good, good), repoA, "", forgeclient.ErrCredential},
		"joined headers":           {header(good + ", " + good), repoA, "", forgeclient.ErrCredential},
		"no client":                {header(encoded(1)), repoA, "", forgeclient.ErrCredential},
		"no secret":                {header("one:"), repoA, "", forgeclient.ErrCredential},
		"digest as secret":         {header("one:" + digest(1)), repoA, "", forgeclient.ErrCredential},
		"padded secret":            {header(good + "="), repoA, "", forgeclient.ErrCredential},
		"trailing space":           {header(good + " "), repoA, "", forgeclient.ErrCredential},
		"line break in secret":     {header("one:" + encoded(1)[:42] + "\n"), repoA, "", forgeclient.ErrCredential},
		"loose trailing bits":      {header("one:" + encoded(1)[:42] + "F"), repoA, "", forgeclient.ErrCredential},
		"credential in Bearer":     {http.Header{"Authorization": {"Bearer " + good}}, repoA, "", forgeclient.ErrCredential},
	} {
		id, err := c.Authenticate(tc.h, tc.repo)
		if id != tc.id || !errors.Is(err, tc.err) {
			t.Errorf("%s: %q, %v, want %q, %v", name, id, err, tc.id, tc.err)
		}
	}

	// A pod without a client file refuses everything.
	var none *forgeclient.Clients
	if id, err := none.Authenticate(header(good), repoA); id != "" || !errors.Is(err, forgeclient.ErrCredential) {
		t.Errorf("no clients: %q, %v, want ErrCredential", id, err)
	}
}

// Each step of a rotation changes only the file or only the forge.
func TestRotation(t *testing.T) {
	list := func(digests ...string) *forgeclient.Clients {
		return parse(t, file(entry("forge", quote(strings.Join(digests, `", "`)), quote(repoA))))
	}
	before, during, after := list(digest(1)), list(digest(2), digest(1)), list(digest(2))
	for name, tc := range map[string]struct {
		c        *forgeclient.Clients
		old, new bool
	}{
		"before": {before, true, false},
		"during": {during, true, true},
		"after":  {after, false, true},
	} {
		for c, want := range map[byte]bool{1: tc.old, 2: tc.new} {
			id, err := tc.c.Authenticate(header("forge:"+encoded(c)), repoA)
			if (err == nil) != want || want && id != "forge" {
				t.Errorf("%s, secret %d: %q, %v, want accepted %t", name, c, id, err, want)
			}
		}
	}
}

func TestUsesSecret(t *testing.T) {
	c := parse(t, file(entry("one", quote(digest(1))+","+quote(digest(2)), quote(repoA)), entry("two", quote(digest(3)), quote(repoA))))
	for s, want := range map[byte]bool{1: true, 2: true, 3: true, 4: false} {
		if got := c.UsesSecret(secret(s)); got != want {
			t.Errorf("secret %d: %t, want %t", s, got, want)
		}
	}
	var none *forgeclient.Clients
	if none.UsesSecret(secret(1)) {
		t.Error("no clients use a secret")
	}
}

func TestCovers(t *testing.T) {
	c := parse(t, file(entry("one", quote(digest(1)), quote(repoA)), entry("two", quote(digest(2)), quote(repoB))))
	for _, tc := range []struct {
		id, repo string
		want     bool
	}{
		{"one", repoA, true},
		{"two", repoB, true},
		{"one", repoB, false},
		{"three", repoA, false},
		{"", repoA, false},
		{"one", "", false},
	} {
		if got := c.Covers(tc.id, tc.repo); got != tc.want {
			t.Errorf("%q, %q: %t, want %t", tc.id, tc.repo, got, tc.want)
		}
	}
	var none *forgeclient.Clients
	if none.Covers("one", repoA) {
		t.Error("no clients cover a repository")
	}
}

func TestAutomaticVersions(t *testing.T) {
	both := quote(repoA) + "," + quote(repoB)
	c := parse(t, file(
		automatic(entry("part", quote(digest(1))+","+quote(digest(2)), both), "["+quote(repoA)+"]"),
		automatic(entry("all", quote(digest(3)), both), "["+quote(repoB)+","+quote(repoA)+"]"),
		automatic(entry("empty", quote(digest(4)), both), "[]"),
		entry("older", quote(digest(5)), both),
	))
	for _, tc := range []struct {
		id, repo string
		want     bool
	}{
		{"part", repoA, true},
		{"part", repoB, false},
		{"all", repoA, true},
		{"all", repoB, true},
		{"empty", repoA, false},
		{"older", repoA, false},
		{"unknown", repoA, false},
		{"", repoA, false},
		{"part", "", false},
	} {
		if got := c.AutomaticVersions(tc.id, tc.repo); got != tc.want {
			t.Errorf("%q, %q: %t, want %t", tc.id, tc.repo, got, tc.want)
		}
	}

	// The permission belongs to the client, so it holds for both secrets of a rotation,
	// and a client without it keeps its access to the repository.
	for cred, want := range map[string]bool{"part:" + encoded(1): true, "part:" + encoded(2): true, "older:" + encoded(5): false} {
		id, err := c.Authenticate(header(cred), repoA)
		if err != nil || c.AutomaticVersions(id, repoA) != want {
			t.Errorf("client %q: %v, want access with permission %t", id, err, want)
		}
	}

	var none *forgeclient.Clients
	if none.AutomaticVersions("part", repoA) {
		t.Error("no clients have the permission")
	}
}

// The credential gives no access to Git or to anything else that takes an
// access token.
func TestNotAnAccessToken(t *testing.T) {
	a := &token.Authenticator{Keys: token.Keys{}, Now: time.Now}
	request := func() *http.Request {
		return httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app.git/info/refs?service=git-upload-pack", nil)
	}
	r := request()
	r.Header.Set(forgeclient.Header, "forge:"+encoded(1))
	if p, account, err := a.Authenticate(r); err != nil || !p.Anonymous() || account != "" {
		t.Errorf("forge header: %+v, %q, %v, want anonymous", p, account, err)
	}
	basic := request()
	basic.SetBasicAuth("forge", encoded(1))
	bearer := request()
	bearer.Header.Set("Authorization", "Bearer "+encoded(1))
	for name, r := range map[string]*http.Request{"basic": basic, "bearer": bearer} {
		if _, _, err := a.Authenticate(r); !errors.Is(err, authn.ErrUnauthenticated) {
			t.Errorf("%s: %v, want ErrUnauthenticated", name, err)
		}
	}
}

func TestParseRefused(t *testing.T) {
	d, r := quote(digest(1)), quote(repoA)
	good := entry("one", d, r)
	const form = "not a JSON object of the expected form"
	for name, tc := range map[string]struct{ in, want string }{
		"empty file":            {"", form},
		"null":                  {"null", "no clients"},
		"array":                 {"[]", form},
		"empty object":          {"{}", "no clients"},
		"empty list":            {file(), "no clients"},
		"null list":             {`{"clients": null}`, "no clients"},
		"null client":           {file("null"), "the ID of client 1"},
		"truncated":             {file(good)[:40], form},
		"trailing data":         {file(good) + "{}", form},
		"unknown member":        {`{"clients": [` + good + `], "x": 1}`, form},
		"unknown client member": {file(strings.Replace(good, `"id"`, `"secret": "x", "id"`, 1)), form},
		"member in other case":  {strings.Replace(file(good), "clients", "Clients", 1), form},
		"duplicate member":      {file(strings.Replace(good, `"id"`, `"id": "x", "\u0069d"`, 1)), form},
		"invalid UTF-8":         {file(entry("one", d, "\"\xff\"")), form},
		"wrong type":            {file(entry("one", "1", r)), form},
		"no ID":                 {file(entry("", d, r)), "the ID of client 1"},
		"uppercase ID":          {file(entry("One", d, r)), "the ID of client 1"},
		"ID with a colon":       {file(entry("a:b", d, r)), "the ID of client 1"},
		"long ID":               {file(entry(strings.Repeat("a", 65), d, r)), "the ID of client 1"},
		"repeated ID":           {file(good, entry("one", quote(digest(2)), r)), "client 2 has the ID of an earlier client"},
		"no digest":             {file(entry("one", "", r)), "client 1 doesn't have one or two secret digests"},
		"three digests":         {file(entry("one", d+","+quote(digest(2))+","+quote(digest(3)), r)), "client 1 doesn't have one or two secret digests"},
		"null digest":           {file(entry("one", "null", r)), "secret digest 1 that isn't"},
		"short digest":          {file(entry("one", quote(digest(1)[:94]), r)), "secret digest 1 that isn't"},
		"long digest":           {file(entry("one", quote(digest(1)+"00"), r)), "secret digest 1 that isn't"},
		"uppercase digest":      {file(entry("one", quote(strings.ToUpper(digest(1))), r)), "secret digest 1 that isn't"},
		"secret as digest":      {file(entry("one", d+","+quote(encoded(2)), r)), "secret digest 2 that isn't"},
		"repeated digest":       {file(entry("one", d+","+d, r)), "client 1 has a secret digest 2 that appears earlier"},
		"shared digest":         {file(good, entry("two", d, r)), "client 2 has a secret digest 1 that appears earlier"},
		"no repositories":       {file(entry("one", d, "")), "client 1 has no repositories"},
		"repository name":       {file(entry("one", d, `"acme/app"`)), "repository 1 that isn't a repository ID"},
		"wildcard":              {file(entry("one", d, `"*"`)), "repository 1 that isn't a repository ID"},
		"repeated repository":   {file(entry("one", d, r+","+r)), "repository 2 that it lists earlier"},

		"null automatic versions":     {file(automatic(good, "null")), form},
		"automatic versions string":   {file(automatic(good, r)), form},
		"automatic versions boolean":  {file(automatic(good, "true")), form},
		"automatic versions object":   {file(automatic(good, "{}")), form},
		"automatic version number":    {file(automatic(good, "[1]")), form},
		"automatic versions twice":    {file(automatic(automatic(good, "[]"), "[]")), form},
		"null automatic version":      {file(automatic(good, "[null]")), "client 1 has an automatic version grant 1 that isn't one of its repositories"},
		"automatic version name":      {file(automatic(good, `["acme/app"]`)), "automatic version grant 1 that isn't"},
		"automatic version wildcard":  {file(automatic(good, `["*"]`)), "automatic version grant 1 that isn't"},
		"automatic version elsewhere": {file(entry("two", quote(digest(2)), quote(repoB)), automatic(good, "["+r+","+quote(repoB)+"]")), "client 2 has an automatic version grant 2 that isn't"},
		"repeated automatic version":  {file(automatic(good, "["+r+","+r+"]")), "automatic version grant 2 that it lists earlier"},
	} {
		c, err := forgeclient.Parse([]byte(tc.in))
		if c != nil || !errors.Is(err, forgeclient.ErrConfig) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrConfig with %q", name, c, err, tc.want)
			continue
		}
		if !fixedError.MatchString(err.Error()) {
			t.Errorf("%s: error %q isn't one of the fixed messages", name, err)
		}
	}
}

// fixedError matches every message of Parse. Only the positions vary.
var fixedError = regexp.MustCompile(`^invalid forge clients: (not a JSON object of the expected form|no clients|the ID of client \d+ isn't 1 to 64 characters of a-z, 0-9 and -|client \d+ (has the ID of an earlier client|doesn't have one or two secret digests|has a secret digest \d+ that (isn't 96 lowercase hex digits|appears earlier in the file)|has no repositories|has a repository \d+ that (isn't a repository ID|it lists earlier)|has an automatic version grant \d+ that (isn't one of its repositories|it lists earlier)))$`)

func FuzzParse(f *testing.F) {
	good := entry("one", quote(digest(1)), quote(repoA))
	for _, s := range []string{
		"", "null", "{}", file(), file(good), file(good, good), file(good) + "{}",
		file(entry("one", quote(digest(1))+","+quote(digest(2)), quote(repoA)+","+quote(repoB))),
		file(entry("a:b", "null", "null")), `{"synthetic-secret": 1}`,
		file(automatic(good, "["+quote(repoA)+"]")), file(automatic(good, "[]")), file(automatic(good, "null")),
		file(automatic(good, "["+quote(repoB)+"]")), file(automatic(good, "["+quote(repoA)+","+quote(repoA)+"]")),
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := forgeclient.Parse(b)
		if err != nil {
			if c != nil || !errors.Is(err, forgeclient.ErrConfig) || !fixedError.MatchString(err.Error()) {
				t.Fatalf("Parse = %v, %v, want no clients and a fixed ErrConfig", c, err)
			}
			return
		}
		if c == nil {
			t.Fatal("Parse returned no clients and no error")
		}
	})
}

func FuzzAuthenticate(f *testing.F) {
	c, err := forgeclient.Parse([]byte(file(entry("one", quote(digest(1)), quote(repoA)))))
	if err != nil {
		f.Fatal(err)
	}
	good := "one:" + encoded(1)
	for _, s := range []string{"", ":", good, good + "=", "one:" + encoded(2), "one:" + strings.Repeat("\n", 43)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		id, err := c.Authenticate(header(v), repoA)
		if (err == nil) != (v == good) || (id == "one") != (v == good) {
			t.Fatalf("Authenticate(%q) = %q, %v", v, id, err)
		}
	})
}
