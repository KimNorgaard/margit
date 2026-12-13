package storageapi

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestRoutesMatchDocument fails for a route the OpenAPI document doesn't
// list and for an operation no route serves, so the document can't drift
// from the router.
func TestRoutesMatchDocument(t *testing.T) {
	b, err := os.ReadFile("../../../pkg/api/storageapi/v1/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]jsontext.Value `json:"paths"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	got := documentOps(t, doc.Paths)
	want := routeOps()
	for op := range want {
		if !got[op] {
			t.Errorf("route %q is missing from the document", op)
		}
	}
	for op := range got {
		if !want[op] {
			t.Errorf("document operation %q has no route", op)
		}
	}
}

// routeOps returns "METHOD /path" for every route, with a {name...} wildcard
// written as the {name} parameter OpenAPI has.
func routeOps() map[string]bool {
	ops := map[string]bool{}
	for _, rt := range routes {
		ops[strings.ReplaceAll(rt.pattern, "...}", "}")] = true
	}
	return ops
}

// documentOps returns "METHOD /path" for every operation in paths. A HEAD
// operation needs a GET on the same path, because ServeMux answers HEAD with
// the GET handler, and it isn't returned.
func documentOps(t *testing.T, paths map[string]map[string]jsontext.Value) map[string]bool {
	t.Helper()
	methods := []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}
	ops := map[string]bool{}
	for p, item := range paths {
		for key := range item {
			if !slices.Contains(methods, key) {
				continue
			}
			if key == "head" {
				if _, ok := item["get"]; !ok {
					t.Errorf("document path %q has HEAD without GET", p)
				}
				continue
			}
			ops[strings.ToUpper(key)+" "+p] = true
		}
	}
	if len(ops) == 0 {
		t.Fatal("no operations in the document")
	}
	return ops
}
