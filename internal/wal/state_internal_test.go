package wal

import (
	"bytes"
	"errors"
	"math"
	"testing"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestFieldLength checks the lengths around the largest one that fits in four
// bytes. It passes lengths alone, because a real name would take 4 GiB.
func TestFieldLength(t *testing.T) {
	for n, want := range map[uint64][]byte{
		0:                  {0, 0, 0, 0},
		0x01020304:         {1, 2, 3, 4},
		math.MaxUint32:     {0xff, 0xff, 0xff, 0xff},
		math.MaxUint32 + 1: nil,
		math.MaxUint32 + 5: nil,
		math.MaxUint64:     nil,
	} {
		got, err := fieldLength(n, math.MaxUint32)
		if !bytes.Equal(got, want) || errors.Is(err, ErrStateLength) != (want == nil) {
			t.Errorf("fieldLength(%d) = %x, %v, want %x", n, got, err, want)
		}
	}
}

// TestStateHashLength checks that a default branch or ref name over the limit
// leaves the state without a hash. A lower limit stands in for 4 GiB.
func TestStateHashLength(t *testing.T) {
	const fits, tooLong = "refs/heads/main", "refs/heads/main2"
	for name, tc := range map[string]struct {
		branch, ref string
		want        error
	}{
		"at the limit":            {fits, fits, nil},
		"default branch too long": {tooLong, fits, ErrStateLength},
		"ref name too long":       {fits, tooLong, ErrStateLength},
	} {
		t.Run(name, func(t *testing.T) {
			m := &margitv1.Manifest{
				DefaultBranch: []byte(tc.branch),
				Refs:          []*margitv1.Ref{{Name: []byte(tc.ref), Oid: "1111111111111111111111111111111111111111"}},
			}
			full, err := StateHash(m)
			if err != nil {
				t.Fatal(err)
			}
			want := full
			if tc.want != nil {
				want = nil
			}
			got, err := hashWithFieldLimit(m, uint32(len(fits)))
			if !errors.Is(err, tc.want) || !bytes.Equal(got, want) {
				t.Errorf("hashWithFieldLimit =%x, %v, want %x, %v", got, err, want, tc.want)
			}
		})
	}
}
