package manifest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/reviewindex"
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

// MaxRefPolicyChecks is the most required checks that the rules of a ref policy
// can hold together, counting a pair again in every rule that names it. Decoders
// check it in the stored bytes, as they do MaxRefPolicyRules.
const MaxRefPolicyChecks = MaxRefPolicyRules * maxRuleChecks

const (
	maxRequiredApprovals = 100

	maxRuleChecks    = 20
	maxDistinctPairs = 100
)

// ErrRefPolicy means a ref policy is missing or invalid. Its errors give the
// position of a rule and never its ref name, which can have any length.
var ErrRefPolicy = errors.New("manifest: invalid ref policy")

// CheckRefPolicy returns ErrRefPolicy unless p is a valid ref policy. One invalid
// rule refuses the whole policy. A policy without rules is valid, and a nil one
// isn't. See docs/adr/0093-ref-policy.md and
// docs/adr/0098-required-status-checks.md.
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
	nameBytes := 0
	pairs := map[checkPair]bool{}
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
		default:
			reason = checkRequiredChecks(r.GetRequiredChecks())
		}
		if reason != "" {
			return fmt.Errorf("%w: rule %d: %s", ErrRefPolicy, i, reason)
		}

		// The JSON is always longer than the names, so this refuses nothing that
		// fits, and it bounds what rulesJSONSize allocates. Adding first could
		// overflow a 32-bit int.
		if len(r.GetRef()) > MaxRefPolicyJSON-nameBytes {
			return fmt.Errorf("%w: rules are over %d bytes as JSON", ErrRefPolicy, MaxRefPolicyJSON)
		}
		nameBytes += len(r.GetRef())
		prev = r.GetRef()

		// checkRequiredChecks bounds the length and the number of these names.
		for _, c := range r.GetRequiredChecks() {
			nameBytes += len(c.GetContext()) + len(c.GetReporter())
			pairs[checkPair{c.GetContext(), c.GetReporter()}] = true
		}
		if nameBytes > MaxRefPolicyJSON {
			return fmt.Errorf("%w: rules are over %d bytes as JSON", ErrRefPolicy, MaxRefPolicyJSON)
		}
		if len(pairs) > maxDistinctPairs {
			return fmt.Errorf("%w: more than %d distinct required checks", ErrRefPolicy, maxDistinctPairs)
		}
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

type checkPair struct{ context, reporter string }

// checkRequiredChecks returns why the required checks of one rule are invalid, or
// "" if they are valid. The reason never contains a name.
func checkRequiredChecks(checks []*margitv1.RequiredCheck) string {
	if len(checks) > maxRuleChecks {
		return fmt.Sprintf("more than %d required checks", maxRuleChecks)
	}
	for i, c := range checks {
		var reason string
		switch {
		case len(c.ProtoReflect().GetUnknown()) > 0:
			reason = "unknown field"
		case !reviewindex.ValidCheckContext(c.GetContext()):
			reason = "invalid context"
		case !reviewindex.ValidReporter(c.GetReporter()):
			reason = "reporter isn't a service account"
		case i > 0 && cmp.Or(cmp.Compare(checks[i-1].GetContext(), c.GetContext()), cmp.Compare(checks[i-1].GetReporter(), c.GetReporter())) >= 0:
			reason = "pair isn't after the one before it"
		}
		if reason != "" {
			return fmt.Sprintf("required check %d: %s", i, reason)
		}
	}
	return ""
}

// rulesJSONSize returns the size of rules as compact JSON, with ref names in the
// form of docs/adr/0034-storage-api-git-read.md. Stored policies depend on the
// result, so a new rule field must not change it for rules that don't use it.
func rulesJSONSize(rules []*margitv1.RefPolicyRule) (int, error) {
	type check struct {
		Context  string `json:"context"`
		Reporter string `json:"reporter"`
	}
	type rule struct {
		Ref               string  `json:"ref"`
		RefRaw            []byte  `json:"ref_raw"`
		RequiredApprovals uint64  `json:"required_approvals"`
		RequiredChecks    []check `json:"required_checks,omitempty"`
	}
	out := make([]rule, len(rules))
	for i, r := range rules {
		out[i] = rule{strings.ToValidUTF8(string(r.GetRef()), "\uFFFD"), r.GetRef(), r.GetRequiredApprovals(), nil}
		for _, c := range r.GetRequiredChecks() {
			out[i].RequiredChecks = append(out[i].RequiredChecks, check{c.GetContext(), c.GetReporter()})
		}
	}

	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return 0, err
	}
	return b.Len() - len("\n"), nil
}
