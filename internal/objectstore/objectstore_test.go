package objectstore_test

import (
	"errors"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

func TestCondition(t *testing.T) {
	cases := []struct {
		name       string
		cond       objectstore.Condition
		createOnly bool
		match      objectstore.Version
		err        error
	}{
		{"zero", objectstore.Condition{}, false, "", objectstore.ErrInvalidCondition},
		{"create-only", objectstore.CreateOnly(), true, "", nil},
		{"if-match", objectstore.IfMatch("v1"), false, "v1", nil},
		{"if-match empty", objectstore.IfMatch(""), false, "", objectstore.ErrInvalidCondition},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.cond.IsCreateOnly(); got != c.createOnly {
				t.Errorf("IsCreateOnly() = %v, want %v", got, c.createOnly)
			}
			if got := c.cond.MatchVersion(); got != c.match {
				t.Errorf("MatchVersion() = %q, want %q", got, c.match)
			}
			if err := c.cond.Validate(); !errors.Is(err, c.err) || (c.err == nil && err != nil) {
				t.Errorf("Validate() = %v, want %v", err, c.err)
			}
		})
	}
}
