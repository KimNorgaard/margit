package reviewpage

import (
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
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

// FuzzParseTicket checks that a query is accepted only if it holds one ticket and nothing
// else, and that the ticket arrives unchanged.
func FuzzParseTicket(f *testing.F) {
	for _, seed := range []string{
		"ticket=AbC-_9", "&%74icket=A%42&&", "",
		"ticket", "ticket=", "Ticket=A", "ticket=A&ticket=A", "ticket=A&%74icket=B",
		"ticket=A&next=x", "ticket=A&=", "ticket=A&%zz", "ticket=A;", "ticket=A%0A", "ticket=A+B",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, query string) {
		q, err := url.ParseQuery(query)
		want := q.Get("ticket")
		if err != nil || !reflect.DeepEqual(q, url.Values{"ticket": {want}}) {
			want = ""
		}
		if got, ok := parseTicket(query); got != want || ok != (want != "") {
			t.Fatalf("%q: %q, %v, want %q", query, got, ok, want)
		}
	})
}

// FuzzParseMergeForm checks that a body is accepted only if it holds each field of the merge
// form once and nothing else, written as the page writes it, and that every value arrives
// unchanged.
func FuzzParseMergeForm(f *testing.F) {
	const rest = "form_token=t&operation_id=01JGPP00000000000000000000&forge_client_id=web-1&account_id=01JGACC0000000000000000000" +
		"&marker=initial-01JGMRK0000000000000000000&repository_id=01JGREP0000000000000000000&pull_request_id=01JGPVV0000000000000000000" +
		"&version_id=01JGVER0000000000000000000&source_oid=aa&target_oid=bb&merge_base=bb&source_ref_raw=cmVmcy9oZWFkcy9kZXY%3D"
	const target, digest = "&target_ref_raw=cmVmcy9oZWFkcy9tYWlu", "&request_digest=00ff"
	for _, seed := range []string{
		rest + target + digest,
		"&" + rest + "&target_ref_raw=%2F%2F8%3D" + digest + "&&",

		"",
		rest + target,
		rest + target + digest + digest,
		rest + target + digest + "&x=y",
		rest + target + digest + "&latest_withdrawal_seq=0",
		rest + target + digest + "&%zz",
		rest + target + "&request_digest=",
		rest + target + "&request_digest=00FF",
		rest + target + "&request_digest=0",
		rest + "&target_ref_raw=cmVmcy9oZWFkcy9kZXZ%3D" + digest,
		rest + "&target_ref_raw=cmVm%0Acy9oZWFkcy9tYWlu" + digest,
	} {
		f.Add(seed)
	}
	lowerHex := regexp.MustCompile(`\A([0-9a-f]{2})+\z`)
	names := []string{
		"form_token", "operation_id", "forge_client_id", "request_digest", "account_id", "marker", "repository_id", "pull_request_id", "version_id",
		"source_ref_raw", "target_ref_raw", "source_oid", "target_oid", "merge_base",
	}
	f.Fuzz(func(t *testing.T, body string) {
		q, err := url.ParseQuery(body)
		want := err == nil && len(q) == len(names) && lowerHex.MatchString(q.Get("request_digest"))
		for _, name := range names {
			want = want && len(q[name]) == 1 && q.Get(name) != ""
		}
		for _, name := range []string{"source_ref_raw", "target_ref_raw"} {
			_, err := base64.StdEncoding.Strict().DecodeString(q.Get(name))
			want = want && err == nil && !strings.ContainsAny(q.Get(name), "\r\n")
		}
		got, ok := parseMergeForm(body)
		if ok != want {
			t.Fatalf("%q: %v, want %v", body, ok, want)
		}
		if !ok {
			if got != (mergeSubmission{}) {
				t.Fatalf("%q: refused with %+v", body, got)
			}
			return
		}
		b := got.binding
		back := url.Values{
			"form_token": {got.formToken}, "operation_id": {b.GetOperationId()}, "forge_client_id": {b.GetForgeClientId()},
			"request_digest": {hex.EncodeToString(b.GetRequestDigest())}, "account_id": {b.GetActorAccountId()}, "marker": {b.GetMarker()},
			"repository_id": {b.GetRepoId()}, "pull_request_id": {b.GetPullRequestId()}, "version_id": {b.GetVersionId()},
			"source_ref_raw": {base64.StdEncoding.EncodeToString(b.GetSourceRef())}, "target_ref_raw": {base64.StdEncoding.EncodeToString(b.GetTargetRef())},
			"source_oid": {b.GetSourceOid()}, "target_oid": {b.GetTargetOid()}, "merge_base": {b.GetMergeBase()},
		}
		if !reflect.DeepEqual(q, back) {
			t.Fatalf("%q: %v, want %v", body, back, q)
		}
	})
}

