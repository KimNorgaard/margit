package storageapi

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// getRefPolicy answers the ref policy in the manifest. See
// docs/adr/0093-ref-policy.md and docs/adr/0134-required-ssh-signatures.md.
func (h *handler) getRefPolicy(w http.ResponseWriter, r *http.Request, c *call) {
	p := c.snap.Manifest.GetRefPolicy()
	if c.principal.Anonymous() && hasSignerPins(p.GetRules()) {
		h.unauthorized(w, r)
		return
	}
	h.write(w, r, http.StatusOK, toRefPolicy(p))
}

// setRefPolicy replaces all rules, if the stored policy has the revision that the
// request names. After a lost reply the client sends the same request again.
func (h *handler) setRefPolicy(w http.ResponseWriter, r *http.Request, c *call) {
	update := h.readRefPolicy(w, r)
	if update == nil {
		return
	}

	// A client can take any time to send the body, so this repeats the checks and
	// reads the manifest that the commit replaces.
	if !h.admit(w, r, c) {
		return
	}
	if !update.validSignerVersion(c.snap.Manifest.GetRefPolicy()) {
		h.error(w, r, http.StatusUnprocessableEntity, "ssh_signers_version must be 1")
		return
	}
	snap, err := h.WAL.SetRefPolicy(r.Context(), c.actor(r), c.repoID, c.snap, update.revision, update.rules)
	switch {
	case err == nil:
		h.write(w, r, http.StatusOK, toRefPolicy(snap.Manifest.GetRefPolicy()))

	// It can wrap the error of its read-back, so it comes before every other outcome.
	case errors.Is(err, wal.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the outcome is unknown, send the same request again")
	case errors.Is(err, manifest.ErrRefPolicy):
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, wal.ErrManifestTooLarge):
		h.errorCode(w, r, http.StatusConflict, manifestTooLarge, "the ref policy would grow the repository's manifest past 2 MiB, make room and send the same request again")
	case errors.Is(err, wal.ErrConflict):
		h.error(w, r, http.StatusConflict, "the ref policy has another revision and other rules, or the repository changed during the request, read the ref policy again")
	default:
		h.fail(w, r, err)
	}
}

type refPolicyUpdate struct {
	revision      string
	rules         []*margitv1.RefPolicyRule
	signerVersion *int64
}

// A client that doesn't know about pins could omit the whole pinned rule.
// Check the current policy after the second admission, even for a stale PUT.
func (u *refPolicyUpdate) validSignerVersion(current *margitv1.RefPolicy) bool {
	if u.signerVersion != nil {
		return *u.signerVersion == 1
	}
	return !hasSignerPins(current.GetRules()) && !hasSignerPins(u.rules)
}

func hasSignerPins(rules []*margitv1.RefPolicyRule) bool {
	return slices.ContainsFunc(rules, func(r *margitv1.RefPolicyRule) bool { return len(r.GetRequiredSshSigners()) != 0 })
}

// readRefPolicy answers the request and returns nil when the body is refused.
func (h *handler) readRefPolicy(w http.ResponseWriter, r *http.Request) *refPolicyUpdate {
	b, ok := h.readBody(w, r)
	if !ok {
		return nil
	}
	var req storageapiv1.RefPolicy
	if err := unmarshal(b, &req); err != nil {
		h.error(w, r, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return nil
	}

	// A null list or version decodes like an omitted one.
	if hasNull(b) {
		h.error(w, r, http.StatusUnprocessableEntity, "no value can be null")
		return nil
	}
	rules, err := fromRefPolicy(&req)
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return nil
	}
	return &refPolicyUpdate{revision: *req.Revision, rules: rules, signerVersion: req.SshSignersVersion}
}

// hasNull reports whether the JSON value b holds a null at any depth. It also returns
// true if it can't read b.
func hasNull(b []byte) bool {
	for d := jsontext.NewDecoder(bytes.NewReader(b)); ; {
		t, err := d.ReadToken()
		if err != nil {
			return !errors.Is(err, io.EOF)
		}
		if t.Kind() == 'n' {
			return true
		}
	}
}

