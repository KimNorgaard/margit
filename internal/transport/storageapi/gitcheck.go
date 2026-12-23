package storageapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// maxGitError bounds the output of git that a report holds.
	maxGitError = 4 << 10

	// maxMissing bounds the missing objects the check holds in memory, and
	// maxNamed those a report names.
	maxMissing = 1 << 20
	maxNamed   = 100
)

// gitCheck looks for damage that a pack's hash can't show: an index that
// doesn't match its pack, and objects that the refs need and no pack holds.
// Only those two are problems. Everything else that goes wrong is an error,
// because git exits with the same code for damage and for running out of
// memory. See docs/adr/0073-git-check-in-verify.md.
type gitCheck struct {
	run *gitexec.Runner
	dir string // a bare repository
	n   int    // packs written
	err error  // the first failure to write one
}

// newGitCheck creates the check's directory under runDir. The caller removes
// it.
func newGitCheck(run *gitexec.Runner, runDir string) (*gitCheck, error) {
	g := &gitCheck{run: run, dir: filepath.Join(runDir, "verify-"+ulid.New(time.Now()))}
	return g, os.MkdirAll(g.packDir(), 0o700)
}

func (g *gitCheck) packDir() string { return filepath.Join(g.dir, "objects", "pack") }

func (g *gitCheck) base(i int) string { return fmt.Sprintf("pack-%d", i) }

// spill returns a writer for the next pack. The writer never fails, so a full
// volume ends the git check and not the check of the pack's hash.
func (g *gitCheck) spill() *spill {
	s := &spill{g: g}
	f, err := os.OpenFile(filepath.Join(g.packDir(), g.base(g.n)+".pack"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	g.n++
	if err != nil {
		g.fail(err)
		return s
	}
	s.f = f
	return s
}

func (g *gitCheck) fail(err error) {
	if g.err == nil {
		g.err = err
	}
}

type spill struct {
	g *gitCheck
	f *os.File
}

func (s *spill) Write(p []byte) (int, error) {
	if s.f != nil && s.g.err == nil {
		if _, err := s.f.Write(p); err != nil {
			s.g.fail(err)
		}
	}
	return len(p), nil
}

func (s *spill) Close() error {
	if s.f != nil {
		if err := s.f.Close(); err != nil {
			s.g.fail(err)
		}
	}
	return nil
}

// check checks the packs of m, which spill wrote in m's order, and calls
// problem for each damage it finds.
func (g *gitCheck) check(ctx context.Context, repoID string, m *margitv1.Manifest, problem func(key, format string, a ...any)) error {
	if g.err != nil {
		return g.err
	}
	for i, p := range m.GetPacks() {
		same, err := g.reindex(ctx, g.base(i), p.GetIndex())
		if err != nil {
			return fmt.Errorf("index %s: %w", p.GetData().GetKey(), err)
		}
		if !same {
			problem(p.GetIndex().GetKey(), "doesn't match the index git builds from the pack")
		}
	}
	if err := cache.WriteMeta(g.dir, m); err != nil {
		return err
	}
	missing, err := g.missing(ctx)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		for _, oid := range missing[:min(len(missing), maxNamed)] {
			problem(manifest.Key(repoID), "object %x is missing", oid)
		}
		if len(missing) > maxNamed {
			problem(manifest.Key(repoID), "%d objects are missing in total", len(missing))
		}
		return nil
	}

	// fsck prints what it finds to both.
	out := &output{}
	return g.git(ctx, gitexec.Read, out, out, "fsck", "--full", "--no-dangling", "--no-progress")
}

// git runs git on the repository. The error holds what git wrote to stderr.
func (g *gitCheck) git(ctx context.Context, access gitexec.Access, stdout io.Writer, stderr *output, args ...string) error {
	cmd := g.run.Command(ctx, g.dir, access, []string{"GIT_DIR=" + g.dir}, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := gitexec.Run(cmd)
	stderr.flush()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		// Run's own text holds the arguments, with the server's paths.
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			err = ee
		}
		return fmt.Errorf("git %s: %w: %s", args[0], err, stderr.kept.Bytes())
	}
	return nil
}

// reindex builds the index of the pack base from the pack alone, and reports
// whether it is the one that want names. git reads only the new one.
func (g *gitCheck) reindex(ctx context.Context, base string, want *margitv1.ObjectRef) (bool, error) {
	pack := filepath.Join(g.packDir(), base)
	if err := g.git(ctx, gitexec.Write, io.Discard, &output{}, "index-pack", "-o", pack+".idx", pack+".pack"); err != nil {
		return false, err
	}
	f, err := g.openIndex(base)
	if err != nil {
		return false, err
	}
	defer f.Close() //nolint:errcheck // Read only.

	// A compromised git can write a sparse file that takes hours to hash.
	if fi, err := f.Stat(); err != nil {
		return false, err
	} else if uint64(fi.Size()) /* #nosec G115 -- A regular file's size is never negative. */ != want.GetSize() {
		return false, nil
	}
	h := sha512.New384()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return bytes.Equal(h.Sum(nil), want.GetSha384()), nil
}

