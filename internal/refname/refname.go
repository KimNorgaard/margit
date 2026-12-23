// Package refname checks git ref names.
// See docs/adr/0013-orgs-and-repositories.md.
package refname

import (
	"bytes"
	"errors"
	"fmt"
)

// ErrInvalid means a ref name breaks git's rules.
var ErrInvalid = errors.New("refname: invalid")

const (
	refsPrefix   = "refs/"
	branchPrefix = "refs/heads/"
)

// Check returns ErrInvalid unless ref is under refs/ and passes
// git check-ref-format. Names need not be UTF-8, as in git.
func Check(ref []byte) error {
	if !bytes.HasPrefix(ref, []byte(refsPrefix)) {
		return fmt.Errorf("%w: %q isn't under %s", ErrInvalid, ref, refsPrefix)
	}
	if reason := brokenRule(ref); reason != "" {
		return fmt.Errorf("%w: %q %s", ErrInvalid, ref, reason)
	}
	return nil
}

// Valid reports whether Check accepts ref, for callers whose errors must not
// repeat a name of any length.
func Valid(ref []byte) bool {
	return bytes.HasPrefix(ref, []byte(refsPrefix)) && brokenRule(ref) == ""
}

// CheckBranch returns ErrInvalid unless ref is refs/heads/<name> and <name>
// passes git check-ref-format --branch. Names need not be UTF-8, as in git.
func CheckBranch(ref []byte) error {
	name, ok := bytes.CutPrefix(ref, []byte(branchPrefix))
	switch {
	case !ok:
		return fmt.Errorf("%w: %q isn't under %s", ErrInvalid, ref, branchPrefix)
	case len(name) == 0, name[0] == '-', string(name) == "HEAD":
		return fmt.Errorf("%w: branch %q", ErrInvalid, name)
	}
	if reason := brokenRule(ref); reason != "" {
		return fmt.Errorf("%w: %q %s", ErrInvalid, ref, reason)
	}
	return nil
}

// brokenRule applies the rules in git-check-ref-format(1) to a full ref name, and
// returns the rule ref breaks, or "" if it breaks none.
func brokenRule(ref []byte) string {
	switch {
	case bytes.Contains(ref, []byte("..")):
		return `contains ".."`
	case bytes.Contains(ref, []byte("@{")):
		return `contains "@{"`
	case bytes.HasSuffix(ref, []byte(".")):
		return `ends with "."`
	}
	if i := bytes.IndexFunc(ref, func(r rune) bool {
		return r < 0x20 || r == 0x7f || bytes.ContainsRune([]byte(" ~^:?*[\\"), r)
	}); i >= 0 {
		return fmt.Sprintf("contains %q", ref[i])
	}
	for c := range bytes.SplitSeq(ref, []byte("/")) {
		switch {
		case len(c) == 0:
			return "has an empty component"
		case c[0] == '.':
			return `has a component that starts with "."`
		case bytes.HasSuffix(c, []byte(".lock")):
			return `has a component that ends with ".lock"`
		}
	}
	return ""
}
