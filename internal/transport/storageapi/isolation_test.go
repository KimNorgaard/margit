package storageapi_test

import (
	"net/http"
	"testing"
)

// A browse of one repository must not reach an object that only another
// repository on the pod holds, even for a caller who may read both.
func TestBrowseOtherRepositorysObjects(t *testing.T) {
	b := newBrowseEnv(t)
	head := b.src.commit(b.src.tree("100644 blob "+b.src.blob("new\n")+"\tREADME.md"), b.main)
	b.src.push("refs/heads/topic", head)
	other := b.source(b.repo("acme", "other", false))
	own := other.commit(other.tree("100644 blob " + other.blob("own") + "\tREADME.md"))
	other.push("refs/heads/main", own)

	for _, path := range []string{
		"/commits/" + b.main,
		"/commits?ref=" + b.main,
		"/tree?ref=" + b.main,
		"/last-commits?ref=" + b.main,
		"/paths?ref=" + b.main,
		"/blob/README.md?ref=" + b.main,
		"/compare?base=" + b.main + "&head=" + b.main,
		"/compare/file?base=" + b.main + "&head=" + head + "&path=README.md",
	} {
		if r := b.do("GET", "/-/api/v1/repos/acme/app"+path, "reader", ""); r.status != http.StatusOK {
			t.Errorf("control %s: status %d, want 200: %s", path, r.status, r.body)
		}
		if r := b.do("GET", "/-/api/v1/repos/acme/other"+path, "reader", ""); r.status != http.StatusNotFound {
			t.Errorf("other %s: status %d, want 404: %s", path, r.status, r.body)
		}
	}
	if r := b.do("GET", "/-/api/v1/repos/acme/other/compare?base="+own+"&head="+b.main, "reader", ""); r.status != http.StatusNotFound {
		t.Errorf("compare across repositories: status %d, want 404: %s", r.status, r.body)
	}
}
