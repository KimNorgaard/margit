// Package reviewindex builds and checks the keys of the review index.
// See docs/adr/0089-review-index.md.
package reviewindex

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"github.com/KimNorgaard/margit/internal/refname"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// Unattributed takes the place of the account ID in the introducer key of a
// commit when the pusher has no human account, or when the repository already
// had the commit without an introducer record.
const Unattributed = "unattributed"

// ErrKey means a key, or a value to build one from, is invalid. Errors never
// repeat the rejected bytes, which can hold account IDs or be of any size.
var ErrKey = errors.New("reviewindex: invalid key")

// The first byte of a key is its record kind. The values are stored, so they
// never change.
const (
	kindIntroducer       = 1
	kindRef              = 2
	kindPullRequest      = 3
	kindVersion          = 4
	kindApproval         = 5
	kindWithdrawal       = 6
	kindAccountOperation = 7
	kindForgeOperation   = 8
	kindCheckResult      = 9

	// CheckKey refuses these two, because only the index of a version 5 manifest
	// can have them. See DecodeRootFor.
	kindAutomaticVersion = 10
	kindSourceMove       = 11
)

const (
	oidSize  = 40
	ulidSize = 26

	maxClientSize = 64

	// The longest key is a forge operation.
	maxKeySize = 1 + maxClientSize + 1 + ulidSize
)

// IntroducerKey returns the key for an account that introduced a commit. The
// caller passes Unattributed where that applies, because an empty account ID is
// an error.
func IntroducerKey(oid, accountID string) ([]byte, error) {
	if !validOID(oid) {
		return nil, fmt.Errorf("%w: OID", ErrKey)
	}
	if accountID != Unattributed && !ulid.Valid(accountID) {
		return nil, fmt.Errorf("%w: account ID", ErrKey)
	}
	return append([]byte{kindIntroducer}, oid+accountID...), nil
}

// IsIntroducerKey reports whether key is of the introducer kind. It doesn't
// check the rest of key, which CheckKey does.
func IsIntroducerKey(key []byte) bool {
	return len(key) > 0 && key[0] == kindIntroducer
}

// RefKey returns the key for a full ref name.
func RefKey(ref []byte) ([]byte, error) {
	if !refname.Valid(ref) {
		return nil, fmt.Errorf("%w: ref name", ErrKey)
	}
	sum := sha512.Sum384(ref)
	return append([]byte{kindRef}, sum[:]...), nil
}

// PullRequestKey returns the key for a registered pull request.
func PullRequestKey(pullRequestID string) ([]byte, error) {
	return ulidKey(kindPullRequest, pullRequestID)
}

// VersionKey returns the key for a registered version of a pull request.
func VersionKey(pullRequestID, versionID string) ([]byte, error) {
	return ulidKey(kindVersion, pullRequestID, versionID)
}

// ApprovalKey returns the key for a reviewer's approval of a version.
func ApprovalKey(pullRequestID, versionID, reviewerID string) ([]byte, error) {
	return ulidKey(kindApproval, pullRequestID, versionID, reviewerID)
}

// WithdrawalKey returns the key for the latest withdrawal of a reviewer's
// approval of a version.
func WithdrawalKey(pullRequestID, versionID, reviewerID string) ([]byte, error) {
	return ulidKey(kindWithdrawal, pullRequestID, versionID, reviewerID)
}

// AccountOperationKey returns the key for an operation that an account sent.
func AccountOperationKey(accountID, operationID string) ([]byte, error) {
	return ulidKey(kindAccountOperation, accountID, operationID)
}

// ForgeOperationKey returns the key for an operation that a forge client sent.
func ForgeOperationKey(clientID, operationID string) ([]byte, error) {
	if !ValidClientID(clientID) {
		return nil, fmt.Errorf("%w: forge client ID", ErrKey)
	}
	if !ulid.Valid(operationID) {
		return nil, fmt.Errorf("%w: operation ID", ErrKey)
	}
	return append([]byte{kindForgeOperation}, clientID+"\x00"+operationID...), nil
}

// CheckKey returns ErrKey unless one of the functions above can return key. It
// can't tell whether the digest in a ref or check result key is that of valid
// values. It also refuses the keys of automatic versions and source moves, which
// only some indexes can have.
func CheckKey(key []byte) error {
	return checkIndexKey(key, kindCheckResult)
}

// checkIndexKey is CheckKey for an index whose highest record kind is lastKind.
func checkIndexKey(key []byte, lastKind byte) error {
	if len(key) == 0 {
		return fmt.Errorf("%w: empty", ErrKey)
	}
	if len(key) > maxKeySize {
		return fmt.Errorf("%w: %d bytes, over the limit of %d", ErrKey, len(key), maxKeySize)
	}
	if key[0] > lastKind {
		return fmt.Errorf("%w: unknown kind %d", ErrKey, key[0])
	}
	rest := key[1:]
	var ok bool
	switch key[0] {
	case kindIntroducer:
		if len(rest) > oidSize {
			account := string(rest[oidSize:])
			ok = validOID(string(rest[:oidSize])) && (account == Unattributed || ulid.Valid(account))
		}
	case kindRef:
		ok = len(rest) == sha512.Size384
	case kindPullRequest, kindSourceMove:
		ok = validULIDs(rest, 1)
	case kindVersion, kindAccountOperation, kindAutomaticVersion:
		ok = validULIDs(rest, 2)
	case kindApproval, kindWithdrawal:
		ok = validULIDs(rest, 3)
	case kindForgeOperation:
		client, operation, found := bytes.Cut(rest, []byte{0})
		ok = found && ValidClientID(string(client)) && ulid.Valid(string(operation))
	case kindCheckResult:
		ok = len(rest) == oidSize+sha512.Size384 && validOID(string(rest[:oidSize]))
	default:
		return fmt.Errorf("%w: unknown kind %d", ErrKey, key[0])
	}
	if !ok {
		return fmt.Errorf("%w: malformed key of kind %d", ErrKey, key[0])
	}
	return nil
}

// ulidKey checks each ID by itself, because two IDs of the wrong length can add
// up to the right one.
func ulidKey(kind byte, ids ...string) ([]byte, error) {
	key := []byte{kind}
	for i, id := range ids {
		if !ulid.Valid(id) {
			return nil, fmt.Errorf("%w: ID %d of a key of kind %d", ErrKey, i+1, kind)
		}
		key = append(key, id...)
	}
	return key, nil
}

// validULIDs reports whether b is exactly n ULIDs.
func validULIDs(b []byte, n int) bool {
	if len(b) != n*ulidSize {
		return false
	}
	for i := range n {
		if !ulid.Valid(string(b[i*ulidSize : (i+1)*ulidSize])) {
			return false
		}
	}
	return true
}

// validOID reports whether oid is a SHA-1 object ID in lowercase hex other
// than all zeros, as in a manifest.
func validOID(oid string) bool {
	return len(oid) == oidSize && strings.Trim(oid, "0123456789abcdef") == "" && strings.Trim(oid, "0") != ""
}

// ValidCommit reports whether oid has the form of a commit ID in a record.
func ValidCommit(oid string) bool { return validOID(oid) }

// ValidClientID reports whether id is a forge client ID, 1 to 64 bytes of a-z,
// 0-9 and -.
func ValidClientID(id string) bool {
	return len(id) >= 1 && len(id) <= maxClientSize && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}
