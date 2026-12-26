package storageapi_test

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const appPath = "/-/api/v1/repos/acme/app"

// signCommit writes the commit oid again with a signature by k, and headers.
func (s *source) signCommit(oid string, k sshKey, headers string) string {
	s.e.t.Helper()
	head, body, _ := strings.Cut(s.git(nil, "cat-file", "commit", oid)+"\n", "\n\n")
	head += "\n"
	sig := strings.ReplaceAll(strings.TrimSuffix(k.prove(head+"\n"+body, "git"), "\n"), "\n", "\n ")
	return s.git(strings.NewReader(head+"gpgsig "+sig+"\n"+headers+"\n"+body), "hash-object", "-t", "commit", "-w", "--stdin", "--literally")
}

// tag writes a tag object, signed by k if it isn't nil.
func (s *source) tag(oid, typ, name string, k *sshKey) string {
	s.e.t.Helper()
	text := "object " + oid + "\ntype " + typ + "\ntag " + name + "\ntagger T <t@example.com> 1700000000 +0200\n\nm\n"
	if k != nil {
		text += k.prove(text, "git")
	}
	return s.git(strings.NewReader(text), "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
}

// newSigned is acme/app with main at a line of commits, oldest first. They are
// unsigned, signed by alice's key, by a key that nobody has, and with a header
// that margit refuses.
func newSigned(t *testing.T) (e *env, src *source, k sshKey, oids []string) {
	t.Helper()
	e, k = newSignerEnv(t), newSSHKey(t, 1)
	e.org("acme")
	src = e.source(e.repo("acme", "app", true))
	if r := e.addKey(k, "alice", aliceID); r.status != http.StatusCreated {
		t.Fatalf("add key: %d %s", r.status, r.body)
	}
	tree := src.tree("100644 blob " + src.blob("a") + "\ta")
	c1 := src.commit(tree)
	c2 := src.signCommit(src.commit(tree, c1), k, "")
	c3 := src.signCommit(src.commit(tree, c2), newSSHKey(t, 9), "")
	c4 := src.signCommit(src.commit(tree, c3), k, "gpgsig-sha256 x\n")
	src.push("refs/heads/main", c4)
	return e, src, k, []string{c1, c2, c3, c4}
}

// signatureStates returns the states of the commits, and checks who gets which details.
func signatureStates(t *testing.T, commits []storageapiv1.Commit, k sshKey, account string) string {
	t.Helper()
	out := make([]string, len(commits))
	for i, c := range commits {
		if c.Signature == nil {
			out[i] = "missing"
			continue
		}
		s := *c.Signature
		out[i] = string(s.State)
		checkResult(t, s, k, account)
	}
	return strings.Join(out, " ")
}

func checkResult(t *testing.T, s storageapiv1.SignatureResult, k sshKey, account string) {
	t.Helper()
	valid := s.State == "verified" || s.State == "unknown_key"
	if valid != (s.Fingerprint != nil && s.Algorithm != nil && *s.Algorithm == "ssh-ed25519") {
		t.Errorf("%s: fingerprint %v, algorithm %v", s.State, s.Fingerprint, s.Algorithm)
	}
	if s.State == "verified" && *s.Fingerprint != k.fingerprint {
		t.Errorf("verified: fingerprint %s, want %s", *s.Fingerprint, k.fingerprint)
	}
	if got := deref(s.AccountId); got != account && s.State == "verified" || got != "" && s.State != "verified" {
		t.Errorf("%s: account %q, want %q", s.State, got, account)
	}
}

func TestCommitSignatures(t *testing.T) {
	e, _, k, oids := newSigned(t)
	const all = "unsupported unknown_key verified none"
	list := func(token, query string) (l storageapiv1.CommitList, next string) {
		r := e.do("GET", appPath+"/commits"+query, token, "")
		r.decode(t, http.StatusOK, &l)
		return l, nextLink(t, r)
	}
	for token, account := range map[string]string{"alice reads": aliceID, "": ""} {
		l, _ := list(token, "?signatures=true")
		if got := signatureStates(t, l.Commits, k, account); got != all {
			t.Errorf("%q: commits: got %s, want %s", token, got, all)
		}
		var cmp storageapiv1.Comparison
		e.do("GET", appPath+"/compare?signatures=true&base="+oids[0]+"&head="+oids[3], token, "").decode(t, http.StatusOK, &cmp)
		if got := signatureStates(t, cmp.Commits, k, account); got != "unsupported unknown_key verified" {
			t.Errorf("%q: compare: got %s", token, got)
		}
		var c storageapiv1.Commit
		e.do("GET", appPath+"/commits/"+oids[1]+"?signatures=true", token, "").decode(t, http.StatusOK, &c)
		if got := signatureStates(t, []storageapiv1.Commit{c}, k, account); got != "verified" {
			t.Errorf("%q: commit: got %s", token, got)
		}
	}

	// The link to the next page asks for signatures too.
	l, next := list("alice", "?signatures=true&limit=2")
	var rest storageapiv1.CommitList
	e.do("GET", next, "alice", "").decode(t, http.StatusOK, &rest)
	if got := signatureStates(t, append(l.Commits, rest.Commits...), k, aliceID); got != all {
		t.Errorf("two pages: got %s, want %s", got, all)
	}

	// Without the parameter nothing is checked.
	l, _ = list("alice", "")
	if got := signatureStates(t, l.Commits, k, ""); got != "missing missing missing missing" {
		t.Errorf("without the parameter: got %s", got)
	}
	for _, path := range []string{"/commits?", "/commits/" + oids[0] + "?", "/compare?head=" + oids[0] + "&"} {
		for _, q := range []string{"signatures=false", "signatures=", "signatures=true&signatures=true"} {
			if r := e.do("GET", appPath+path+q, "alice", ""); r.status != http.StatusUnprocessableEntity {
				t.Errorf("%s%s: status %d, want 422", path, q, r.status)
			}
		}
	}

	// A removed key counts no more, not even for old commits.
	if r := e.do("DELETE", k.path, "alice", ""); r.status != http.StatusOK {
		t.Fatalf("remove: %d", r.status)
	}
	l, _ = list("alice", "?signatures=true")
	if got := signatureStates(t, l.Commits, k, ""); got != "unsupported unknown_key unknown_key none" {
		t.Errorf("after removing the key: got %s", got)
	}
}

// TestSignaturesUnavailable reads commits while the signer keys can't be read.
func TestSignaturesUnavailable(t *testing.T) {
	e, src, k, oids := newSigned(t)
	src.push("refs/tags/v1", src.tag(oids[0], "commit", "v1", &k))
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Fault: fake.DropResponse()})
	var l storageapiv1.CommitList
	e.do("GET", appPath+"/commits?signatures=true", "alice", "").decode(t, http.StatusOK, &l)
	if got := signatureStates(t, l.Commits, k, ""); got != "unavailable unavailable unavailable none" {
		t.Errorf("got %s", got)
	}
	var tags storageapiv1.TagList
	e.do("GET", appPath+"/tags", "alice", "").decode(t, http.StatusOK, &tags)
	if len(tags.Tags) != 1 || tags.Tags[0].Signature.State != "unavailable" || deref(tags.Tags[0].TargetOid) != oids[0] {
		t.Errorf("tags: got %+v", tags)
	}
}

