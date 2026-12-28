package storageapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// FuzzCheckReportBody reads the body of a report as the route does. An accepted body has
// every required value and no null, and each value ends up in its own field. A state that
// no report can have ends up as none, which the check of the values refuses.
func FuzzCheckReportBody(f *testing.F) {
	const valid = `{"repository_id":"01ARYZ6S41TSV4RRFFQ69G5FAV","marker":"initial-01ARYZ6S41TSV4RRFFQ69G5FAV",` +
		`"commit":"1111111111111111111111111111111111111111","context":"ci/build","state":"success",` +
		`"id":"01ARYZ6S41TSV4RRFFQ69G5FAW","after":7,"description":"d","target_url":"https://ci.example/1"}`
	replaced := func(old, repl string) string { return strings.Replace(valid, old, repl, 1) }
	for _, s := range []string{
		valid, "", "{}", "null", "[]", valid + "{}", valid[:len(valid)-1],
		replaced(`,"after":7`, ""), replaced(":7", ":null"), replaced(":7", ":0"), replaced(":7", ":-1"), replaced(":7", ":7.0"),
		replaced(":7", `:"7"`), replaced(":7", ":18446744073709551615"), replaced(":7", ":18446744073709551616"), replaced(":7", `:7,"after":0`),
		replaced(`"success"`, `"Success"`), replaced(`"success"`, `""`), replaced(`"success"`, "2"), replaced(`"success"`, "null"),
		replaced(`"success"`, `"pending"`), replaced(`"success"`, `"failure"`), replaced(`"success"`, `"error"`), replaced(`"success"`, `"skipped"`),
		replaced(`,"description":"d"`, ""), replaced(`"d"`, "null"), replaced(`"d"`, `""`), replaced(`"d"`, `"\ud800"`), replaced(`"d"`, "\"\xff\""),
		replaced(`,"target_url":"https://ci.example/1"`, ""), replaced(`"https://ci.example/1"`, "null"),
		replaced("ci/build", `ci\/\u0062uild`), replaced(`"context"`, `"Context"`), replaced(`"context"`, `"reporter"`),
		replaced("01ARYZ6S41TSV4RRFFQ69G5FAV", "x"), replaced(`"initial-01ARYZ6S41TSV4RRFFQ69G5FAV"`, `""`),
	} {
		f.Add([]byte(s))
	}
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	isULID := regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`).MatchString
	states := map[string]margitv1.CheckState{"pending": 1, "success": 2, "failure": 3, "error": 4, "skipped": 5}

	f.Fuzz(func(t *testing.T, body []byte) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		on, got, ok := h.readReport(w, r)
		if !ok {
			if w.Code != http.StatusBadRequest && w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status %d, want 400, 413 or 422", w.Code)
			}
			if on != (decide.Target{}) || got != (wal.CheckReport{}) {
				t.Fatalf("refused with %+v and %+v", on, got)
			}
			return
		}

		// Another decoder reads the body, and keeps null apart from a missing value.
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("accepted %q: %v", body, err)
		}
		known := 0
		text := func(name string) string {
			v, ok := raw[name]
			if !ok {
				return ""
			}
			known++
			var s *string
			if json.Unmarshal(v, &s) != nil || s == nil {
				t.Fatalf("accepted %s as %q", v, name)
			}
			return *s
		}
		var after *uint64
		if err := json.Unmarshal(raw["after"], &after); err != nil || after == nil {
			t.Fatalf("accepted after %s: %v", raw["after"], err)
		}
		known++
		wantOn := decide.Target{RepositoryID: text("repository_id"), Marker: text("marker")}
		want := wal.CheckReport{
			Commit: text("commit"), Context: text("context"), State: states[text("state")], ID: text("id"), After: *after,
			Description: text("description"), TargetURL: text("target_url"),
		}
		if on != wantOn || got != want || known != len(raw) || !isULID(on.RepositoryID) || on.Marker == "" {
			t.Fatalf("%q gives %+v and %+v, want %+v and %+v", body, on, got, wantOn, want)
		}
	})
}

// A long cursor is refused before anything is copied.
func TestCheckCursorLength(t *testing.T) {
	valid := formatCheckCursor(1<<64-1, bytes.Repeat([]byte{0xff}, 89))
	if _, _, ok := parseCheckCursor(valid); !ok {
		t.Fatalf("refused %q", valid)
	}
	for name, s := range map[string]string{
		"key": "7." + strings.Repeat("A", 1<<20), "seq": strings.Repeat("7", 1<<20) + valid,
	} {
		allocs := testing.AllocsPerRun(10, func() {
			if _, _, ok := parseCheckCursor(s); ok {
				t.Errorf("accepted a long %s", name)
			}
		})
		if allocs != 0 {
			t.Errorf("long %s: %v allocations, want none", name, allocs)
		}
	}
}

// FuzzCheckCursor checks that a cursor is accepted only in the one form that the route
// writes, so what a client sends back names one key at one seq.
func FuzzCheckCursor(f *testing.F) {
	key := append([]byte("\x09"+strings.Repeat("1", 40)), bytes.Repeat([]byte{0xff}, 48)...)
	valid := formatCheckCursor(7, key)
	for _, s := range []string{
		"", valid, formatCheckCursor(0, []byte{1}), formatCheckCursor(1<<64-1, key), "7", "7.", ".", "." + valid, "0" + valid, "+" + valid, "-" + valid,
		"18446744073709551616." + base64.RawURLEncoding.EncodeToString(key), valid + "=", valid + "\n", valid + ".", valid[:len(valid)-1], "7.AB", "7.A/", "7.A\r\nA",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		seq, key, ok := parseCheckCursor(s)
		switch {
		case !ok:
			if seq != 0 || key != nil {
				t.Fatalf("%q refused with %d and %x", s, seq, key)
			}
		case s == "":
			if key != nil {
				t.Fatalf("no cursor gives the key %x", key)
			}
		case len(key) != 89 || formatCheckCursor(seq, key) != s:
			t.Fatalf("%q gives %d and %x", s, seq, key)
		}
	})
}
