package s3

import (
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestCheckSize(t *testing.T) {
	cases := []struct {
		body   string
		offset int64
		size   int64
		ok     bool
	}{
		{"abcdef", 0, 6, true},
		{"abcdef", 2, 4, true},
		{"abcdef", 0, 3, false},
		{"abc", 0, 10, false},
		{"", 0, 0, true},
	}
	for _, c := range cases {
		r := strings.NewReader(c.body)
		if _, err := r.Seek(c.offset, 0); err != nil {
			t.Fatal(err)
		}
		err := checkSize(r, c.size)
		if (err == nil) != c.ok {
			t.Errorf("checkSize(%q at %d, %d) = %v, want ok=%v", c.body, c.offset, c.size, err, c.ok)
		}
		if pos, _ := r.Seek(0, 1); pos != c.offset {
			t.Errorf("checkSize moved the body from %d to %d", c.offset, pos)
		}
	}
}

func TestMerge(t *testing.T) {
	objects := []types.Object{{Key: aws.String("a-c")}, {Key: aws.String("a0")}, {Key: aws.String("b")}}
	prefixes := []types.CommonPrefix{{Prefix: aws.String("a/")}, {Prefix: aws.String("c/")}}
	entries := merge(objects, prefixes)
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		k := e.Key
		if e.IsPrefix {
			k += " (prefix)"
		}
		got = append(got, k)
	}
	want := []string{"a-c", "a/ (prefix)", "a0", "b", "c/ (prefix)"}
	if !slices.Equal(got, want) {
		t.Errorf("merge = %q, want %q", got, want)
	}
}
