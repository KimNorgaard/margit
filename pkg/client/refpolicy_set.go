package client

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// The limits on a whole policy (Spec 4 section 3.6).
const (
	maxPolicyJSON    = 60 << 10
	maxPolicyChecks  = 100
	maxPolicySigners = 100

	// fingerprintLen is the length of a fingerprint that keyFingerprint matches.
	fingerprintLen = len("SHA256:") + 43
)

var (
	// ErrRefPolicyRequest reports a policy or an access token that SetRefPolicy refuses
	// before it sends anything, or a policy that NormalizeRefPolicy refuses.
	ErrRefPolicyRequest = errors.New("client: invalid ref policy request")

	errRefPolicyResponse = errors.New("client: malformed ref policy response")
)

// SetRefPolicy replaces the whole ref policy of a repository, and returns the policy that
// storage then holds, only if it has exactly the rules of policy. Revision is the one that
// the caller last read, and "" if no policy was ever set. A rule that policy leaves out is
// removed, and empty, non-nil Rules remove all of them.
//
// Every rule needs RequiredApprovals, also for 0. Ref can be nil, and rules, checks and
// pins can have any order. An empty list of checks or pins is refused, because nil is the
// form for none. The client never changes the revision or adds SshSignersVersion. The caller
// sets it to 1 if the current or the new policy has pins, so also to remove the last pin
// and to repeat that request. A policy from GetRefPolicy already has it.
//
// The client sends the request once and never reads the policy again or changes the
// revision on its own. It sends equal rules too, which renews the revision. The same policy
// always gives the same request.
//
// Check an error for ErrOutcomeUnknown first. The policy may then be set or may still
// become so, and the caller can send the same policy with the same revision again. That
// covers every answer that doesn't prove a refusal, and a 200 with other rules or without a
// new revision. The error wraps an *Error if a response came.
//
// Without ErrOutcomeUnknown, this request changed nothing, but an earlier one with the same
// policy may have committed or can still commit. An *Error is then a refusal by storage,
// and any other error means that nothing was sent.
//   - A 409 with CodeManifestTooLarge means that the repository has no room. The caller can
//     send the same policy again once it has (docs/adr/0119-check-and-policy-manifest-cap.md).
//   - A 409 without a Code means that the policy has another revision and other rules, or
//     that another commit came first. The caller reads the policy again and decides. It
//     must not send its rules with the new revision unseen, because that undoes the other
//     edit.
//
// A nil error doesn't show who set the rules. If the revision was no longer current, storage
// wrote nothing and the rules were already the same.
//
// The errors hold no text from the transport, the token source or a 200 response.
func (c *Client) SetRefPolicy(ctx context.Context, org, repo string, policy storageapiv1.RefPolicy) (*storageapiv1.RefPolicy, error) {
	path, err := repoPath(org, repo, "/ref-policy")
	if err != nil {
		return nil, err
	}

	// The token source can change what the caller's pointers point to, so the request is
	// complete before it runs.
	want, rules, err := prepareRefPolicy(&policy)
	if err != nil {
		return nil, err
	}
	body, err := encodePolicyJSON(want)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefPolicyRequest, err)
	}

	tok, err := c.readToken(ctx, ErrRefPolicyRequest)
	if err != nil {
		return nil, err
	}
	one := *c
	one.token = func(context.Context) (string, error) { return tok, nil }
	hc := *c.hc
	hc.Transport = singleSend{hc.Transport}
	one.hc = &hc
	resp, err := one.roundTripBody(ctx, http.MethodPut, path, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, noAnswer(ctx, ErrOutcomeUnknown, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, refPolicyLimit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", noAnswer(ctx, ErrOutcomeUnknown, err), statusError(resp.StatusCode, resp.Header))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, refPolicyError(resp.StatusCode, resp.Header, b, tok)
	}
	got, err := matchRefPolicy(b, *want.Revision, rules)
	if err != nil {
		return nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, err, statusError(resp.StatusCode, resp.Header))
	}
	return got, nil
}

// NormalizeRefPolicy returns a copy of policy as SetRefPolicy would send it. Every Ref is set
// and the rules, checks and pins have the order of GetRefPolicy, so equal rules from both
// are deeply equal. It sends nothing. The error is the ErrRefPolicyRequest that SetRefPolicy
// returns for the same policy. Storage can still refuse the result, such as for a stale
// revision or a new pin.
func NormalizeRefPolicy(policy storageapiv1.RefPolicy) (*storageapiv1.RefPolicy, error) {
	p, _, err := prepareRefPolicy(&policy)
	return p, err
}

