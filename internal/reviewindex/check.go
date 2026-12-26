package reviewindex

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/names"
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
	case !validContext(checkContext):
		return nil, fmt.Errorf("%w: check context", ErrKey)
	case !validReporter(reporter):
		return nil, fmt.Errorf("%w: reporter", ErrKey)
	}

	// Neither value can hold a zero byte, so no other pair gives this input.
	sum := sha512.Sum384([]byte(checkContext + "\x00" + reporter))
	return append(append([]byte{kindCheckResult}, oid...), sum[:]...), nil
}

// CheckResultRecord returns the record of the result c for the commit oid,
// reported in the commit seq. It gives ErrKey for an invalid oid and ErrRecord
// for a seq of 0 or an invalid c. It checks only the form of the values, not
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

func checkCheckResult(seq uint64, c *margitv1.ReviewCheckResult) error {
	switch {
	case !validContext(c.GetContext()):
		return errors.New("invalid context")
	case c.GetState() < margitv1.CheckState_CHECK_STATE_PENDING || c.GetState() > margitv1.CheckState_CHECK_STATE_SKIPPED:
		return errors.New("invalid state")
	case !ulid.Valid(c.GetId()):
		return errors.New("invalid ID")
	case c.GetAfter() >= seq:
		return errors.New("replaced result isn't from an earlier commit")
	case len(c.GetDescription()) > maxDescriptionSize:
		return fmt.Errorf("description over the limit of %d bytes", maxDescriptionSize)
	case !validTargetURL(c.GetTargetUrl()):
		return errors.New("invalid target URL")
	case !validReporter(c.GetReporterSubject()):
		return errors.New("invalid reporter")
	case !ulid.Valid(c.GetTokenId()):
		return errors.New("invalid token ID")
	case len(c.ProtoReflect().GetUnknown()) > 0:
		return errors.New("unknown field")
	}
	return nil
}

func validContext(s string) bool {
	return len(s) >= 1 && len(s) <= maxContextSize && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func validReporter(subject string) bool {
	name, ok := strings.CutPrefix(subject, "serviceaccount:")

	// CheckOrg copies the name into its error, so the size is checked first.
	return ok && len(name) <= maxReporterName && names.CheckOrg(name) == nil
}

func validTargetURL(s string) bool {
	if s == "" {
		return true
	}

	// url.Parse accepts control characters in a fragment.
	if len(s) > maxTargetURLSize || strings.ContainsFunc(s, unicode.IsControl) {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}
