package reviewindex

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	maxContextSize     = 255
	maxDescriptionSize = 255
	maxTargetURLSize   = 1024
	maxReporterName    = 39
)

// CheckResultKey returns the key for the current result of the check named
// checkContext that reporter, a full service account subject, gave a commit.
func CheckResultKey(oid, checkContext, reporter string) ([]byte, error) {
	switch {
	case !validOID(oid):
		return nil, fmt.Errorf("%w: OID", ErrKey)
	case !ValidCheckContext(checkContext):
		return nil, fmt.Errorf("%w: check context", ErrKey)
	case !ValidReporter(reporter):
		return nil, fmt.Errorf("%w: reporter", ErrKey)
	}

	// Neither value can hold a zero byte, so no other pair gives this input.
	sum := sha512.Sum384([]byte(checkContext + "\x00" + reporter))
	return append(append([]byte{kindCheckResult}, oid...), sum[:]...), nil
}

// CheckResultRecord returns the record of the result c for the commit oid,
// reported in the commit seq. It gives ErrKey for an invalid oid and ErrRecord
// for a seq below 2 or an invalid c. It checks only the form of the values, not
// that the repository has the commit, that the reporter may report or that
// c.After names the result that this one replaces.
func CheckResultRecord(oid string, seq uint64, c *margitv1.ReviewCheckResult) (Record, error) {
	if err := checkCheckResult(seq, c); err != nil {
		return Record{}, fmt.Errorf("%w: check result: %w", ErrRecord, err)
	}
	key, err := CheckResultKey(oid, c.GetContext(), c.GetReporterSubject())
	if err != nil {
		return Record{}, err
	}
	return newRecord(key, seq, c)
}

// DecodeCheckResult returns the value of a check result record. Any error wraps
// ErrRecord, also when r is of another kind or its key and value disagree.
func DecodeCheckResult(r Record) (*margitv1.ReviewCheckResult, error) {
	c := &margitv1.ReviewCheckResult{}
	if err := decodeValue(r, kindCheckResult, c); err != nil {
		return nil, err
	}
	if err := checkCheckResult(r.Seq, c); err != nil {
		return nil, fmt.Errorf("%w: check result: %w", ErrRecord, err)
	}
	want, err := CheckResultKey(string(r.Key[1:1+oidSize]), c.GetContext(), c.GetReporterSubject())
	if err != nil || !bytes.Equal(r.Key, want) {
		return nil, fmt.Errorf("%w: check result doesn't match its key", ErrRecord)
	}
	return c, nil
}

// CheckResults returns the first records of the current check results of the commit oid
// in t, in key order, and whether more follow. There are at most limit, which must be at
// least 1. after is the key of the record to continue behind, or nil to start at the
// first.
//
// A commit has no fixed number of results, so a caller that needs them all goes on until
// no more follow, with the same t. It reads nodes as readPage does. ctx bounds the
// requests.
//
// Any error means no result. ErrKey is for an invalid oid, or an after that isn't the key
// of a result of oid. The others are those of Lookup. The values of the records are
// unchecked, as in Lookup.
func CheckResults(ctx context.Context, g objectstore.Getter, t Tree, oid string, after []byte, limit int) (records []Record, more bool, err error) { //nolint:revive // argument-limit: as ForgeOperations.
	if !validOID(oid) {
		return nil, false, fmt.Errorf("%w: OID", ErrKey)
	}
	prefix := checkResultPrefix(oid)
	start := prefix
	if after != nil {
		if !IsCheckResultKey(oid, after) {
			return nil, false, fmt.Errorf("%w: not a check result of the commit", ErrKey)
		}
		start = after
	}
	return readPage(ctx, g, t, prefix, start, limit)
}

// IsCheckResultKey reports whether key has the form of the key of a check result of the
// commit oid. The index need not have one under it.
func IsCheckResultKey(oid string, key []byte) bool {
	prefix := checkResultPrefix(oid)
	return validOID(oid) && len(key) == len(prefix)+sha512.Size384 && bytes.HasPrefix(key, prefix)
}

func checkResultPrefix(oid string) []byte { return append([]byte{kindCheckResult}, oid...) }

// CheckStoredState refuses a state in the encoded result b that decoding would
// cut to its low 32 bits, because the rest could read as success. It checks every
// occurrence of the state and nothing else about the result.
func CheckStoredState(b []byte) error {
	return checkVarints(b, (&margitv1.ReviewCheckResult{}).ProtoReflect().Descriptor())
}

func checkCheckResult(seq uint64, c *margitv1.ReviewCheckResult) error {
	switch {
	case seq < 2:
		// Sequence 1 always creates the repository.
		return errors.New("sequence below 2")
	case !ValidCheckContext(c.GetContext()):
		return errors.New("invalid context")
	case c.GetState() < margitv1.CheckState_CHECK_STATE_PENDING || c.GetState() > margitv1.CheckState_CHECK_STATE_SKIPPED:
		return errors.New("invalid state")
	case !ulid.Valid(c.GetId()):
		return errors.New("invalid ID")
	case c.GetAfter() == 1 || c.GetAfter() >= seq:
		return errors.New("replaced result isn't from an earlier report")
	case len(c.GetDescription()) > maxDescriptionSize:
		return fmt.Errorf("description over the limit of %d bytes", maxDescriptionSize)
	case !ValidTargetURL(c.GetTargetUrl()):
		return errors.New("invalid target URL")
	case !ValidReporter(c.GetReporterSubject()):
		return errors.New("invalid reporter")
	case !ulid.Valid(c.GetTokenId()):
		return errors.New("invalid token ID")
	case len(c.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return nil
}

// ValidCheckContext reports whether s can name a check. The rules are in
// docs/spec/04-formats.md, section 3.5.1.
func ValidCheckContext(s string) bool {
	return len(s) >= 1 && len(s) <= maxContextSize && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// ValidReporter reports whether subject is the full subject of a service account.
func ValidReporter(subject string) bool {
	name, ok := strings.CutPrefix(subject, "serviceaccount:")

	// CheckOrg copies the name into its error, so the size is checked first.
	return ok && len(name) <= maxReporterName && names.CheckOrg(name) == nil
}

// ValidTargetURL reports whether s is empty or a link allowed by Spec 4,
// section 3.5.12. It cannot detect every credential in a link.
func ValidTargetURL(s string) bool {
	if s == "" {
		return true
	}

	// url.Parse accepts control characters in a fragment.
	if len(s) > maxTargetURLSize || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}

	// Userinfo can hold a password, and WAL entries never hold a credential.
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && !hasCredentialParam(s)
}

// hasCredentialParam reports whether the query or fragment of the URL s has a
// parameter whose name says that its value is a credential. A secret under any
// other name, in a value or in the path goes unnoticed.
func hasCredentialParam(s string) bool {
	i := strings.IndexAny(s, "?#")
	if i < 0 {
		return false
	}

	// Some servers split at a semicolon too, and a fragment can hold a route with
	// a query of its own.
	for _, param := range strings.FieldsFunc(s[i:], func(r rune) bool { return strings.ContainsRune("?#&;", r) }) {
		name, _, ok := strings.Cut(param, "=")
		if !ok {
			continue
		}

		// A name with a broken escape decodes to "", which isn't in the list.
		name, _ = url.QueryUnescape(name)
		switch strings.ToLower(name) {
		case "access_token", "refresh_token", "id_token", "private_token", "job_token", "token",
			"client_secret", "password", "api_key", "apikey", "x-amz-signature", "x-goog-signature":
			return true
		}
	}
	return false
}
