package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/ulid"
)

const (
	markerRepo  = "01JF0000000000000000000001"
	markerRepo2 = "01JF0000000000000000000002"
	markerULID  = "01ARYZ6S41TSV4RRFFQ69G5FAV"
)

func TestParseReviewMarkers(t *testing.T) {
	got, err := parseReviewMarkers([]byte(` {"` + markerRepo + `": "initial-` + markerULID + `", "` + markerRepo2 + `": "restored-` + markerULID + `"}` + "\n"))
	want := map[string]string{markerRepo: "initial-" + markerULID, markerRepo2: "restored-" + markerULID}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("parseReviewMarkers = %v, %v, want %v", got, err, want)
	}
}

func TestParseReviewMarkersRefused(t *testing.T) {
	entry := func(id, marker string) string { return `{"` + id + `": "` + marker + `"}` }
	good := `"` + markerRepo + `": "initial-` + markerULID + `"`
	for name, tc := range map[string]struct{ in, want string }{
		"empty file":             {"", "not a JSON object"},
		"null":                   {"null", "not a JSON object"},
		"no markers":             {"{}", "no markers"},
		"array":                  {"[]", "not a JSON object"},
		"truncated":              {"{" + good, "invalid JSON at entry 2"},
		"trailing data":          {"{" + good + "} {}", "data after the JSON object"},
		"trailing comma":         {"{" + good + ",}", "invalid JSON at entry 2"},
		"invalid UTF-8":          {entry(markerRepo, "initial-\xff"), "invalid JSON at entry 1"},
		"duplicate ID":           {"{" + good + "," + good + "}", "entry 2 has the repository ID of an earlier entry"},
		"escaped duplicate ID":   {"{" + good + `, "\u0030` + markerRepo[1:] + `": "restored-` + markerULID + `"}`, "entry 2 has the repository ID of an earlier entry"},
		"empty ID":               {entry("", "initial-"+markerULID), "isn't a repository ID"},
		"repository name":        {entry("acme/widgets", "initial-"+markerULID), "the name of entry 1 isn't a repository ID"},
		"lowercase ID":           {entry(strings.ToLower(markerRepo), "initial-"+markerULID), "isn't a repository ID"},
		"ID over 128 bits":       {entry("8"+markerRepo[1:], "initial-"+markerULID), "isn't a repository ID"},
		"ID with a space":        {entry(markerRepo+" ", "initial-"+markerULID), "isn't a repository ID"},
		"bad ID after a good":    {"{" + good + `, "x": "initial-` + markerULID + `"}`, "the name of entry 2 isn't a repository ID"},
		"null marker":            {`{"` + markerRepo + `": null}`, "the marker of entry 1"},
		"number marker":          {`{"` + markerRepo + `": 1}`, "the marker of entry 1"},
		"object marker":          {`{"` + markerRepo + `": {}}`, "the marker of entry 1"},
		"empty marker":           {entry(markerRepo, ""), "the marker of entry 1"},
		"marker without a ULID":  {entry(markerRepo, "restored-"), "the marker of entry 1"},
		"marker without a kind":  {entry(markerRepo, markerULID), "the marker of entry 1"},
		"unknown kind":           {entry(markerRepo, "current-"+markerULID), "the marker of entry 1"},
		"uppercase kind":         {entry(markerRepo, "Initial-"+markerULID), "the marker of entry 1"},
		"lowercase marker ULID":  {entry(markerRepo, "initial-"+strings.ToLower(markerULID)), "the marker of entry 1"},
		"marker with a suffix":   {entry(markerRepo, "initial-"+markerULID+"-1"), "the marker of entry 1"},
		"marker with whitespace": {entry(markerRepo, "initial-"+markerULID+`\n`), "the marker of entry 1"},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := parseReviewMarkers([]byte(tc.in))
			if m != nil || !errors.Is(err, errReviewMarkers) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parseReviewMarkers(%q) = %v, %v, want errReviewMarkers with %q", tc.in, m, err, tc.want)
			}
		})
	}
}