// FuzzParseForm checks that a body is accepted only if it holds each field of the form
// once and nothing else, with the refs and the sequence written as the page writes them,
// and that every value arrives unchanged.
func FuzzParseForm(f *testing.F) {
	const valid = "form_token=t&operation_id=01JGPP00000000000000000000&account_id=01JGACC0000000000000000000&marker=initial-01JGMRK0000000000000000000" +
		"&repository_id=01JGREP0000000000000000000&pull_request_id=01JGPVV0000000000000000000&version_id=01JGVER0000000000000000000" +
		"&source_ref_raw=cmVmcy9oZWFkcy9kZXY%3D&target_ref_raw=cmVmcy9oZWFkcy9tYWlu" +
		"&source_oid=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&target_oid=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" +
		"&merge_base=cccccccccccccccccccccccccccccccccccccccc&latest_withdrawal_seq=7"
	without := func(name string) string {
		q, err := url.ParseQuery(valid)
		if err != nil {
			f.Fatal(err)
		}
		q.Del(name)
		return q.Encode()
	}
	for _, seed := range []string{
		valid,
		"&" + valid + "&&",
		strings.Replace(valid, "form_token", "%66orm_token", 1),
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=0",
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=18446744073709551615",
		without("source_ref_raw") + "&source_ref_raw=%2F%2F8%3D",

		"",
		without("form_token"),
		without("marker") + "&x=y",
		without("marker") + "&marker=",
		valid + "&x=y",
		valid + "&form_token=t",
		valid + "&%66orm_token=t",
		valid + "&%zz",
		valid + ";",
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=07",
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=%2B7",
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=-1",
		without("latest_withdrawal_seq") + "&latest_withdrawal_seq=18446744073709551616",
		without("source_ref_raw") + "&source_ref_raw=cmVmcy9oZWFkcy9kZXY",
		without("source_ref_raw") + "&source_ref_raw=cmVmcy9oZWFkcy9kZXZ%3D",
		without("source_ref_raw") + "&source_ref_raw=cmVm%0Acy9oZWFkcy9kZXY%3D",
		without("target_ref_raw") + "&target_ref_raw=__8%3D",
	} {
		f.Add(seed)
	}

	names := []string{
		"form_token", "operation_id", "account_id", "marker", "repository_id", "pull_request_id", "version_id",
		"source_ref_raw", "target_ref_raw", "source_oid", "target_oid", "merge_base", "latest_withdrawal_seq",
	}
	number := regexp.MustCompile(`\A(0|[1-9][0-9]*)\z`)
	f.Fuzz(func(t *testing.T, body string) {
		q, err := url.ParseQuery(body)
		want := err == nil && len(q) == len(names)
		for _, name := range names {
			want = want && len(q[name]) == 1 && q.Get(name) != ""
		}
		_, seqErr := strconv.ParseUint(q.Get("latest_withdrawal_seq"), 10, 64)
		want = want && seqErr == nil && number.MatchString(q.Get("latest_withdrawal_seq"))
		for _, name := range []string{"source_ref_raw", "target_ref_raw"} {
			_, err := base64.StdEncoding.Strict().DecodeString(q.Get(name))
			want = want && err == nil && !strings.ContainsAny(q.Get(name), "\r\n")
		}

		got, ok := parseForm(body)
		if ok != want {
			t.Fatalf("%q: %v, want %v", body, ok, want)
		}
		if !ok {
			if got != (submission{}) {
				t.Fatalf("%q: refused with %+v", body, got)
			}
			return
		}
		a := got.approval
		back := url.Values{
			"form_token": {got.formToken}, "operation_id": {a.GetOperationId()}, "account_id": {got.accountID}, "marker": {got.marker},
			"repository_id": {got.repositoryID}, "pull_request_id": {a.GetPullRequestId()}, "version_id": {a.GetVersionId()},
			"source_ref_raw": {base64.StdEncoding.EncodeToString(a.GetSourceRef())}, "target_ref_raw": {base64.StdEncoding.EncodeToString(a.GetTargetRef())},
			"source_oid": {a.GetSourceOid()}, "target_oid": {a.GetTargetOid()}, "merge_base": {a.GetMergeBase()},
			"latest_withdrawal_seq": {strconv.FormatUint(a.GetLatestWithdrawalSeq(), 10)},
		}
		if !reflect.DeepEqual(q, back) {
			t.Fatalf("%q: %v, want %v", body, back, q)
		}
	})
}
