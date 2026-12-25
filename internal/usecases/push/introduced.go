package push

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/KimNorgaard/margit/internal/gitexec"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// maxIntroduced is how many commits a push that advances the review index may
// introduce. See docs/adr/0087-review-storage.md.
const maxIntroduced = 1000

// maxStderr is how much git may write to stderr before it is stopped.
const maxStderr = 64 << 10

// missingObject is what cat-file answers in place of a type.
const missingObject = "missing"

// introducedCommit is a commit that a push introduces.
type introducedCommit struct {
	OID string
	// Held is true if the repository already had the commit before the push,
	// though no ref reached it. The quarantine can hold it too. If the review
	// index has no introducer for such a commit, an earlier one is unknown.
	Held bool
}

// introducedCommits returns each commit that updates make reachable and that no
// ref in m reached, m being the manifest one commit attempt replaces. A retry
// needs a new call, because a concurrent deletion can add commits. It refuses
// more than maxIntroduced, so a push that leaves the review index as it is,
// such as one under a restored marker, must not call it.
//
// The refs come from m alone, because those in req.Snapshot and req.GitDir can
// be out of date. req.GitDir must hold every pack of m. The caller has checked
// that the new targets are connected, and holds the repository's exclusive
// cache lock, so that no pack file changes between checkPacks and the walks.
func introducedCommits(ctx context.Context, req Request, m *margitv1.Manifest, updates []*margitv1.RefUpdate) ([]introducedCommit, error) {
	if err := checkPacks(ctx, req.GitDir, m); err != nil {
		return nil, err
	}
	var in, old bytes.Buffer
	for _, u := range updates {
		if u.GetNewOid() != "" {
			in.WriteString(u.GetNewOid() + "\n")
		}
	}
	if in.Len() == 0 {
		return nil, nil
	}
	for _, r := range m.GetRefs() {
		old.WriteString(r.GetOid() + "\n")
		in.WriteString("^" + r.GetOid() + "\n")
	}

	// With exclusions, rev-list stops early when commit dates run backwards,
	// and can then also list commits that a ref in m reaches. It never leaves
	// out one that the push introduces. If wrong commits fill the list, they
	// become exclusions too, so that Git skips their history, and the walk
	// starts over. One commit past the limit shows that the push exceeds it.
	const maxListed = maxIntroduced + 1
	excluded := make(map[string]bool)
	for {
		var listed []string
		if err := revList(ctx, req, in.Bytes(), func(id string) error {
			if len(listed) == maxListed {
				return gitexec.ErrTooLarge
			}

			// Without this check, a wrong answer could repeat forever.
			if excluded[id] {
				return fmt.Errorf("push: rev-list listed the excluded commit %s", id)
			}
			listed = append(listed, id)
			return nil
		}, "--max-count="+strconv.Itoa(maxListed)); err != nil {
			return nil, err
		}
		found, err := lookUp(ctx, req, listed)
		if err != nil {
			return nil, err
		}
		reached, err := reachedBy(ctx, req, old.Bytes(), found)
		if err != nil {
			return nil, err
		}
		if len(listed)-len(reached) > maxIntroduced {
			return nil, refused("it introduces more than %d commits", maxIntroduced)
		}
		if len(listed) < maxListed {
			return slices.DeleteFunc(found, func(c introducedCommit) bool { return reached[c.OID] }), nil
		}
		for c := range reached {
			excluded[c] = true
			in.WriteString("^" + c + "\n")
		}
	}
}

