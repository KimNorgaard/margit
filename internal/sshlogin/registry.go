package sshlogin

import (
	"crypto/sha256"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	maxKeys        = 8192
	maxActive      = 512
	maxOwnerActive = 5
	maxOwnerTotal  = 50
)

// CanAdd reports whether a verified registry has room for one more key
// for accountID. The writer still checks the proposed state on each attempt.
func CanAdd(r *margitv1.SSHLoginKeys, accountID string) bool {
	var active, own, total int
	for _, k := range r.GetKeys() {
		if !k.GetRevoked() {
			active++
			if k.GetAccountId() == accountID {
				own++
			}
		}
		if k.GetAccountId() == accountID && !k.GetExempt() {
			total++
		}
	}
	return len(r.GetKeys()) < maxKeys && active < maxActive && own < maxOwnerActive && total < maxOwnerTotal
}

// ErrCorrupt means the registry is invalid or belongs to another directory.
var ErrCorrupt = errors.New("sshlogin: invalid login key registry")

// Validate checks the contents of a registry against the configured account
// directory ID. It checks neither signatures nor whether a grant still applies.
func Validate(directoryID string, registry *margitv1.SSHLoginKeys) error {
	if registry.GetSchemaVersion() != 1 || len(registry.GetWriterToken()) != 16 ||
		!ulid.Valid(directoryID) || registry.GetDirectoryId() != directoryID ||
		!ulid.Valid(registry.GetEpoch()) || registry.GetGeneration() == 0 ||
		len(registry.GetKeys()) > maxKeys || len(registry.ProtoReflect().GetUnknown()) != 0 {
		return ErrCorrupt
	}

	// Restored keys without grants still reserve room for a full renewal.
	type count struct{ active, total int }
	owners := make(map[string]count)
	seen := make(map[string]bool, len(registry.GetKeys()))
	active := 0
	for _, key := range registry.GetKeys() {
		if !validKey(key) {
			return ErrCorrupt
		}
		fp := string(key.GetFingerprint())
		if seen[fp] {
			return ErrCorrupt
		}
		seen[fp] = true
		c := owners[key.GetAccountId()]
		if !key.GetRevoked() {
			active++
			c.active++
		}
		if !key.GetExempt() {
			c.total++
		}
		if active > maxActive || c.active > maxOwnerActive || c.total > maxOwnerTotal {
			return ErrCorrupt
		}
		owners[key.GetAccountId()] = c
	}
	return nil
}

func validKey(key *margitv1.SSHLoginKey) bool {
	switch key.GetAlgorithm() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoRSA, ssh.KeyAlgoMLDSA44Ed25519:
	default:
		return false
	}
	if len(key.GetFingerprint()) != sha256.Size || !ulid.Valid(key.GetAccountId()) ||
		!ulid.Valid(key.GetEventId()) || len(key.ProtoReflect().GetUnknown()) != 0 {
		return false
	}
	if key.GetRevoked() {
		return key.GetGrant() == nil
	}
	return !key.GetExempt() && (key.GetGrant() == nil || validGrant(key.GetGrant()))
}

func validGrant(g *margitv1.SSHGrant) bool {
	// "oidc-", the issuer key, ":" and a sub that fits the account directory.
	const maxSubject = 5 + 32 + 1 + 255
	start, end := g.GetSignedInAt(), g.GetExpiresAt()
	if len(g.GetSubject()) > maxSubject || !utf8.ValidString(g.GetSubject()) || !authn.IsHuman(g.GetSubject()) ||
		!ulid.Valid(g.GetTokenId()) || !start.IsValid() || !end.IsValid() ||
		len(g.ProtoReflect().GetUnknown()) != 0 || len(start.ProtoReflect().GetUnknown()) != 0 ||
		len(end.ProtoReflect().GetUnknown()) != 0 {
		return false
	}
	issued := ulid.Time(g.GetTokenId())
	if issued.UnixMilli() < start.AsTime().UnixMilli() || !issued.Before(end.AsTime()) ||
		!start.AsTime().Add(8*time.Hour).Equal(end.AsTime()) {
		return false
	}

	scopes := g.GetScopes()
	if len(scopes) == 0 || proto.Size(&margitv1.SSHGrant{Scopes: scopes}) > 2<<10 {
		return false
	}
	for i, scope := range scopes {
		target, action, _ := strings.Cut(scope, ":")
		org, repo, _ := strings.Cut(target, "/")
		if i > 0 && scopes[i-1] >= scope || action != "read" && action != "write" ||
			names.CheckOrg(org) != nil || repo != "*" && names.CheckRepo(repo) != nil {
			return false
		}
	}
	return true
}