// prepareRefPolicy returns the canonical copy of p and its encoded rules.
func prepareRefPolicy(p *storageapiv1.RefPolicy) (*storageapiv1.RefPolicy, []byte, error) {
	out, err := canonicalRefPolicy(p)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRefPolicyRequest, err)
	}
	rules, err := encodePolicyJSON(out.Rules)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRefPolicyRequest, err)
	}
	if len(rules) > maxPolicyJSON {
		return nil, nil, fmt.Errorf("%w: rules are over %d bytes as JSON", ErrRefPolicyRequest, maxPolicyJSON)
	}
	return out, rules, nil
}

// canonicalRefPolicy returns a copy of p in the order of a response, with every Ref set. It
// returns an error if storage would refuse p whatever policy it holds. The errors give the
// position of a rule in p.
func canonicalRefPolicy(p *storageapiv1.RefPolicy) (*storageapiv1.RefPolicy, error) {
	switch {
	case p.Revision == nil || p.Rules == nil:
		return nil, errors.New("revision and rules are required")
	case *p.Revision != "" && !ulidForm.MatchString(*p.Revision):
		return nil, errors.New("malformed revision")
	case len(p.Rules) > maxPolicyRules:
		return nil, fmt.Errorf("more than %d rules", maxPolicyRules)
	case p.SshSignersVersion != nil && *p.SshSignersVersion != signersVersion:
		return nil, fmt.Errorf("unsupported ssh_signers_version %d", *p.SshSignersVersion)
	}

	out := &storageapiv1.RefPolicy{
		Revision: clonePtr(p.Revision), SshSignersVersion: clonePtr(p.SshSignersVersion),
		Rules: make([]storageapiv1.RefPolicyRule, len(p.Rules)),
	}
	branches := make(map[string]bool, len(p.Rules))
	checks := map[storageapiv1.RequiredCheck]bool{}
	owners := map[string]string{}
	room := maxPolicyJSON
	for i := range p.Rules {
		var reason string
		if room, reason = measureRule(&p.Rules[i], room); reason != "" {
			return nil, fmt.Errorf("rule %d: %s", i, reason)
		}
		r := canonicalRule(&p.Rules[i])
		if reason := badRule(&r); reason != "" {
			return nil, fmt.Errorf("rule %d: %s", i, reason)
		}
		if branches[string(r.RefRaw)] {
			return nil, fmt.Errorf("rule %d: the branch has a rule already", i)
		}
		branches[string(r.RefRaw)] = true
		if r.RequiredChecks != nil {
			for _, check := range *r.RequiredChecks {
				checks[check] = true
			}
		}
		if r.RequiredSshSigners != nil {
			for _, pin := range *r.RequiredSshSigners {
				if owner, ok := owners[pin.Fingerprint]; ok && owner != pin.AccountId {
					return nil, fmt.Errorf("rule %d: an SSH key has two owners", i)
				}
				owners[pin.Fingerprint] = pin.AccountId
			}
		}
		out.Rules[i] = r
	}

	// Each key has one owner, so the number of keys is the number of distinct pins.
	switch {
	case len(checks) > maxPolicyChecks:
		return nil, fmt.Errorf("more than %d distinct required checks", maxPolicyChecks)
	case len(owners) > maxPolicySigners:
		return nil, fmt.Errorf("more than %d distinct required SSH signers", maxPolicySigners)
	case len(owners) > 0 && out.SshSignersVersion == nil:
		return nil, errors.New("required_ssh_signers needs ssh_signers_version")
	}
	slices.SortFunc(out.Rules, func(a, b storageapiv1.RefPolicyRule) int { return bytes.Compare(a.RefRaw, b.RefRaw) })
	return out, nil
}

// measureRule bounds what canonicalRule copies and sorts. It returns what is left of room
// after the names in r, or why r is too large. The JSON is always longer than the names, so
// this refuses nothing that fits.
func measureRule(r *storageapiv1.RefPolicyRule, room int) (int, string) {
	// Adding the lengths first could overflow a 32-bit int.
	fits := func(names ...string) bool {
		for _, name := range names {
			if len(name) > room {
				return false
			}
			room -= len(name)
		}
		return true
	}
	tooLarge := fmt.Sprintf("rules are over %d bytes as JSON", maxPolicyJSON)
	if len(r.RefRaw) > room {
		return 0, tooLarge
	}
	room -= len(r.RefRaw)
	if r.RequiredChecks != nil {
		if n := len(*r.RequiredChecks); n > maxRuleChecks {
			return 0, fmt.Sprintf("%d required checks", n)
		}
		for _, check := range *r.RequiredChecks {
			if !fits(check.Context, check.Reporter) {
				return 0, tooLarge
			}
		}
	}
	if r.RequiredSshSigners != nil {
		if n := len(*r.RequiredSshSigners); n > maxRuleSigners {
			return 0, fmt.Sprintf("%d required SSH signers", n)
		}
		for _, pin := range *r.RequiredSshSigners {
			if len(pin.Fingerprint) > fingerprintLen {
				return 0, "malformed fingerprint in required_ssh_signers"
			}
			if !fits(pin.AccountId, pin.Fingerprint) {
				return 0, tooLarge
			}
		}
	}
	return room, ""
}