// fromRefPolicy returns the rules of p in the order that a manifest holds them. It
// checks only what the stored form can't show, and wal checks the rest. Its errors
// give the position of a rule in the request.
func fromRefPolicy(p *storageapiv1.RefPolicy) ([]*margitv1.RefPolicyRule, error) {
	if p.Revision == nil || p.Rules == nil {
		return nil, errors.New("revision and rules are required, and revision is empty if no policy was ever set")
	}
	rules := make([]*margitv1.RefPolicyRule, len(p.Rules))
	for i, r := range p.Rules {
		switch {
		case len(r.RefRaw) == 0:
			return nil, fmt.Errorf("rule %d: ref_raw is required", i)
		case r.Ref != nil && *r.Ref != validUTF8(r.RefRaw):
			return nil, fmt.Errorf("rule %d: ref and ref_raw name different branches", i)

		// A missing number would read as 0, which opens the branch to pushes.
		case r.RequiredApprovals == nil:
			return nil, fmt.Errorf("rule %d: required_approvals is required", i)
		}
		pins, err := fromRequiredSSHSigners(r.RequiredSshSigners)
		if err != nil {
			return nil, fmt.Errorf("rule %d: %w", i, err)
		}
		rules[i] = &margitv1.RefPolicyRule{
			Ref: r.RefRaw, RequiredApprovals: *r.RequiredApprovals,
			RequiredChecks: fromRequiredChecks(r.RequiredChecks), RequiredSshSigners: pins,
		}
	}
	slices.SortFunc(rules, func(a, b *margitv1.RefPolicyRule) int { return bytes.Compare(a.GetRef(), b.GetRef()) })
	return rules, nil
}

// fromRequiredChecks returns checks, which is nil if a rule has none, in the order that
// a manifest holds them.
func fromRequiredChecks(checks *[]storageapiv1.RequiredCheck) []*margitv1.RequiredCheck {
	if checks == nil {
		return nil
	}
	out := make([]*margitv1.RequiredCheck, len(*checks))
	for i, c := range *checks {
		out[i] = &margitv1.RequiredCheck{Context: c.Context, Reporter: c.Reporter}
	}
	slices.SortFunc(out, func(a, b *margitv1.RequiredCheck) int {
		return cmp.Or(cmp.Compare(a.GetContext(), b.GetContext()), cmp.Compare(a.GetReporter(), b.GetReporter()))
	})
	return out
}

func fromRequiredSSHSigners(pins *[]storageapiv1.RequiredSSHSigner) ([]*margitv1.RequiredSSHSigner, error) {
	if pins == nil {
		return nil, nil
	}
	if len(*pins) == 0 {
		return nil, errors.New("omit required_ssh_signers for no pins")
	}
	out := make([]*margitv1.RequiredSSHSigner, len(*pins))
	for i, pin := range *pins {
		raw, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimPrefix(pin.Fingerprint, "SHA256:"))
		// The decoder skips newlines. Require the exact spelling used by GET.
		if err != nil || len(raw) != sha256.Size || fingerprint(raw) != pin.Fingerprint {
			return nil, fmt.Errorf("required SSH signer %d: invalid fingerprint", i)
		}
		out[i] = &margitv1.RequiredSSHSigner{AccountId: pin.AccountId, Fingerprint: raw}
	}
	slices.SortFunc(out, func(a, b *margitv1.RequiredSSHSigner) int {
		return cmp.Or(cmp.Compare(a.GetAccountId(), b.GetAccountId()), bytes.Compare(a.GetFingerprint(), b.GetFingerprint()))
	})
	return out, nil
}

// toRefPolicy returns p, which is nil if no policy was ever set, as the API shows it.
func toRefPolicy(p *margitv1.RefPolicy) *storageapiv1.RefPolicy {
	revision := p.GetRevision()
	out := &storageapiv1.RefPolicy{Revision: &revision, Rules: make([]storageapiv1.RefPolicyRule, len(p.GetRules()))}
	for i, r := range p.GetRules() {
		ref, approvals := validUTF8(r.GetRef()), r.GetRequiredApprovals()
		out.Rules[i] = storageapiv1.RefPolicyRule{Ref: &ref, RefRaw: r.GetRef(), RequiredApprovals: &approvals}
		if len(r.GetRequiredChecks()) != 0 {
			checks := make([]storageapiv1.RequiredCheck, len(r.GetRequiredChecks()))
			for j, c := range r.GetRequiredChecks() {
				checks[j] = storageapiv1.RequiredCheck{Context: c.GetContext(), Reporter: c.GetReporter()}
			}
			out.Rules[i].RequiredChecks = &checks
		}
		if len(r.GetRequiredSshSigners()) != 0 {
			pins := make([]storageapiv1.RequiredSSHSigner, len(r.GetRequiredSshSigners()))
			for j, pin := range r.GetRequiredSshSigners() {
				pins[j] = storageapiv1.RequiredSSHSigner{AccountId: pin.GetAccountId(), Fingerprint: fingerprint(pin.GetFingerprint())}
			}
			out.Rules[i].RequiredSshSigners = &pins
			out.SshSignersVersion = new(int64(1))
		}
	}
	return out
}
