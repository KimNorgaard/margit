package storageapi_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestUsage(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	var packBytes, indexBytes uint64
	for _, p := range m.GetPacks() {
		packBytes += p.GetData().GetSize()
		indexBytes += p.GetIndex().GetSize()
	}
	want := storageapiv1.Usage{
		Seq: "8", Refs: "4", Packs: "2", PackBytes: fmt.Sprint(packBytes), IndexBytes: fmt.Sprint(indexBytes),
		PendingEntries: "4", Checkpointed: true,
	}
	var got storageapiv1.Usage
	v.do("GET", "/-/api/v1/repos/acme/app/usage", "admin", "").decode(t, http.StatusOK, &got)
	if len(m.GetRefs()) != 4 || len(m.GetEntries()) != 4 || packBytes == indexBytes || got != want {
		t.Errorf("usage %v, want %v", &got, want)
	}

	// A new repository has no packs or checkpoint.
	v.repo("acme", "empty", false)
	got = storageapiv1.Usage{}
	v.do("GET", "/-/api/v1/repos/acme/empty/usage", "admin", "").decode(t, http.StatusOK, &got)
	if got != (storageapiv1.Usage{Seq: "1", Refs: "0", Packs: "0", PackBytes: "0", IndexBytes: "0", PendingEntries: "1"}) {
		t.Errorf("empty repository: usage %v", &got)
	}
}

func TestUsageRefused(t *testing.T) {
	v := newVerifyEnv(t)
	// A missing repository answers the same, so only a host admin learns
	// which repositories exist.
	for _, repo := range []string{"app", "ghost"} {
		for who, want := range map[string]int{"": http.StatusUnauthorized, "acmeadmin": http.StatusForbidden, "appreader": http.StatusForbidden} {
			if r := v.do("GET", "/-/api/v1/repos/acme/"+repo+"/usage", who, ""); r.status != want {
				t.Errorf("%q on %s: status %d, want %d", who, repo, r.status, want)
			}
		}
	}
	if r := v.do("GET", "/-/api/v1/repos/acme/ghost/usage", "admin", ""); r.status != http.StatusNotFound {
		t.Errorf("missing repository: status %d, want 404", r.status)
	}
	v.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(v.id), Fault: fake.Fail(errors.New("boom"))})
	if r := v.do("GET", "/-/api/v1/repos/acme/app/usage", "admin", ""); r.status != http.StatusInternalServerError {
		t.Errorf("manifest error: status %d, want 500", r.status)
	}
}
