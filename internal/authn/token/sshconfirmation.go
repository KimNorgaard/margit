package token

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// SSHConfirmationLifetime starts at the time in the token ID.
	SSHConfirmationLifetime = 10 * time.Minute
	sshConfirmationPrefix   = "margit.v1.SSHLoginConfirmation\x00"
	maxSSHScopes            = 2 << 10
	readAction              = "read"
	writeAction             = "write"

	// The longest subject and scope list together leave room for every
	// other field and the cookie attributes. See TestSSHScopes.
	maxSSHConfirmation = 4096 - len("__Host-margit-ssh=; Path=/; Max-Age=600; HttpOnly; Secure; SameSite=Lax")
)

// SSHScopes reduces mapped sign-in scopes to Git access. If the whole list
// won't fit, the person can still list and revoke keys. See ADR 0135.
func SSHScopes(scopes []string) []string {
	var git []string
	for _, s := range scopes {
		target, action, _ := strings.Cut(s, ":")
		if action == "admin" {
			action = writeAction
		}
		if gitScope(target, action) {
			git = append(git, target+":"+action)
		}
	}
	slices.Sort(git)
	git = slices.Compact(git)
	if proto.Size(&margitv1.SSHLoginConfirmation{Scopes: git}) > maxSSHScopes {
		return nil
	}
	return git
}

func gitScope(target, action string) bool {
	org, repo, _ := strings.Cut(target, "/")
	return (action == readAction || action == writeAction) && names.CheckOrg(org) == nil &&
		(repo == "*" || names.CheckRepo(repo) == nil)
}

// SealSSHLoginConfirmation seals the result of a fresh SSH sign-in. The caller
// checks auth_time and the registry epoch and supplies the scopes from SSHScopes.
func SealSSHLoginConfirmation(k Key, c *margitv1.SSHLoginConfirmation) (string, error) {
	if err := checkSSHConfirmation(c); err != nil {
		return "", err
	}
	s, err := sealCookie(k, sshConfirmationPrefix, c)
	if len(s) > maxSSHConfirmation {
		return "", fmt.Errorf("%w: SSH confirmation too large", ErrInvalid)
	}
	return s, err
}

// OpenSSHLoginConfirmation checks the cookie and its lifetime. The caller
// still checks the epoch, account, revocations and authority for the action.
func OpenSSHLoginConfirmation(keys Keys, s string, now time.Time) (*margitv1.SSHLoginConfirmation, error) {
	signed, err := verifyCookie(keys, sshConfirmationPrefix, s, maxSSHConfirmation)
	if err != nil {
		return nil, err
	}
	var c margitv1.SSHLoginConfirmation
	if unknownEnvelope(signed) || proto.Unmarshal(signed.GetToken(), &c) != nil {
		return nil, fmt.Errorf("%w: SSH confirmation encoding", ErrInvalid)
	}
	if err := checkSSHConfirmation(&c); err != nil {
		return nil, err
	}
	issued := ulid.Time(c.GetTokenId())
	if issued.After(now.Add(MaxSkew)) || !now.Before(issued.Add(SSHConfirmationLifetime)) {
		return nil, fmt.Errorf("%w: SSH confirmation outside lifetime", ErrInvalid)
	}
	return &c, nil
}

func checkSSHConfirmation(c *margitv1.SSHLoginConfirmation) error {
	at := c.GetSignedInAt()
	if c.GetSchemaVersion() != 1 || !ulid.Valid(c.GetEpoch()) || !ulid.Valid(c.GetAccountId()) ||
		!ulid.Valid(c.GetTokenId()) || !at.IsValid() || len(c.ProtoReflect().GetUnknown())+len(at.ProtoReflect().GetUnknown()) > 0 ||
		len(c.GetSubject()) > maxHumanSubject || !utf8.ValidString(c.GetSubject()) || !authn.IsHuman(c.GetSubject()) {
		return fmt.Errorf("%w: SSH confirmation fields", ErrInvalid)
	}
	// The token ID rounds down to the millisecond. Keep the precise sign-in
	// time because it sets the expiry of a grant, even on a later renewal.
	issued := ulid.Time(c.GetTokenId())
	if at.AsTime().UnixMilli() > issued.UnixMilli() || at.AsTime().Before(issued.Add(-LoginLifetime-MaxSkew)) {
		return fmt.Errorf("%w: SSH sign-in time", ErrInvalid)
	}
	if !slices.Equal(c.GetScopes(), SSHScopes(c.GetScopes())) {
		return fmt.Errorf("%w: SSH confirmation scopes", ErrInvalid)
	}
	return nil
}
