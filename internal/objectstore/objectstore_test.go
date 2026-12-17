package objectstore_test

import (
	"errors"
	"io"
	"strings"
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

func TestValidateKey(t *testing.T) {
	cases := []struct {
		key string
		ok  bool
	}{
		{"repos/01J/manifest", true},
		{strings.Repeat("k", objectstore.MaxKeyLen), true},
		{"", false},
		{strings.Repeat("k", objectstore.MaxKeyLen+1), false},
		{"bad-\xff", false},
	}
	for _, c := range cases {
		err := objectstore.ValidateKey(c.key)
		if c.ok && err != nil {
			t.Errorf("ValidateKey(%d bytes) = %v, want nil", len(c.key), err)
		}
		if !c.ok && !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("ValidateKey(%q) = %v, want ErrInvalidKey", c.key, err)
		}
	}
}

func TestSizedBody(t *testing.T) {
	for _, c := range []struct {
		body string
		size int64
		want error
	}{
		{"hello", 5, nil},
		{"", 0, nil},
		{"hel", 5, io.ErrUnexpectedEOF},
		{"", 5, io.ErrUnexpectedEOF},
	} {
		b, err := io.ReadAll(objectstore.SizedBody(io.NopCloser(strings.NewReader(c.body)), c.size))
		if string(b) != c.body || !errors.Is(err, c.want) {
			t.Errorf("%q with size %d: read %q, %v, want %v", c.body, c.size, b, err, c.want)
		}
	}
	if _, err := io.ReadAll(objectstore.SizedBody(io.NopCloser(strings.NewReader("hello")), 4)); err == nil {
		t.Error("read a body longer than its size without an error")
	}
}
