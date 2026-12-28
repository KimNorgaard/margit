package push

import (
	"context"
	"fmt"
	"strings"

	"github.com/KimNorgaard/margit/internal/gitexec"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// HasCommit reports whether the repository has a commit with the full ID oid, also
// one that no ref reaches. An object of another type, such as an annotated tag of a
// commit, doesn't count.
//
// gitDir holds the packs of m. The caller holds the repository's cache lock, shared or
// exclusive, and has checked the form of oid. An error means that nothing was decided.
func HasCommit(ctx context.Context, git *gitexec.Runner, gitDir string, m *margitv1.Manifest, oid string) (bool, error) {
	// Without this, git would report a commit in a damaged or absent pack as missing.
	if err := checkPacks(ctx, gitDir, m); err != nil {
		return false, err
	}
	cmd := git.Command(ctx, gitDir, gitexec.Read, nil, "--git-dir="+gitDir, "cat-file", catFileFormat)
	out := gitexec.NewBuffer(maxStderr)
	cmd.Stdin, cmd.Stdout = strings.NewReader(oid+"\n"), out
	if err := runSilent(cmd); err != nil {
		return false, err
	}
	return parseHasCommit(out.Bytes(), oid)
}

// parseHasCommit reads cat-file's answer about oid, which must be one whole line that
// names it. Anything else is an error, because it doesn't show that the commit is absent.
func parseHasCommit(b []byte, oid string) (bool, error) {
	switch answer := string(b); answer {
	case oid + " " + commitObjectType + "\n":
		return true, nil
	case oid + " " + missingObject + "\n", oid + " tree\n", oid + " blob\n", oid + " tag\n":
		return false, nil
	default:
		return false, fmt.Errorf("push: cat-file answered %.100q for commit %s", answer, oid)
	}
}
