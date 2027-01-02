package openfga_test

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/openfga"
)

type authorizationModel struct {
	SchemaVersion   string           `json:"schema_version"`
	TypeDefinitions []typeDefinition `json:"type_definitions"`
}

type typeDefinition struct {
	Type      string             `json:"type"`
	Relations map[string]rewrite `json:"relations"`
	Metadata  struct {
		Relations map[string]struct {
			DirectTypes []directType `json:"directly_related_user_types"`
		} `json:"relations"`
	} `json:"metadata"`
}

type directType struct {
	Type     string    `json:"type"`
	Relation string    `json:"relation"`
	Wildcard *struct{} `json:"wildcard"`
}

type relationRef struct {
	Relation string `json:"relation"`
}

type children struct {
	Child []rewrite `json:"child"`
}

type rewrite struct {
	This           *struct{}    `json:"this"`
	Computed       *relationRef `json:"computedUserset"`
	TupleToUserset *struct {
		Tupleset relationRef `json:"tupleset"`
		Computed relationRef `json:"computedUserset"`
	} `json:"tupleToUserset"`
	Union        *children `json:"union"`
	Intersection *children `json:"intersection"`
}

func decode(t *testing.T) map[string]typeDefinition {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(openfga.Model()))
	dec.DisallowUnknownFields()
	var m authorizationModel
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		t.Fatalf("data after the model: %v", err)
	}
	if m.SchemaVersion != "1.1" {
		t.Errorf("schema version %q, want 1.1", m.SchemaVersion)
	}
	types := make(map[string]typeDefinition)
	for _, d := range m.TypeDefinitions {
		if _, ok := types[d.Type]; ok {
			t.Errorf("type %s is defined twice", d.Type)
		}
		types[d.Type] = d
	}
	return types
}

// render writes a rewrite in the notation of OpenFGA's modeling language, with
// every nested set in parentheses and the direct types in brackets.
func render(t *testing.T, r rewrite, direct []directType) string {
	t.Helper()
	var forms []string
	if r.This != nil {
		names := make([]string, 0, len(direct))
		for _, d := range direct {
			name := d.Type
			if d.Relation != "" {
				name += "#" + d.Relation
			}
			if d.Wildcard != nil {
				name += ":*"
			}
			names = append(names, name)
		}
		forms = append(forms, "["+strings.Join(names, ", ")+"]")
	}
	if r.Computed != nil {
		forms = append(forms, r.Computed.Relation)
	}
	if r.TupleToUserset != nil {
		forms = append(forms, r.TupleToUserset.Computed.Relation+" from "+r.TupleToUserset.Tupleset.Relation)
	}
	for op, set := range map[string]*children{" or ": r.Union, " and ": r.Intersection} {
		if set == nil {
			continue
		}
		var parts []string
		for _, c := range set.Child {
			part := render(t, c, direct)
			if c.Union != nil || c.Intersection != nil {
				part = "(" + part + ")"
			}
			parts = append(parts, part)
		}
		forms = append(forms, strings.Join(parts, op))
	}
	if len(forms) != 1 {
		t.Fatalf("a rewrite has %d forms, want 1: %q", len(forms), forms)
	}
	return forms[0]
}

func TestModelRelations(t *testing.T) {
	want := map[string]map[string]string{
		"user":     {},
		"revision": {},
		"organization": {
			"initialized":     "[user:*]",
			"revision":        "[revision]",
			"owner":           "[user]",
			"ordinary_member": "[user]",
			"member":          "owner or ordinary_member",
		},
		"team_name": {
			"organization": "[organization]",
		},
		"team": {
			"organization":    "[organization]",
			"name":            "[team_name]",
			"active":          "[user:*]",
			"assigned_member": "[user]",
			"member":          "assigned_member and active and member from organization",
		},
		"repository": {
			"organization":   "[organization]",
			"direct_reader":  "[user]",
			"direct_writer":  "[user]",
			"direct_admin":   "[user]",
			"team_reader":    "[team#member]",
			"team_writer":    "[team#member]",
			"team_admin":     "[team#member]",
			"granted_admin":  "direct_admin or (team_admin and member from organization)",
			"granted_writer": "direct_writer or (team_writer and member from organization) or granted_admin",
			"granted_reader": "direct_reader or (team_reader and member from organization) or granted_writer",
			"can_read":       "granted_reader and initialized from organization",
			"can_write":      "granted_writer and initialized from organization",
			"can_admin":      "granted_admin and initialized from organization",
		},
	}

	types := decode(t)
	if got, want := slices.Sorted(maps.Keys(types)), slices.Sorted(maps.Keys(want)); !slices.Equal(got, want) {
		t.Errorf("types %q, want %q", got, want)
	}
	for name, d := range types {
		got := make(map[string]string)
		for rel, r := range d.Relations {
			got[rel] = render(t, r, d.Metadata.Relations[rel].DirectTypes)
		}
		if !maps.Equal(got, want[name]) {
			t.Errorf("type %s has relations\n%q\nwant\n%q", name, got, want[name])
		}
	}
}

// OpenFGA refuses a model with a dangling reference, or with direct types on a
// relation that takes no tuples.
func TestModelReferences(t *testing.T) {
	types := decode(t)
	has := func(typ, rel string) bool {
		_, ok := types[typ].Relations[rel]
		return ok
	}
	for name, d := range types {
		if got, want := slices.Sorted(maps.Keys(d.Metadata.Relations)), slices.Sorted(maps.Keys(d.Relations)); !slices.Equal(got, want) {
			t.Errorf("type %s has metadata for %q, want %q", name, got, want)
		}

		var check func(rel string, r rewrite)
		check = func(rel string, r rewrite) {
			if r.Computed != nil && !has(name, r.Computed.Relation) {
				t.Errorf("%s#%s names the missing relation %s", name, rel, r.Computed.Relation)
			}
			if ttu := r.TupleToUserset; ttu != nil {
				parents := d.Metadata.Relations[ttu.Tupleset.Relation].DirectTypes
				if len(parents) == 0 {
					t.Errorf("%s#%s follows %s, which takes no tuples", name, rel, ttu.Tupleset.Relation)
				}
				for _, p := range parents {
					if p.Relation != "" || p.Wildcard != nil || !has(p.Type, ttu.Computed.Relation) {
						t.Errorf("%s#%s can't follow %s to %s#%s", name, rel, ttu.Tupleset.Relation, p.Type, ttu.Computed.Relation)
					}
				}
			}
			for _, set := range []*children{r.Union, r.Intersection} {
				if set == nil {
					continue
				}
				for _, c := range set.Child {
					check(rel, c)
				}
			}
		}
		for rel, r := range d.Relations {
			check(rel, r)
			direct := d.Metadata.Relations[rel].DirectTypes
			if (r.This != nil) != (len(direct) > 0) {
				t.Errorf("%s#%s has direct types %v, which doesn't match its rewrite", name, rel, direct)
			}
			for _, dt := range direct {
				if _, ok := types[dt.Type]; !ok || dt.Relation != "" && !has(dt.Type, dt.Relation) {
					t.Errorf("%s#%s accepts the undefined %s#%s", name, rel, dt.Type, dt.Relation)
				}
			}
		}
	}
}
