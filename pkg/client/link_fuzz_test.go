package client

import (
	"net/http"
	"strings"
	"testing"
)

// FuzzNextLink checks that a Link header never yields a URI that could leave
// the host.
func FuzzNextLink(f *testing.F) {
	for _, seed := range []string{
		`</-/api/v1/orgs/acme/repos?cursor=b>; rel="next"`,
		`<https://docs.example/>; rel="help", </x>; REL=next`,
		`<//other/x>; rel="next"`,
		`</\host.example/x>; rel=next`,
		`<>; rel=next`,
		`</x>`,
		`;`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		uri, err := nextLink(http.Header{"Link": {v}})
		if err != nil || uri == "" {
			return
		}
		if !strings.HasPrefix(uri, "/") || strings.HasPrefix(uri, "//") || strings.ContainsAny(uri, "\\\r\n") {
			t.Fatalf("nextLink(%q) = %q", v, uri)
		}
	})
}