// reachedBy returns those of commits that the OIDs in old reach. It walks from
// old without exclusions, because rev-list then reads the whole history,
// whatever the commit dates are. It skips the walk if the repository held none
// of commits, because it holds every commit that old reaches. A held commit can
// be unreachable, so only the walk decides about those.
func reachedBy(ctx context.Context, req Request, old []byte, commits []introducedCommit) (map[string]bool, error) {
	if !slices.ContainsFunc(commits, func(c introducedCommit) bool { return c.Held }) {
		return nil, nil
	}
	listed := make(map[string]bool, len(commits))
	for _, c := range commits {
		listed[c.OID] = true
	}
	reached := make(map[string]bool)
	if err := revList(ctx, req, old, func(id string) error {
		if listed[id] {
			reached[id] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return reached, nil
}

// revList calls each for every commit that rev-list lists for the revisions in
// stdin.
func revList(ctx context.Context, req Request, stdin []byte, each func(id string) error, args ...string) error {
	cmd := req.Git.Command(ctx, req.GitDir, gitexec.Read, objectEnv(req.GitDir, req.Quarantine), append([]string{"--git-dir=" + req.GitDir, "rev-list", "--stdin"}, args...)...)
	out := oidLines{each: each}
	cmd.Stdin, cmd.Stdout = bytes.NewReader(stdin), &out
	if err := runSilent(cmd); err != nil {
		return err
	}
	return out.end()
}

// runSilent runs cmd and returns an error if git wrote anything to stderr. Git
// can exit 0 after it failed to read a pack index, and then reports the objects
// in that pack as missing.
func runSilent(cmd *exec.Cmd) error {
	stderr := gitexec.NewBuffer(maxStderr)
	cmd.Stderr = stderr
	if err := gitexec.Run(cmd); err != nil {
		return fmt.Errorf("%w: stderr %q", err, stderr.Bytes())
	}
	if msg := stderr.Bytes(); len(msg) > 0 {
		return fmt.Errorf("push: git exited 0 but wrote %q to stderr", msg)
	}
	return nil
}

// oidLines is a Writer that calls each for every line, which must be an object
// ID. It holds at most one line.
type oidLines struct {
	each func(id string) error
	line [len(zeroOID) + 1]byte
	n    int
}

func (o *oidLines) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		c := copy(o.line[o.n:], rest)
		rest = rest[c:]
		if o.n += c; o.n < len(o.line) {
			break
		}
		o.n = 0
		id, ok := bytes.CutSuffix(o.line[:], []byte("\n"))
		if !ok || !isOID(id) {
			return 0, fmt.Errorf("push: rev-list answered %q", o.line)
		}
		if err := o.each(string(id)); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// end returns an error if the output stopped inside a line.
func (o *oidLines) end() error {
	if o.n != 0 {
		return fmt.Errorf("push: rev-list ended with %q", o.line[:o.n])
	}
	return nil
}

// lookUp finds which of commits req.GitDir holds, without the quarantine. The
// caller has run checkPacks on the manifest of this attempt. Without it, a pack
// that the cache lacks would make a commit of the repository look new.
func lookUp(ctx context.Context, req Request, commits []string) ([]introducedCommit, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	var in bytes.Buffer
	for _, c := range commits {
		in.WriteString(c + "\n")
	}
	cmd := req.Git.Command(ctx, req.GitDir, gitexec.Read, nil, "--git-dir="+req.GitDir, "cat-file", catFileFormat)

	// "missing" is the longest answer that parseLookUp takes.
	out := gitexec.NewBuffer(in.Len() + len(commits)*len(" "+missingObject))
	cmd.Stdin, cmd.Stdout = &in, out
	if err := runSilent(cmd); err != nil {
		return nil, err
	}
	return parseLookUp(out.Bytes(), commits)
}

// parseLookUp reads cat-file's answer, which must be one whole line for each of
// commits, in the same order. Any type but a commit is an error, because
// rev-list listed the object as one.
func parseLookUp(answer []byte, commits []string) ([]introducedCommit, error) {
	found := make([]introducedCommit, 0, len(commits))
	for _, c := range commits {
		line, rest, ok := bytes.Cut(answer, []byte("\n"))
		state, named := bytes.CutPrefix(line, []byte(c+" "))
		held := string(state) == commitObjectType
		if !ok || !named || !held && string(state) != missingObject {
			return nil, fmt.Errorf("push: cat-file answered %.100q for commit %s", line, c)
		}
		found = append(found, introducedCommit{OID: c, Held: held})
		answer = rest
	}
	if len(answer) > 0 {
		return nil, fmt.Errorf("push: cat-file answered %.100q after the last commit", answer)
	}
	return found, nil
}

// checkPacks returns an error unless gitDir holds both files of every pack of m,
// under the names the cache gives them and with the sizes in m. rev-list fails
// on a missing ref target, but it ignores a missing ancestor of one, and would
// then list commits that the ref reaches. The indexes must also have the hashes
// in m, because git reports an object as missing without any message if its ID
// in the index is damaged.
func checkPacks(ctx context.Context, gitDir string, m *margitv1.Manifest) error {
	for _, p := range m.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			fi, err := os.Lstat(filepath.Join(gitDir, "objects", "pack", "pack-"+path.Base(ref.GetKey())))
			if err != nil {
				return fmt.Errorf("push: pack of the manifest: %w", err)
			}
			if size := fi.Size(); !fi.Mode().IsRegular() || size < 0 || uint64(size) != ref.GetSize() {
				return fmt.Errorf("push: %s isn't a regular file of %d bytes", fi.Name(), ref.GetSize())
			}
		}
		if err := checkIndex(ctx, gitDir, p.GetIndex()); err != nil {
			return err
		}
	}
	return nil
}

// checkIndex returns an error unless the local index has the SHA-384 in ref.
// The caller has checked its size.
func checkIndex(ctx context.Context, gitDir string, ref *margitv1.ObjectRef) error {
	name := "pack-" + path.Base(ref.GetKey())
	f, err := gitexec.Open(gitDir, filepath.Join("objects", "pack", name))
	if err != nil {
		return fmt.Errorf("push: index of the manifest: %w", err)
	}
	defer f.Close() //nolint:errcheck // Read only.

	// One byte past the size shows a file that grew.
	r := io.LimitReader(f, int64(ref.GetSize())+1) // #nosec G115 -- checkPacks found a file of this size.
	h := sha512.New384()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("push: hash %s: %w", name, err)
		}
		if _, err := io.CopyN(h, r, 1<<20); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("push: hash %s: %w", name, err)
		}
	}
	if !bytes.Equal(h.Sum(nil), ref.GetSha384()) {
		return fmt.Errorf("push: %s doesn't have the SHA-384 in the manifest", name)
	}
	return nil
}
