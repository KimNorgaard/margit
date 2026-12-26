package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// MaxRefPolicyRules is the most rules that a ref policy can have. Decoders check
// it in the stored bytes, because decoding allocates every rule.
const MaxRefPolicyRules = 100

// MaxRefPolicyJSON is the most bytes that the rules of a ref policy take as JSON.
// It leaves 4 KiB of the Storage API's 64 KiB request body for the rest of a
// request that sets the rules. Decoders apply it to the stored policy too, which
// is smaller than the JSON if it has rules, because decoding copies every name.
const MaxRefPolicyJSON = 60 << 10

const maxRequiredApprovals = 100

// ErrRefPolicy means a ref policy is missing or invalid. Its errors give the
// position of a rule and never its ref name, which can have any length.
var ErrRefPolicy = errors.New("manifest: invalid ref policy")

// CheckRefPolicy returns ErrRefPolicy unless p is a valid ref policy. One invalid
// rule refuses the whole policy. A policy without rules is valid, and a nil one
// isn't. See docs/adr/0093-ref-policy.md.
func CheckRefPolicy(p *margitv1.RefPolicy) error {
	switch {
	case p == nil:
		return fmt.Errorf("%w: missing", ErrRefPolicy)
	case len(p.ProtoReflect().GetUnknown()) > 0:
		return fmt.Errorf("%w: unknown field", ErrRefPolicy)
	case !ulid.Valid(p.GetRevision()):
		return fmt.Errorf("%w: revision isn't a ULID", ErrRefPolicy)
	case len(p.GetRules()) > MaxRefPolicyRules:
		return fmt.Errorf("%w: more than %d rules", ErrRefPolicy, MaxRefPolicyRules)
	}

	// Strictly increasing names make each branch unique.
	var prev []byte
	refBytes := 0
	for i, r := range p.GetRules() {
		var reason string
		switch {
		case len(r.ProtoReflect().GetUnknown()) > 0:
			reason = "unknown field"
		case !bytes.HasPrefix(r.GetRef(), []byte("refs/heads/")) || !refname.Valid(r.GetRef()):
			reason = "ref isn't a valid name under refs/heads/"
		case r.GetRequiredApprovals() > maxRequiredApprovals:
			reason = fmt.Sprintf("required_approvals isn't 0 to %d", maxRequiredApprovals)
		case bytes.Compare(prev, r.GetRef()) >= 0:
			reason = "ref isn't after the one before it"
		}
		if reason != "" {
			return fmt.Errorf("%w: rule %d: %s", ErrRefPolicy, i, reason)
		}

		// The JSON is always longer than the names, so this refuses nothing that
		// fits, and it bounds what rulesJSONSize allocates. Adding first could
		// overflow a 32-bit int.
		if len(r.GetRef()) > MaxRefPolicyJSON-refBytes {
			return fmt.Errorf("%w: rules are over %d bytes as JSON", ErrRefPolicy, MaxRefPolicyJSON)
		}
		refBytes += len(r.GetRef())
		prev = r.GetRef()
	}

	n, err := rulesJSONSize(p.GetRules())
	if err != nil {
		return fmt.Errorf("%w: rules as JSON: %w", ErrRefPolicy, err)
	}
	if n > MaxRefPolicyJSON {
		return fmt.Errorf("%w: rules are over %d bytes as JSON", ErrRefPolicy, MaxRefPolicyJSON)
	}
	return nil
}

// rulesJSONSize returns the size of rules as compact JSON, with ref names in the
// form of docs/adr/0034-storage-api-git-read.md. Stored policies depend on the
// result, so a new rule field must not change it for rules that don't use it.
func rulesJSONSize(rules []*margitv1.RefPolicyRule) (int, error) {
	type rule struct {
		Ref               string `json:"ref"`
		RefRaw            []byte `json:"ref_raw"`
		RequiredApprovals uint64 `json:"required_approvals"`
	}
	out := make([]rule, len(rules))
	for i, r := range rules {
		out[i] = rule{strings.ToValidUTF8(string(r.GetRef()), "\uFFFD"), r.GetRef(), r.GetRequiredApprovals()}
	}

	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return 0, err
	}
	return b.Len() - len("\n"), nil
}

// encodeRefPolicy is Encode for a version 4 manifest of repoID. It never
// upgrades another version. Only tests call it until the release that accepts
// version 4, and production code refuses that version until then.
func encodeRefPolicy(repoID string, m *margitv1.Manifest) ([]byte, error) {
	if err := validateRefPolicy(repoID, m); err != nil {
		return nil, err
	}
	return seal(m, refPolicyVersion)
}

// decodeRefPolicy is Decode for a version 4 manifest of repoID, and refuses
// every other version. Only tests call it, for the reason encodeRefPolicy gives.
func decodeRefPolicy(repoID string, b []byte) (*margitv1.Manifest, error) {
	m, err := open(b, refPolicyVersion)
	if err != nil {
		return nil, err
	}
	if err := validateRefPolicy(repoID, m); err != nil {
		return nil, err
	}
	return m, nil
}

func validateRefPolicy(repoID string, m *margitv1.Manifest) error {
	if v := m.GetSchemaVersion(); v != refPolicyVersion {
		return fmt.Errorf("%w: %d", ErrSchemaVersion, v)
	}
	if err := CheckRefPolicy(m.GetRefPolicy()); err != nil {
		return fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if m.GetReview() != nil {
		if err := CheckReview(repoID, m); err != nil {
			return fmt.Errorf("%w: review state: %w", ErrCorrupt, err)
		}
	}
	if err := checkUnknown(m); err != nil {
		return err
	}
	return checkRefs(m)
}