// The flag can name a file with credentials, so no error may quote the file.
func TestReviewMarkerErrorsHideContent(t *testing.T) {
	const secret = "synthetic-secret-value"
	const secretULID = "01JF00000000000000SECRET00"
	if !ulid.Valid(secretULID) {
		t.Fatal("secretULID isn't a ULID")
	}
	good := `"` + markerRepo + `": "initial-` + markerULID + `"`
	for name, in := range map[string]string{
		"plain text":            secret,
		"string":                `"` + secret + `"`,
		"credential file":       `{"client_secret": "` + secret + `"}`,
		"name":                  `{"` + secret + `": "initial-` + markerULID + `"}`,
		"duplicate name":        `{` + good + `, "` + markerRepo2 + `": "initial-` + markerULID + `", "` + markerRepo2 + `": "` + secret + `"}`,
		"duplicate secret name": `{"` + secret + `": 1, "` + secret + `": 2}`,
		"value":                 `{"` + markerRepo + `": "` + secret + `"}`,
		"kind":                  `{"` + markerRepo + `": "` + secret + `-` + markerULID + `"}`,
		"number under name":     `{"` + secret + `": 1}`,
		"nested":                `{"` + markerRepo + `": {"` + secret + `": "` + secret + `"}}`,
		"nested duplicate":      `{"` + markerRepo + `": {"` + secret + `": 1, "` + secret + `": 2}}`,
		"invalid escape":        `{"` + markerRepo + `": "\` + secret + `"}`,
		"unquoted value":        `{"` + secret + `": ` + secret + `}`,
		"truncated":             `{"` + secret + `": "` + secret,
		"trailing data":         `{` + good + `} ` + secret,
		"ULID name":             `{"` + secretULID + `": "x"}`,
		"duplicate ULID name":   `{"` + secretULID + `": "initial-` + markerULID + `", "` + secretULID + `": "initial-` + markerULID + `"}`,
		"ULID value":            `{"` + markerRepo + `": "` + secretULID + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "markers.json")
			if err := os.WriteFile(p, []byte(in), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := loadReviewMarkers(p)
			if !errors.Is(err, errReviewMarkers) {
				t.Fatalf("loadReviewMarkers = %v, want errReviewMarkers", err)
			}
			if msg := strings.TrimPrefix(err.Error(), "-review-markers-file: "); !markerError.MatchString(msg) {
				t.Errorf("error %q isn't one of the fixed messages", msg)
			}
			for _, s := range []string{secret, secretULID, markerRepo, markerRepo2, markerULID} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error %q quotes %q", err, s)
				}
			}
		})
	}
}

// docs/deployment.md and Spec 12 state how many repositories the file can hold.
func TestReviewMarkersCapacity(t *testing.T) {
	const most = 15650
	write := func(n int) string {
		var b strings.Builder
		sep := "{"
		for i := range n {
			fmt.Fprintf(&b, `%s"01JF%022d":"restored-%s"`, sep, i, markerULID)
			sep = ","
		}
		b.WriteString("}")
		if want := 67*n + 1; b.Len() != want {
			t.Fatalf("%d markers take %d bytes, want %d", n, b.Len(), want)
		}
		p := filepath.Join(t.TempDir(), "markers.json")
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if m, err := loadReviewMarkers(write(most)); err != nil || len(m) != most {
		t.Errorf("%d markers: got %d, %v", most, len(m), err)
	}
	if _, err := loadReviewMarkers(write(most + 1)); err == nil || !strings.Contains(err.Error(), "over 1048576 bytes") {
		t.Errorf("%d markers: %v, want an error for the size", most+1, err)
	}
}

// markerError matches every message of parseReviewMarkers. None has a part that
// comes from the file, apart from the position of an entry.
var markerError = regexp.MustCompile(`^invalid review markers: (not a JSON object|no markers|data after the JSON object|invalid JSON at entry \d+|entry \d+ has the repository ID of an earlier entry|the name of entry \d+ isn't a repository ID|the marker of entry \d+ isn't initial-<ulid> or restored-<ulid>)$`)

var validMarker = regexp.MustCompile(`^(initial|restored)-[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

func FuzzParseReviewMarkers(f *testing.F) {
	good := `"` + markerRepo + `": "initial-` + markerULID + `"`
	for _, s := range []string{
		"", "null", "{}", "[]", "{" + good + "}", "{" + good + "} {}", "{" + good + "," + good + "}",
		"{" + good + `, "` + markerRepo2 + `": "restored-` + markerULID + `"}`,
		"{" + good + `, "\u0030` + markerRepo[1:] + `": "restored-` + markerULID + `"}`,
		`{"acme/widgets": "initial-` + markerULID + `"}`,
		`{"` + markerRepo + `": null}`, `{"` + markerRepo + `": "restored-"}`, `{"` + markerRepo + `": {"a": 1}}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := parseReviewMarkers(b)
		if err != nil {
			if m != nil || !errors.Is(err, errReviewMarkers) {
				t.Fatalf("parseReviewMarkers = %v, %v, want no markers and errReviewMarkers", m, err)
			}
			if !markerError.MatchString(err.Error()) {
				t.Fatalf("error %q isn't one of the fixed messages", err)
			}
			return
		}
		for id, marker := range m {
			if !ulid.Valid(id) || !validMarker.MatchString(marker) {
				t.Fatalf("accepted %q: %q", id, marker)
			}
		}

		// The tokens still hold both of two equal members.
		if !json.Valid(b) {
			t.Fatalf("accepted invalid JSON %q", b)
		}
		dec := json.NewDecoder(strings.NewReader(string(b)))
		tokens := 0
		for {
			if _, err := dec.Token(); err != nil {
				break
			}
			tokens++
		}
		if want := 2 + 2*len(m); tokens != want {
			t.Fatalf("%q has %d tokens, want %d for %d markers", b, tokens, want, len(m))
		}
	})
}
