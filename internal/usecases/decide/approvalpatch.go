package decide

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxApprovalPatch bounds the patch of an approval or merge page, as Git prints it.
const maxApprovalPatch = 1 << 20

// ErrPatchNotShown means that a person can't approve or merge the version in the browser,
// because the page can't show its patch. They can still use the API. The message is
// safe to show them.
var ErrPatchNotShown = errors.New("this page can't show the patch")

// ApprovalPatch is the whole patch from the registered merge base to the source commit.
type ApprovalPatch struct {
	// Text is valid UTF-8 and is empty if the version changes no file. It can still
	// hold other control characters, such as NUL and CR.
	Text string

	// HasBidi says that U+FFFD replaced bidirectional control characters in Text.
	HasBidi bool

	// Binary lists the files that Git reports as binary, also those that only moved.
	Binary []BinaryFile
}

// BinaryFile names a file whose content the patch leaves out. A path with a quote, a
// backslash, a space at either end or anything but printable ASCII is a quoted Go string
// in ASCII, so no character is invisible or changes the order of the others.
type BinaryFile struct {
	Path string

	// OldPath is empty unless the file was renamed.
	OldPath string
}

// checkPatchShown returns ErrPatchNotShown if the page can't show the patch of the
// version that r names. commits are its proposed commits, and reads is the request's.
func (d Decider) checkPatchShown(ctx context.Context, accountID, repoID string, snap manifest.Snapshot, r *margitv1.Approve, commits []string, reads *wal.ReviewReads) error { //nolint:revive // argument-limit: as proposed, with the commits it listed.
	// As in wal.Writer.ApproveWithReads, this keeps the path that the commit changes
	// before CheckEligible can fill reads. The receipt's is kept already.
	key, err := reviewindex.ApprovalKey(r.GetPullRequestId(), r.GetVersionId(), accountID)
	if err != nil {
		return err
	}
	if _, _, err := reads.Lookup(ctx, repoID, snap.Manifest, key); err != nil {
		return fmt.Errorf("decide: look up the approval: %w", err)
	}

	// The writer checks this again. Here it keeps git from a merge base that isn't the
	// registered one.
	tree := reviewindex.Tree{RepoID: repoID, ManifestVersion: snap.Manifest.GetSchemaVersion(), Review: snap.Manifest.GetReview()}
	if err := reviewindex.CheckEligible(ctx, reads, tree, accountID, r, commits); err != nil {
		return err
	}
	_, err = d.approvalPatch(ctx, repoID, snap, approved(r), r.GetMergeBase(), reviewindex.ErrApprovalRefused)
	return err
}

// approvalPatch reads the patch from mergeBase to the source of c. It returns refusal if
// a branch has moved, because the repository may lack the commits then, and
// ErrPatchNotShown for a patch that is too large or isn't UTF-8.
func (d Decider) approvalPatch(ctx context.Context, repoID string, snap manifest.Snapshot, c comparison, mergeBase string, refusal error) (*ApprovalPatch, error) { //nolint:revive // argument-limit: as listProposed, with the merge base.
	if err := checkTips(snap.Manifest, c, refusal); err != nil {
		return nil, err
	}
	var text []byte
	var over, valid bool
	var binary []BinaryFile
	err := d.withGit(ctx, repoID, snap, func(ctx context.Context, gitDir string, _ *margitv1.Manifest) error {
		diff := func(args ...string) ([]byte, bool, error) {
			args = append(append([]string{"diff"}, args...), "--find-renames", "--end-of-options", mergeBase, c.sourceOID)
			return gitexec.Capture(ctx, maxApprovalPatch, func(ctx context.Context) *exec.Cmd {
				return d.Git.Command(ctx, gitDir, gitexec.Read, []string{"GIT_DIR=" + gitDir}, args...)
			})
		}
		var err error
		if text, over, err = diff(); err != nil || over {
			return err
		}
		if valid = utf8.Valid(text); !valid {
			return nil
		}

		// The patch doesn't mark a binary file that only moved, and its line for the
		// others is ambiguous if a path contains " and ".
		counts, cut, err := diff("--numstat", "-z")
		if err != nil {
			return err
		}

		// Each count is shorter than the header of its file in the patch.
		if cut {
			return errors.New("git diff printed more counts than fit the patch")
		}

		// Git prints a header and a count for every changed file, also for one that only
		// moved or changed its mode.
		if (len(text) == 0) != (len(counts) == 0) {
			return errors.New("git diff printed a patch without counts, or counts without a patch")
		}
		binary, err = binaryFiles(counts)
		return err
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("decide: read the patch: %w", err)
	case over:
		return nil, fmt.Errorf("%w: it is larger than 1 MiB", ErrPatchNotShown)
	case !valid:
		return nil, fmt.Errorf("%w: it isn't valid UTF-8", ErrPatchNotShown)
	}
	p := &ApprovalPatch{Binary: binary}
	p.Text = strings.Map(func(c rune) rune {
		if c >= utf8.RuneSelf && unicode.Is(unicode.Bidi_Control, c) {
			p.HasBidi = true
			return unicode.ReplacementChar
		}
		return c
	}, string(text))
	return p, nil
}

// binaryFiles returns the binary files in b, the output of git diff --numstat -z. Git
// prints "-" as both counts of a binary file and two decimal numbers for any other. A
// rename has an empty path, followed by the old and the new one.
func binaryFiles(b []byte) ([]BinaryFile, error) {
	var files []BinaryFile
	for len(b) > 0 {
		rec, rest, ok := bytes.Cut(b, []byte{0})
		f := bytes.SplitN(rec, []byte{'\t'}, 3)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git diff printed the count %q", rec)
		}
		isBinary := string(f[0]) == "-" && string(f[1]) == "-"
		if !isBinary {
			_, errAdded := strconv.ParseUint(string(f[0]), 10, 64)
			_, errDeleted := strconv.ParseUint(string(f[1]), 10, 64)
			if errAdded != nil || errDeleted != nil {
				return nil, fmt.Errorf("git diff printed the count %q", rec)
			}
		}
		var oldPath []byte
		path := f[2]
		if len(path) == 0 {
			var okOld, okNew bool
			oldPath, rest, okOld = bytes.Cut(rest, []byte{0})
			path, rest, okNew = bytes.Cut(rest, []byte{0})
			if !okOld || !okNew || len(oldPath) == 0 || len(path) == 0 {
				return nil, errors.New("git diff printed an incomplete rename")
			}
		}
		if isBinary {
			files = append(files, BinaryFile{Path: displayPath(path), OldPath: displayPath(oldPath)})
		}
		b = rest
	}
	return files, nil
}

// displayPath returns path as BinaryFile documents it.
func displayPath(path []byte) string {
	s := string(path)
	if q := strconv.QuoteToASCII(s); q != `"`+s+`"` || strings.Trim(s, " ") != s {
		return q
	}
	return s
}