// TestSignaturesBudget has two tags that don't fit in 8 MiB together.
func TestSignaturesBudget(t *testing.T) {
	e, src, k, oids := newSigned(t)
	for _, name := range []string{"a", "b"} {
		text := "object " + oids[0] + "\ntype commit\ntag " + name + "\ntagger T <t@example.com> 1700000000 +0200\n\n" + strings.Repeat("m", 5<<20) + "\n"
		src.push("refs/tags/"+name, src.git(strings.NewReader(text+k.prove(text, "git")), "hash-object", "-t", "tag", "-w", "--stdin"))
	}
	var l storageapiv1.TagList
	e.do("GET", appPath+"/tags", "alice", "").decode(t, http.StatusOK, &l)
	if len(l.Tags) != 2 || l.Tags[0].Signature.State != "verified" || l.Tags[1].Signature.State != "unavailable" || l.Tags[1].TargetOid != nil {
		t.Errorf("got %+v", l.Tags)
	}

	// Another ref to the same object costs another check of it.
	src.push("refs/tags/a2", l.Tags[0].Oid)
	e.do("GET", appPath+"/tags?prefix=refs/tags/a", "alice", "").decode(t, http.StatusOK, &l)
	if len(l.Tags) != 2 || l.Tags[0].Signature.State != "verified" || l.Tags[1].Signature.State != "unavailable" {
		t.Errorf("two refs to one tag: got %+v", l.Tags)
	}
}

