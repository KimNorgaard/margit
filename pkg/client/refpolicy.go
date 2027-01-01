package client

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// refPolicyLimit bounds the bytes read from a ref policy. Its rules have at most
	// 60 KiB as JSON (Spec 13 section 6.3), and up to 6 times that if the server escapes
	// every character.
	refPolicyLimit = 512 << 10

	// signersVersion is the only ssh_signers_version that the client understands.
	signersVersion = 1

	maxPolicyRules       = 100
	maxRequiredApprovals = 100
	maxRuleChecks        = 20
	maxRuleSigners       = 100
)

// keyFingerprint matches a SHA-256 in unpadded base64. The last character has only 4
// significant bits, so only 16 characters are canonical there.
var keyFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{42}[AEIMQUYcgkosw048]$`)

// refuseNull is for a response in which a null would decode like a member that was left
// out. ErrUnsupported selects the default decoding.
var refuseNull = json.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ any) error {
	if dec.PeekKind() == jsontext.KindNull {
		return errors.New("unexpected null")
	}
	return errors.ErrUnsupported
})

// GetRefPolicy reads the whole ref policy of a repository. Revision and every rule's Ref
// and RequiredApprovals are never nil. Revision is "" and Rules is empty if no policy was
// ever set. RefRaw is the name that identifies a branch, because two can have the same Ref.
//
// A caller can change the rules and send the policy back, which replaces all of them. The
// client therefore refuses an answer that it can't represent in full, such as one with an
// unknown member or SSH signer pins of another version, and one with a missing or
// malformed value, a duplicate or a list out of order. A response over the size limit is
// ErrTooLarge.
//
// An anonymous caller gets a 401 *Error for a policy with pins, also in a public
// repository. A caller must not take an error, such as a 404, to mean that the repository
// has no policy.
func (c *Client) GetRefPolicy(ctx context.Context, org, repo string) (*storageapiv1.RefPolicy, error) {
	p, err := repoPath(org, repo, "/ref-policy")
	if err != nil {
		return nil, err
	}
	var policy storageapiv1.RefPolicy
	if _, err := c.getLimited(ctx, p, refPolicyLimit, &policy, json.RejectUnknownMembers(true), json.WithUnmarshalers(refuseNull)); err != nil {
		return nil, err
	}
	if err := checkRefPolicy(&policy); err != nil {
		return nil, fmt.Errorf("client: GET %s: %w", p, err)
	}
	return &policy, nil
}

// checkRefPolicy returns an error unless p is complete and every value has its form. The
// limits on a whole policy, such as the one on distinct pins, are left to the server.
func checkRefPolicy(p *storageapiv1.RefPolicy) error {
	switch {
	case p.Revision == nil || p.Rules == nil:
		return errors.New("ref policy without revision or rules")
	case *p.Revision != "" && !ulidForm.MatchString(*p.Revision):
		return errors.New("ref policy with a malformed revision")
	case *p.Revision == "" && len(p.Rules) != 0:
		return errors.New("ref policy with rules and no revision")
	case len(p.Rules) > maxPolicyRules:
		return fmt.Errorf("ref policy with more than %d rules", maxPolicyRules)
	case p.SshSignersVersion != nil && *p.SshSignersVersion != signersVersion:
		return fmt.Errorf("ref policy with unsupported ssh_signers_version %d", *p.SshSignersVersion)
	}

	pinned := false
	var prev []byte
	for i := range p.Rules {
		r := &p.Rules[i]
		if reason := badRule(r); reason != "" {
			return fmt.Errorf("ref policy rule %d: %s", i, reason)
		}

		// The order also shows that no branch has two rules.
		if bytes.Compare(prev, r.RefRaw) >= 0 {
			return fmt.Errorf("ref policy rule %d: ref_raw isn't after the one before it", i)
		}
		prev = r.RefRaw
		pinned = pinned || r.RequiredSshSigners != nil
	}
	if pinned != (p.SshSignersVersion != nil) {
		return errors.New("ref policy with only one of ssh_signers_version and required_ssh_signers")
	}
	return nil
}

// badRule returns what is wrong with r, or "".
func badRule(r *storageapiv1.RefPolicyRule) string {
	switch {
	case !bytes.HasPrefix(r.RefRaw, []byte(branchPrefix)) || badRefName.Match(r.RefRaw):
		return "missing or malformed ref_raw"
	case r.Ref == nil || *r.Ref != strings.ToValidUTF8(string(r.RefRaw), "\uFFFD"):
		return "ref is missing or names another branch than ref_raw"
	case r.RequiredApprovals == nil || *r.RequiredApprovals > maxRequiredApprovals:
		return "missing or malformed required_approvals"
	}
	if r.RequiredChecks != nil {
		if n := len(*r.RequiredChecks); n == 0 || n > maxRuleChecks {
			return fmt.Sprintf("%d required checks", n)
		}
		var prev storageapiv1.RequiredCheck
		for _, check := range *r.RequiredChecks {
			account, ok := strings.CutPrefix(check.Reporter, "serviceaccount:")
			if !ok || !validOrg(account) || !validCheckContext(check.Context) {
				return "missing or malformed value in required_checks"
			}
			if cmp.Or(cmp.Compare(prev.Context, check.Context), cmp.Compare(prev.Reporter, check.Reporter)) >= 0 {
				return "required_checks has a duplicate or is out of order"
			}
			prev = check
		}
	}
	if r.RequiredSshSigners != nil {
		if n := len(*r.RequiredSshSigners); n == 0 || n > maxRuleSigners {
			return fmt.Sprintf("%d required SSH signers", n)
		}
		var prevAccount string
		var prevKey []byte
		for _, pin := range *r.RequiredSshSigners {
			if !ulidForm.MatchString(pin.AccountId) || !keyFingerprint.MatchString(pin.Fingerprint) {
				return "missing or malformed value in required_ssh_signers"
			}

			// Base64 text doesn't sort like the bytes that it encodes.
			key, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(pin.Fingerprint, "SHA256:"))
			if err != nil {
				return "malformed fingerprint in required_ssh_signers"
			}
			if cmp.Or(cmp.Compare(prevAccount, pin.AccountId), bytes.Compare(prevKey, key)) >= 0 {
				return "required_ssh_signers has a duplicate or is out of order"
			}
			prevAccount, prevKey = pin.AccountId, key
		}
	}
	return ""
}
