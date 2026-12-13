package storageapi

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// utc returns t in UTC, so the API writes every time with Z whatever the
// pod's time zone.
func utc(t time.Time) *time.Time {
	t = t.UTC()
	return &t
}

// timestamp converts a bucket time, and returns nil for an unset one.
func timestamp(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	return utc(t.AsTime())
}