func TestListTags(t *testing.T) {
	e, src, k, oids := newSigned(t)
	other := newSSHKey(t, 9)
	inner := src.tag(oids[1], "commit", "v2", &k)
	for ref, oid := range map[string]string{
		"refs/tags/blob":    src.blob("b"),
		"refs/tags/light":   oids[1],
		"refs/tags/nested":  src.tag(inner, "tag", "nested", &k),
		"refs/tags/plain":   src.tag(oids[0], "commit", "plain", nil),
		"refs/tags/renamed": inner,
		"refs/tags/unknown": src.tag(oids[0], "commit", "unknown", &other),
		"refs/tags/v2":      inner,
	} {
		src.push(ref, oid)
	}
	want := map[string]string{
		"blob": "none", "light": "none", "nested": "verified", "plain": "none", "renamed": "invalid", "unknown": "unknown_key", "v2": "verified",
	}
	for token, account := range map[string]string{"alice reads": aliceID, "": ""} {
		got := map[string]string{}
		pages := 0
		for path := appPath + "/tags?limit=3"; path != ""; pages++ {
			var l storageapiv1.TagList
			r := e.do("GET", path, token, "")
			r.decode(t, http.StatusOK, &l)
			for _, tag := range l.Tags {
				name := strings.TrimPrefix(tag.Name, "refs/tags/")
				got[name] = string(tag.Signature.State)
				checkResult(t, tag.Signature, k, account)
				annotated := name != "light" && name != "blob"
				if annotated != (tag.TargetOid != nil && tag.Tagger != nil) || string(tag.NameRaw) != tag.Name {
					t.Errorf("%s: %+v", name, tag)
				}
				if annotated && (tag.Tagger.Name != "T" || tag.Tagger.Email != "t@example.com" || tag.Tagger.Time != 1700000000 || tag.Tagger.TzOffset != "+0200") {
					t.Errorf("%s: tagger %+v", name, *tag.Tagger)
				}
				if name == "nested" && *tag.TargetOid != inner {
					t.Errorf("nested: target %s, want the inner tag %s", *tag.TargetOid, inner)
				}
			}
			path = nextLink(t, r)
		}
		if a, b := mustJSON(t, got), mustJSON(t, want); a != b || pages != 3 {
			t.Errorf("%q: got %s in %d pages, want %s in 3", token, a, pages, b)
		}
	}

	for query, n := range map[string]int{"?prefix=refs/tags/v": 1, "?prefix=refs/heads/": 0, "?prefix=refs/": 7, "?prefix=v2": 0} {
		var l storageapiv1.TagList
		r := e.do("GET", appPath+"/tags"+query, "alice", "")
		if r.decode(t, http.StatusOK, &l); len(l.Tags) != n || l.Tags == nil {
			t.Errorf("%s: %d tags, want %d", query, len(l.Tags), n)
		}
	}
	if r := e.do("GET", appPath+"/tags?limit=0", "alice", ""); r.status != http.StatusUnprocessableEntity {
		t.Errorf("limit 0: %d", r.status)
	}
}

func mustJSON(t *testing.T, m map[string]string) string {
	t.Helper()
	b, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
