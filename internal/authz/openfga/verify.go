package openfga

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"reflect"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// VerifyModel checks that response, the body of OpenFGA's
// ReadAuthorizationModel, holds the model with the pinned ID and that it equals
// [Model]. Key order doesn't matter, array order does. Any difference is an
// error, except for the empty fields in [serverDefaults]. The caller limits the
// size of response.
func VerifyModel(id string, response []byte) error {
	if !ulid.Valid(id) {
		return fmt.Errorf("openfga: pinned model ID %q is not a ULID", id)
	}

	// Unmarshal from encoding/json/v2 refuses duplicate keys, invalid UTF-8 and
	// data after the value.
	var got, want map[string]any
	if err := json.Unmarshal(response, &got); err != nil {
		return fmt.Errorf("openfga: decode the model response: %w", err)
	}
	if err := json.Unmarshal([]byte(model), &want); err != nil {
		return fmt.Errorf("openfga: decode the shipped model: %w", err)
	}

	served, ok := got["authorization_model"].(map[string]any)
	if !ok || len(got) != 1 {
		return errors.New("openfga: the response must hold authorization_model and nothing else")
	}
	if served["id"] != id {
		return fmt.Errorf("openfga: the response doesn't have the pinned model ID %s", id)
	}
	delete(served, "id")

	if err := compare("/", served, want); err != nil {
		return fmt.Errorf("openfga: model %s differs from the shipped model: %w", id, err)
	}
	return nil
}

// compare returns an error naming the first difference it finds. The path at
// joins the keys that lead to the values and leaves out array positions.
func compare(at string, got, want any) error {
	switch want := want.(type) {
	case map[string]any:
		got, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s is not an object", at)
		}
		for key, w := range want {
			g, ok := got[key]
			if !ok {
				return fmt.Errorf("%s lacks %q", at, key)
			}
			if err := compare(path.Join(at, key), g, w); err != nil {
				return err
			}
		}
		defaults := serverDefaults(at)
		for key, g := range got {
			if _, ok := want[key]; ok {
				continue
			}
			if d, ok := defaults[key]; !ok || !reflect.DeepEqual(g, d) {
				return fmt.Errorf("%s has the unexpected field %q", at, key)
			}
		}
	case []any:
		got, ok := got.([]any)
		if !ok || len(got) != len(want) {
			return fmt.Errorf("%s is not an array of %d elements", at, len(want))
		}
		for i := range want {
			if err := compare(at, got[i], want[i]); err != nil {
				return err
			}
		}
	default:
		if got != want {
			return fmt.Errorf("%s is not %#v", at, want)
		}
	}
	return nil
}

// serverDefaults returns the empty fields that OpenFGA 1.23.1 adds to the
// object at a path when the written model leaves them out.
//
// They depend on the path because relation names are keys too. Accepting
// "relations": {} everywhere would let a relation of that name through.
func serverDefaults(at string) map[string]any {
	const types = "/type_definitions"
	switch {
	case at == "/":
		return map[string]any{"conditions": map[string]any{}}
	case at == types:
		return map[string]any{"relations": map[string]any{}, "metadata": nil}
	case at == types+"/metadata", path.Dir(at) == types+"/metadata/relations":
		return map[string]any{"module": "", "source_info": nil}
	case path.Base(at) == "directly_related_user_types":
		return map[string]any{"condition": ""}
	case path.Base(at) == "computedUserset", path.Base(at) == "tupleset":
		return map[string]any{"object": ""}
	}
	return nil
}
