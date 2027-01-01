package sshlogin

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// PlanRestore needs a verified backup and independently retained, verified
// events covering all attempts from backup through shutdown, including those
// in flight at backup. Only the operator can attest to complete coverage.
// The iterator must yield the same evidence if a race requires a second pass.
//
// The result is a draft. Changed keys need the restore event ID. Even with
// no changes the epoch and writer token are missing, so Validate and Encode
// refuse the draft just as they refuse nil. See ADR 0135.
func PlanRestore(directoryID string, backup *margitv1.SSHLoginKeys, events iter.Seq2[*margitv1.AuditEvent, error]) (*margitv1.SSHLoginKeys, error) {
	if err := Validate(directoryID, backup); err != nil {
		return nil, err
	}
	if backup.GetGeneration() == math.MaxUint64 {
		return nil, errors.New("sshlogin: registry generation exhausted")
	}
	draft := proto.CloneOf(backup)
	draft.Generation++
	draft.Epoch, draft.WriterToken = "", nil
	index := make(map[string]*restoreKey)
	for _, k := range draft.GetKeys() {
		index[string(k.GetFingerprint())] = &restoreKey{key: k}
		if k.GetGrant() != nil {
			k.Grant, k.EventId = nil, ""
		}
	}

	// Events can arrive in any order. Keep at most one entry per fingerprint,
	// including keys for which the attempted add hasn't arrived yet.
	if events == nil {
		return nil, errors.New("sshlogin: missing audit evidence")
	}
	seen := false
	for e, err := range events {
		if err != nil {
			return nil, fmt.Errorf("sshlogin: read audit evidence: %w", err)
		}
		if e == nil {
			return nil, errors.New("sshlogin: missing audit event")
		}
		c := e.GetSshLoginKeysChanged()
		if c == nil {
			continue
		}
		if c.GetDirectoryId() != directoryID || c.GetEpoch() != backup.GetEpoch() || !validAttempt(e, c) {
			return nil, errors.New("sshlogin: invalid or mismatched registry evidence")
		}
		seen = true
		if len(c.GetFingerprint()) == 0 {
			continue
		}
		fp := string(c.GetFingerprint())
		r := index[fp]
		if r == nil {
			if len(index) == maxKeys {
				return nil, errors.New("sshlogin: too many keys to restore")
			}
			k := &margitv1.SSHLoginKey{Fingerprint: bytes.Clone(c.GetFingerprint()), Algorithm: c.GetAlgorithm()}
			draft.Keys = append(draft.Keys, k)
			r = &restoreKey{key: k, added: true}
			index[fp] = r
		}
		if err := r.observe(c); err != nil {
			return nil, err
		}
	}
	if !seen {
		return nil, errors.New("sshlogin: no registry evidence")
	}
	if err := checkAttempts(index, backup, events); err != nil {
		return nil, err
	}
	// Only exempt tombstones are added. No active or per-owner count can grow.
	slices.SortFunc(draft.GetKeys()[len(backup.GetKeys()):], func(a, b *margitv1.SSHLoginKey) int {
		return bytes.Compare(a.GetFingerprint(), b.GetFingerprint())
	})
	return draft, nil
}

func checkAttempts(index map[string]*restoreKey, backup *margitv1.SSHLoginKeys, events iter.Seq2[*margitv1.AuditEvent, error]) error {
	missing := make(map[string]*margitv1.SSHLoginKey)
	for fp, r := range index {
		if r.exemption && !r.key.GetRevoked() {
			return errors.New("sshlogin: missing revocation")
		}
		if !r.added {
			continue
		}
		if r.candidate == "" {
			return errors.New("sshlogin: missing add")
		}
		if r.key.GetAccountId() == "" {
			r.key.AccountId = r.candidate
		}
		if r.key.GetAccountId() != r.candidate {
			missing[fp] = r.key
		}
		r.key.Revoked, r.key.Exempt = true, true
	}

	// Check the known owner's add without storing all competing account IDs.
	if len(missing) == 0 {
		return nil
	}
	for e, err := range events {
		if err != nil {
			return fmt.Errorf("sshlogin: reread audit evidence: %w", err)
		}
		c := e.GetSshLoginKeysChanged()
		if c.GetOperation() != margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD {
			continue
		}
		fp := string(c.GetFingerprint())
		if k := missing[fp]; k != nil && k.GetAccountId() == c.GetAccountId() && k.GetAlgorithm() == c.GetAlgorithm() &&
			c.GetDirectoryId() == backup.GetDirectoryId() && c.GetEpoch() == backup.GetEpoch() && validAttempt(e, c) {
			delete(missing, fp)
		}
	}
	if len(missing) > 0 {
		return errors.New("sshlogin: missing owner's add")
	}
	return nil
}

type restoreKey struct {
	key       *margitv1.SSHLoginKey
	added     bool
	candidate string
	exemption bool
}

func (r *restoreKey) observe(c *margitv1.SSHLoginKeysChanged) error {
	k := r.key
	if k.GetAlgorithm() != c.GetAlgorithm() {
		return errors.New("sshlogin: conflicting key type")
	}
	// Racing adds need not agree. Use the smallest ID as a stable label
	// only if neither the backup nor a later operation names the owner.
	if c.GetOperation() == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD {
		if r.candidate == "" || c.GetAccountId() < r.candidate {
			r.candidate = c.GetAccountId()
		}
		return nil
	}
	if k.GetAccountId() != "" && k.GetAccountId() != c.GetAccountId() {
		return errors.New("sshlogin: conflicting key owner")
	}
	k.AccountId = c.GetAccountId()
	if c.GetOperation() == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE && !k.GetRevoked() {
		k.Revoked, k.Exempt, k.EventId = true, true, ""
	}
	if c.GetOperation() == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT {
		r.exemption = true
	}
	return nil
}

// Validate the evidence used to identify a change. Neither the actor nor
// any proposed scopes confer access during a restore.
func validAttempt(e *margitv1.AuditEvent, c *margitv1.SSHLoginKeysChanged) bool {
	if !ulid.Valid(e.GetId()) || !e.GetTime().IsValid() || c.GetGeneration() == 0 {
		return false
	}
	switch c.GetOperation() {
	case margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE:
		return len(c.GetFingerprint()) == 0 && c.GetAccountId() == "" && c.GetAlgorithm() == ""
	case margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_ADD,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RENEW,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE,
		margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT:
		return validKey(&margitv1.SSHLoginKey{
			Fingerprint: c.GetFingerprint(), Algorithm: c.GetAlgorithm(), AccountId: c.GetAccountId(), EventId: e.GetId(),
		})
	case margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_UNSPECIFIED:
		return false
	default:
		return false
	}
}
