package reviewpage

import (
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/usecases/decide"
)

// FuzzParseVersion checks that a query is accepted only if it holds each of the five
// parameters once, well formed and with nothing else, and that a refused one gives no
// part of a version.
func FuzzParseVersion(f *testing.F) {
	const (
		repository = "&repository_id=01JGREP0000000000000000000"
		pull       = "&pull_request_id=01JGPVV0000000000000000000"
		version    = "&version_id=01JGVER0000000000000000000"
		ids        = repository + pull + version
		valid      = "org=acme&repo=web.app" + ids
	)
	for _, seed := range []string{
		valid,
		"version_id=01JGVER0000000000000000000&repo=web.app&org=acme" + repository + pull,
		"%6frg=%61cme&repo=web%2Eapp" + ids,
		"&" + valid + "&&",

		"",
		"org=acme&repo=web.app" + repository + pull,
		valid + "&next=x",
		valid + "&=",
		valid + "&org=acme",
		valid + "&%6frg=other",
		valid + version,
		valid + "&%zz",
		valid + ";",
		"Org=acme&repo=web.app" + ids,
		"org&repo=web.app" + ids,
		"org=api&repo=web.app" + ids,
		"org=acme%0A&repo=web.app" + ids,
		"org=acme&repo=web.git" + ids,
		"org=acme&repo=..%2Fweb" + ids,
		"org=acme&repo=web+app" + ids,
		"org=acme&repo=web%00" + ids,
		"org=acme&repo=%ff" + ids,
		strings.ToLower(valid),
		valid + "0",
		valid + "%0A",
		strings.Replace(valid, "=01JGVER", "=81JGVER", 1),
		strings.Replace(valid, "=01JGVER", "=01JGVEU", 1),
	} {
		f.Add(seed)
	}

	org := regexp.MustCompile(`\A[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?\z`)
	repo := regexp.MustCompile(`\A[a-z0-9][a-z0-9._-]{0,99}\z`)
	id := regexp.MustCompile(`\A[0-7][0-9A-HJKMNP-TV-Z]{25}\z`)
	f.Fuzz(func(t *testing.T, query string) {
		q, err := url.ParseQuery(query)
		want := decide.BrowserVersion{
			Org: q.Get("org"), Repo: q.Get("repo"),
			RepositoryID: q.Get("repository_id"), PullRequestID: q.Get("pull_request_id"), VersionID: q.Get("version_id"),
		}
		wantOK := err == nil && reflect.DeepEqual(q, url.Values{
			"org": {want.Org}, "repo": {want.Repo},
			"repository_id": {want.RepositoryID}, "pull_request_id": {want.PullRequestID}, "version_id": {want.VersionID},
		}) &&
			org.MatchString(want.Org) && want.Org != "api" &&
			repo.MatchString(want.Repo) && !strings.HasSuffix(want.Repo, ".git") &&
			id.MatchString(want.RepositoryID) && id.MatchString(want.PullRequestID) && id.MatchString(want.VersionID)
		if !wantOK {
			want = decide.BrowserVersion{}
		}
		if got, ok := parseVersion(query); ok != wantOK || got != want {
			t.Fatalf("%q: %+v, %v, want %+v, %v", query, got, ok, want, wantOK)
		}
	})
}
