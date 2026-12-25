package main

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// maxReviewMarkers bounds the marker file. It is the most a Kubernetes
// ConfigMap holds, and fits a restored- marker for 15,650 repositories in
// compact JSON.
const maxReviewMarkers = 1 << 20

var errReviewMarkers = errors.New("invalid review markers")

// parseReviewMarkers parses a JSON object of repository IDs to markers, see
// docs/adr/0087-review-storage.md. It refuses an object without markers, which
// more likely lost its content than was meant.
//
// The flag can name the wrong file, such as one with credentials. Errors
// therefore give the position of an entry and never its content. They don't wrap
// the decoder's errors, which quote member names.
func parseReviewMarkers(b []byte) (map[string]string, error) {
	fail := func(format string, args ...any) (map[string]string, error) {
		return nil, fmt.Errorf("%w: "+format, append([]any{errReviewMarkers}, args...)...)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(b))
	if t, err := dec.ReadToken(); err != nil || t.Kind() != '{' {
		return fail("not a JSON object")
	}
	m := map[string]string{}
	for n := 1; ; n++ {
		t, err := dec.ReadToken()
		if errors.Is(err, jsontext.ErrDuplicateName) {
			return fail("entry %d has the repository ID of an earlier entry", n)
		}
		if err != nil {
			return fail("invalid JSON at entry %d", n)
		}
		if t.Kind() == '}' {
			break
		}
		id := t.String()
		if t, err = dec.ReadToken(); err != nil {
			return fail("invalid JSON at entry %d", n)
		}
		if !ulid.Valid(id) {
			return fail("the name of entry %d isn't a repository ID", n)
		}
		if t.Kind() != '"' || !validReviewMarker(t.String()) {
			return fail("the marker of entry %d isn't initial-<ulid> or restored-<ulid>", n)
		}
		m[id] = t.String()
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return fail("data after the JSON object")
	}
	if len(m) == 0 {
		return fail("no markers")
	}
	return m, nil
}

func validReviewMarker(s string) bool {
	kind, epoch, _ := strings.Cut(s, "-")
	return (kind == "initial" || kind == "restored") && ulid.Valid(epoch)
}
