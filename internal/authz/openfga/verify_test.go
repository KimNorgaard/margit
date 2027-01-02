package openfga_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authz/openfga"
	"github.com/KimNorgaard/margit/internal/ulid"
)

const modelID = "01MBAS9SWHHZXA9YM1199DN1VA"

// served returns the response of OpenFGA 1.23.1 for the shipped model, with
// every empty field that the server adds. It is on one line.
func served() string {
	m := strings.NewReplacer(
		`"schema_version"`, `"id": "`+modelID+`", "conditions": {}, "schema_version"`,
		`{"type": "user"},`, `{"type": "user", "relations": {}, "metadata": null},`,
		`{"type": "revision"},`, `{"type": "revision", "relations": {}, "metadata": null},`,
		`"metadata": {`, `"metadata": {"module": "", "source_info": null,`,
		`{"directly_related_user_types"`, `{"module": "", "source_info": null, "directly_related_user_types"`,
		`[{"type"`, `[{"condition": "", "type"`,
		`{"relation"`, `{"object": "", "relation"`,
	).Replace(openfga.Model())
	return `{"authorization_model": ` + strings.Join(strings.Fields(m), " ") + `}`
}

func TestVerifyModel(t *testing.T) {
	bare := `{"authorization_model": ` + strings.Replace(openfga.Model(), `{`, `{"id": "`+modelID+`",`, 1) + `}`
	for name, response := range map[string]string{"with defaults": served(), "without defaults": bare} {
		if err := openfga.VerifyModel(modelID, []byte(response)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVerifyModelRefusesInvalidPin(t *testing.T) {
	for _, id := range []string{"", "latest", strings.ToLower(modelID)} {
		response := strings.Replace(served(), modelID, id, 1)
		err := openfga.VerifyModel(id, []byte(response))
		if err == nil || !strings.Contains(err.Error(), "not a ULID") {
			t.Errorf("pin %q: got error %v", id, err)
		}
	}
}

func TestVerifyModelRefusesChanges(t *testing.T) {
	const (
		this     = `"initialized": {"this": {}}`
		owner    = `{"computedUserset": {"object": "", "relation": "owner"}}`
		ordinary = `{"computedUserset": {"object": "", "relation": "ordinary_member"}}`
	)
	// An empty old replaces the whole response.
	tests := []struct{ name, old, replacement, wantErr string }{
		{"empty response", ``, ``, "decode the model response"},
		{"null response", ``, `null`, "must hold authorization_model"},
		{"null model", ``, `{"authorization_model": null}`, "must hold authorization_model"},
		{"trailing data", ``, served() + `{}`, "decode the model response"},
		{"extra envelope field", `{"authorization_model"`, `{"code": "", "authorization_model"`, "nothing else"},
		{"other ID", modelID, "01MBAS9SWHHZXA9YM1199DN1VB", "have the pinned model ID"},
		{"null ID", `"id": "` + modelID + `"`, `"id": null`, "have the pinned model ID"},
		{"missing ID", `"id": "` + modelID + `",`, ``, "have the pinned model ID"},
		{"duplicate relation", this, this + `, ` + this, "duplicate"},
		{"duplicate default", `"conditions": {}`, `"conditions": {}, "conditions": {}`, "duplicate"},

		{"schema version", `"1.1"`, `"1.2"`, `schema_version is not "1.1"`},
		{"schema version type", `"1.1"`, `1.1`, `schema_version is not "1.1"`},
		{"key case", `"schema_version"`, `"Schema_Version"`, `lacks "schema_version"`},
		{"child order", owner + `, ` + ordinary, ordinary + `, ` + owner, "computedUserset/relation is not"},
		{"missing child", owner + `, `, ``, "not an array of 2"},
		{"operator", `"intersection"`, `"union"`, `lacks "intersection"`},
		{"missing relation", this + `,`, ``, `lacks "initialized"`},
		{"null this", this, `"initialized": {"this": null}`, "initialized/this is not an object"},
		{"filled this", this, `"initialized": {"this": {"x": 1}}`, `unexpected field "x"`},
		{"missing wildcard", `, "wildcard": {}`, ``, `lacks "wildcard"`},
		{"null wildcard", `"wildcard": {}`, `"wildcard": null`, "wildcard is not an object"},
		{"added wildcard", `"type": "user"}]`, `"type": "user", "wildcard": {}}]`, `unexpected field "wildcard"`},
		{"null direct types", `"directly_related_user_types": []`, `"directly_related_user_types": null`, "not an array of 0"},
		{"added direct type", `"directly_related_user_types": []`, `"directly_related_user_types": [{"type": "user"}]`, "not an array of 0"},

		{"conditions", `"conditions": {}`, `"conditions": {"x": {}}`, `unexpected field "conditions"`},
		{"null conditions", `"conditions": {}`, `"conditions": null`, `unexpected field "conditions"`},
		{"relations", `"relations": {}`, `"relations": {"x": {"this": {}}}`, `unexpected field "relations"`},
		{"metadata", `"metadata": null`, `"metadata": {}`, `unexpected field "metadata"`},
		{"module", `"module": ""`, `"module": "x"`, `unexpected field "module"`},
		{"source info", `"source_info": null`, `"source_info": {}`, `unexpected field "source_info"`},
		{"condition", `"condition": ""`, `"condition": "x"`, `unexpected field "condition"`},
		{"object", `"object": ""`, `"object": "x"`, `unexpected field "object"`},
		{"unknown field", `"conditions": {}`, `"conditions": {}, "x": null`, `unexpected field "x"`},
		{"default as a relation name", this, this + `, "relations": {}`, `unexpected field "relations"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := tt.replacement
			if tt.old != "" {
				response = strings.Replace(served(), tt.old, tt.replacement, 1)
			}
			if response == served() {
				t.Fatal("the change doesn't apply")
			}
			err := openfga.VerifyModel(modelID, []byte(response))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("got error %v, want one with %q", err, tt.wantErr)
			}
		})
	}
}

func TestVerifyModelErrorsOmitServedValues(t *testing.T) {
	const canary = "untrusted-value"
	for _, old := range []string{`"` + modelID + `"`, `"1.1"`} {
		for _, value := range []string{`"` + canary + `"`, `{"x": ["` + canary + `"]}`} {
			err := openfga.VerifyModel(modelID, []byte(strings.Replace(served(), old, value, 1)))
			if err == nil || strings.Contains(err.Error(), canary) {
				t.Errorf("%s replaced by %s: got error %v", old, value, err)
			}
		}
	}
}

func FuzzVerifyModel(f *testing.F) {
	f.Add(modelID, []byte(served()))
	for _, id := range []string{"", "latest", strings.ToLower(modelID), "8" + modelID[1:]} {
		f.Add(id, []byte(strings.Replace(served(), modelID, id, 1)))
	}
	nested := strings.Repeat(`{"x":`, 1000) + `null` + strings.Repeat(`}`, 1000)
	for _, response := range []string{
		``,
		`null`,
		`{"authorization_model": `,
		`{"authorization_model": {"id": ["` + modelID + `"]}}`,
		served() + `{}`,
		nested,
		strings.Replace(served(), `"conditions": {}`, `"conditions": `+nested, 1),
	} {
		f.Add(modelID, []byte(response))
	}
	f.Fuzz(func(t *testing.T, id string, response []byte) {
		if openfga.VerifyModel(id, response) != nil {
			return
		}
		if !ulid.Valid(id) {
			t.Fatalf("accepted the invalid pin %q", id)
		}
		var got struct {
			Model struct {
				ID string `json:"id"`
			} `json:"authorization_model"`
		}
		if err := json.Unmarshal(response, &got); err != nil || got.Model.ID != id {
			t.Fatalf("accepted model ID %q for pin %q, error %v", got.Model.ID, id, err)
		}
	})
}