// openIndex opens an index that git wrote. git can replace every directory
// below g.dir, so only g.dir itself is trusted.
func (g *gitCheck) openIndex(base string) (*os.File, error) {
	return gitexec.Open(g.dir, filepath.Join("objects", "pack", base+".idx"))
}

// missing returns the objects that the refs need and no pack holds.
func (g *gitCheck) missing(ctx context.Context) ([][20]byte, error) {
	var oids [][20]byte
	var bad error
	stdout := &lines{fn: func(line []byte) {
		hexOID, ok := bytes.CutPrefix(line, []byte("?"))
		if !ok || bad != nil {
			return
		}
		var oid [20]byte
		if n, err := hex.Decode(oid[:], hexOID[:min(len(hexOID), 40)]); err != nil || n != 20 || len(hexOID) != 40 {
			bad = errors.New("git rev-list: unexpected output")
		} else if len(oids) == maxMissing {
			bad = fmt.Errorf("more than %d objects are missing", maxMissing)
		} else {
			oids = append(oids, oid)
		}
	}}
	stderr := &output{all: true}
	if err := g.git(ctx, gitexec.Read, stdout, stderr, "rev-list", "--objects", "--all", "--missing=print"); err != nil {
		return nil, err
	}
	stdout.flush()
	if bad != nil {
		return nil, bad
	}
	if stderr.kept.Len() > 0 {
		return nil, fmt.Errorf("git rev-list: %s", stderr.kept.Bytes())
	}
	if len(oids) == 0 {
		return nil, nil
	}

	// git also calls an object missing when it can't open its pack.
	want := make(map[[20]byte]bool, len(oids))
	for _, oid := range oids {
		want[oid] = true
	}
	for i := range g.n {
		held, err := g.holds(ctx, g.base(i), want)
		if err != nil {
			return nil, err
		}
		if held != nil {
			return nil, fmt.Errorf("git rev-list: can't read object %x, which a pack holds", *held)
		}
	}
	return oids, nil
}

// holds returns the first object ID in base's index that is in want, or nil.
// See https://git-scm.com/docs/gitformat-pack.
func (g *gitCheck) holds(ctx context.Context, base string, want map[[20]byte]bool) (*[20]byte, error) {
	f, err := g.openIndex(base)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // Read only.
	r := bufio.NewReader(f)
	var head [8 + 256*4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, fmt.Errorf("read %s.idx: %w", base, err)
	}
	if !bytes.Equal(head[:8], []byte{0xff, 't', 'O', 'c', 0, 0, 0, 2}) {
		return nil, fmt.Errorf("%s.idx isn't a version 2 pack index", base)
	}
	for range binary.BigEndian.Uint32(head[len(head)-4:]) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var oid [20]byte
		if _, err := io.ReadFull(r, oid[:]); err != nil {
			return nil, fmt.Errorf("read %s.idx: %w", base, err)
		}
		if want[oid] {
			return &oid, nil
		}
	}
	return nil, nil
}

// lines calls fn with each line written to it, cut to maxGitError bytes.
type lines struct {
	fn   func(line []byte)
	line []byte
}

func (l *lines) Write(p []byte) (int, error) {
	n := len(p)
	for {
		line, rest, ended := bytes.Cut(p, []byte("\n"))
		l.line = append(l.line, line[:min(len(line), maxGitError-len(l.line))]...)
		if !ended {
			return n, nil
		}
		l.fn(l.line)
		l.line, p = l.line[:0], rest
	}
}

// flush passes on a last line without a newline.
func (l *lines) flush() {
	if len(l.line) > 0 {
		l.fn(l.line)
		l.line = nil
	}
}

// output keeps the first maxGitError bytes of what git prints. It leaves out
// warnings and notices unless all is set, because a pusher can cause many.
type output struct {
	lines
	all  bool
	kept bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.fn = o.keep
	return o.lines.Write(p)
}

func (o *output) keep(line []byte) {
	if !o.all && (bytes.HasPrefix(line, []byte("warning")) || bytes.HasPrefix(line, []byte("notice"))) {
		return
	}
	line = append(bytes.Clone(line), '\n')
	o.kept.Write(line[:min(len(line), maxGitError-o.kept.Len())])
}

// printable replaces the control characters in s, because a pusher may have
// chosen the text that git prints.
func printable(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "?")))
}
