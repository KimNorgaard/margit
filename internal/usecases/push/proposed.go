package push

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/KimNorgaard/margit/internal/gitexec"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Proposed returns the merge base of two commits, empty if they have none, and the
// commits that source reaches and target doesn't, whatever their dates are. It
// gives ErrRefused for more than wal.MaxIntroduced commits.
//
// gitDir holds the packs of m, which has both commits. The caller holds the
// repository's cache lock, shared or exclusive. It can walk the whole history of
// target, so the caller sets a deadline on ctx.
func Proposed(ctx context.Context, git *gitexec.Runner, gitDir string, m *margitv1.Manifest, source, target string) (string, []string, error) { //nolint:revive // argument-limit: where git runs and the two commits.
	req := Request{Git: git, GitDir: gitDir}

	// They are what a push of source would introduce if target were the only ref.
	// This also checks the packs before any git runs.
	only := &margitv1.Manifest{Packs: m.GetPacks(), Refs: []*margitv1.Ref{{Oid: target}}}
	found, err := introducedCommits(ctx, req, only, []*margitv1.RefUpdate{{NewOid: source}}, true)
	if err != nil {
		return "", nil, err
	}
	base, err := mergeBase(ctx, req, source, target)
	if err != nil {
		return "", nil, err
	}
	commits := make([]string, len(found))
	for i, c := range found {
		commits[i] = c.OID
	}
	return base, commits, nil
}

// mergeBase returns the merge base of two commits, empty if they have none.
func mergeBase(ctx context.Context, req Request, source, target string) (string, error) {
	// With several merge bases git picks one, and the order of the arguments can
	// matter. Compare in the Storage API has the same order.
	cmd := req.Git.Command(ctx, req.GitDir, gitexec.Read, nil, "--git-dir="+req.GitDir, "merge-base", "--end-of-options", target, source)

	// A Buffer keeps nothing of a write past its limit. Both limits are above the
	// 32 KiB that os/exec copies at once, so output that is too long still shows.
	stdout, stderr := gitexec.NewBuffer(maxStderr), gitexec.NewBuffer(maxStderr)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := gitexec.Run(cmd)
	out, msg := stdout.Bytes(), stderr.Bytes()

	status := 0
	if err != nil {
		status = -1
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			status = ee.ExitCode()
		}
	}
	base, ok := parseMergeBase(status, out, msg)
	switch {
	case ok:
		return base, nil
	case err != nil:
		return "", fmt.Errorf("%w: stdout %.100q, stderr %q", err, out, msg)
	default:
		return "", fmt.Errorf("push: merge-base answered %.100q, stderr %q", out, msg)
	}
}

// parseMergeBase reads merge-base's answer, which must be one whole line with the
// commit. Git shows that there is none with status 1 and no output at all, so any
// output with that status is invalid. status is -1 if git gave none.
func parseMergeBase(status int, stdout, stderr []byte) (base string, ok bool) {
	if len(stderr) > 0 {
		return "", false
	}
	if status == 1 {
		return "", len(stdout) == 0
	}
	id, ok := bytes.CutSuffix(stdout, []byte("\n"))
	if status != 0 || !ok || !isOID(id) || string(id) == zeroOID {
		return "", false
	}
	return string(id), true
}
