package storageapi

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// These helpers write and read values as protojson did, so moving the
// handlers to the generated types leaves the wire format unchanged. See
// docs/adr/0038-storage-api-openapi.md.

// decimal writes a 64-bit integer as a decimal string.
func decimal[T int64 | uint64](n T) string {
	if v, ok := any(n).(uint64); ok {
		return strconv.FormatUint(v, 10)
	}
	return strconv.FormatInt(int64(n), 10)
}

// timeString writes t in UTC with 0, 3, 6 or 9 fraction digits.
func timeString(t time.Time) *string {
	x := t.UTC().Format("2006-01-02T15:04:05.000000000")
	x = strings.TrimSuffix(x, "000")
	x = strings.TrimSuffix(x, "000")
	x = strings.TrimSuffix(x, ".000")
	x += "Z"
	return &x
}

// timestamp writes a bucket time, and nil for an unset one.
func timestamp(t *timestamppb.Timestamp) *string {
	if t == nil {
		return nil
	}
	return timeString(t.AsTime())
}

// durationPattern is the grammar of a protojson duration, such as "3600s" or
// "1.5s".
var durationPattern = regexp.MustCompile(`^[+-]?((0|[1-9][0-9]*)(\.[0-9]{0,9})?|\.[0-9]{0,9})s$`)

// maxDurationSeconds is the range of a protobuf Duration, 10,000 years.
const maxDurationSeconds = 315_576_000_000

// parseTTL parses a protojson duration. ok is false for one that protojson
// refused as malformed JSON: outside the grammar or the range of a Duration.
// One that time.Duration can't hold parses as 0, which the token check
// refuses, as it refused the saturated value protojson gave.
func parseTTL(s string) (d time.Duration, ok bool) {
	if !durationPattern.MatchString(s) {
		return 0, false
	}
	secs, _, _ := strings.Cut(strings.TrimLeft(strings.TrimSuffix(s, "s"), "+-"), ".")
	if secs != "" {
		if n, err := strconv.ParseInt(secs, 10, 64); err != nil || n > maxDurationSeconds {
			return 0, false
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, true
	}
	return d, true
}