// canonicalRule returns a copy of r with Ref set and its lists in the order of a response.
// r can have any value within the bounds of measureRule.
func canonicalRule(r *storageapiv1.RefPolicyRule) storageapiv1.RefPolicyRule {
	out := storageapiv1.RefPolicyRule{
		Ref: clonePtr(r.Ref), RefRaw: bytes.Clone(r.RefRaw), RequiredApprovals: clonePtr(r.RequiredApprovals),
	}
	if out.Ref == nil {
		out.Ref = new(strings.ToValidUTF8(string(out.RefRaw), "\uFFFD"))
	}
	if r.RequiredChecks != nil {
		checks := slices.Clone(*r.RequiredChecks)
		slices.SortFunc(checks, func(a, b storageapiv1.RequiredCheck) int {
			return cmp.Or(cmp.Compare(a.Context, b.Context), cmp.Compare(a.Reporter, b.Reporter))
		})
		out.RequiredChecks = &checks
	}
	if r.RequiredSshSigners != nil {
		// Base64 text doesn't sort like the bytes that it encodes. badRule refuses a
		// fingerprint that doesn't decode.
		key := func(pin storageapiv1.RequiredSSHSigner) []byte {
			b, _ := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(pin.Fingerprint, "SHA256:"))
			return b
		}
		pins := slices.Clone(*r.RequiredSshSigners)
		slices.SortFunc(pins, func(a, b storageapiv1.RequiredSSHSigner) int {
			return cmp.Or(cmp.Compare(a.AccountId, b.AccountId), bytes.Compare(key(a), key(b)))
		})
		out.RequiredSshSigners = &pins
	}
	return out
}

// encodePolicyJSON returns v in the encoding that storage measures the rules in. HTML
// escaping could take a policy within the limit past the server's 64 KiB for a body.
func encodePolicyJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := jsonv1.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("encode ref policy: %w", err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// matchRefPolicy returns the policy b if it is complete, has exactly the encoded rules, and
// can answer a request that named revision.
func matchRefPolicy(b []byte, revision string, rules []byte) (*storageapiv1.RefPolicy, error) {
	if len(b) > refPolicyLimit {
		return nil, ErrTooLarge
	}
	var got storageapiv1.RefPolicy
	if json.Unmarshal(b, &got, json.RejectUnknownMembers(true), json.WithUnmarshalers(refuseNull)) != nil {
		return nil, errRefPolicyResponse
	}
	if err := checkRefPolicy(&got); err != nil {
		return nil, fmt.Errorf("%w: %w", errRefPolicyResponse, err)
	}

	// A write sets a new revision, and without one the revision wasn't current.
	if *got.Revision == revision {
		return nil, fmt.Errorf("%w: the revision didn't change", errRefPolicyResponse)
	}
	gotRules, err := encodePolicyJSON(got.Rules)
	if err != nil || !bytes.Equal(gotRules, rules) {
		return nil, fmt.Errorf("%w: other rules than requested", errRefPolicyResponse)
	}
	return &got, nil
}

// refPolicyError returns the error for a response other than 200. It is a refusal only if b
// is a whole error body that storage sends with that status, because a proxy can answer
// after it passed the request on.
func refPolicyError(status int, h http.Header, b []byte, token string) error {
	e := statusError(status, h)
	unknown := fmt.Errorf("%w: %w", ErrOutcomeUnknown, e)
	var body storageapiv1.Error
	if len(b) > errorBodyLimit || json.Unmarshal(b, &body, json.WithUnmarshalers(refuseNull)) != nil || !ulidForm.MatchString(body.RequestId) {
		return unknown
	}
	e.RequestID = body.RequestId

	// A proxy can echo the Authorization header.
	if body.Message == "" || strings.ContainsFunc(body.Message, unicode.IsControl) ||
		strings.Contains(body.Message, "mgt_") || token != "" && strings.Contains(body.Message, token) {
		return unknown
	}
	e.Message = body.Message

	// A proxy can change the status of a 503 and leave its body intact.
	if strings.Contains(body.Message, "the outcome is unknown") {
		return unknown
	}
	switch {
	case body.Code == nil && (status == http.StatusConflict || slices.Contains(accountRefusals, status)):
		return e
	case body.Code != nil && *body.Code == CodeManifestTooLarge && status == http.StatusConflict:
		e.Code = CodeManifestTooLarge
		return e
	}
	return unknown
}
