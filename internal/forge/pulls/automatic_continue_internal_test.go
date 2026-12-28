package pulls

import "testing"

func TestMovedVersionFollows(t *testing.T) {
	first := MovedVersion{SourceMoved: true, SourceSeq: 11, TargetSeq: 5}
	for name, tt := range map[string]struct {
		change func(*MovedVersion)
		want   bool
	}{
		"same":                   {func(*MovedVersion) {}, true},
		"later source move":      {func(v *MovedVersion) { v.SourceSeq = 13 }, true},
		"later target move":      {func(v *MovedVersion) { v.TargetMoved, v.TargetSeq = true, 12 }, true},
		"earlier source move":    {func(v *MovedVersion) { v.SourceSeq = 10 }, false},
		"source didn't move":     {func(v *MovedVersion) { v.SourceMoved = false }, false},
		"later seq, no move":     {func(v *MovedVersion) { v.SourceMoved, v.SourceSeq = false, 13 }, false},
		"earlier target move":    {func(v *MovedVersion) { v.TargetSeq = 4 }, false},
		"target moved at no seq": {func(v *MovedVersion) { v.TargetMoved = true }, false},
	} {
		last := first
		tt.change(&last)
		if got := last.follows(first); got != tt.want {
			t.Errorf("%s: got %t, want %t", name, got, tt.want)
		}
	}
}
