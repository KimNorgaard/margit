package storageapi_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const gitVerify = "/-/api/v1/repos/acme/app/verify?git=true"

// gitEnv is acme/app without a push, for verify's git check.
type gitEnv struct {
	*env
	src *source
	run string // RunDir
}

func newGitEnv(t *testing.T, change func(*storageapi.Config)) *gitEnv {
	t.Helper()
	g := &gitEnv{run: t.TempDir()}
	g.env = newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.RunDir = g.run
		change(c)
	})
	g.org("acme")
	g.src = g.source(g.repo("acme", "app", false))
	return g
}

// verify runs verify with the git check, which must leave nothing behind.
func (g *gitEnv) verify() *storageapiv1.VerifyReport {
	g.t.Helper()
	var rep storageapiv1.VerifyReport
	g.do("POST", gitVerify, "admin", "").decode(g.t, http.StatusOK, &rep)
	g.empty()
	return &rep
}

func (g *gitEnv) empty() {
	g.t.Helper()
	if left, err := os.ReadDir(g.run); err != nil || len(left) != 0 {
		g.t.Errorf("RunDir holds %v, %v", left, err)
	}
}

// passed fails the test unless the check ran to its end and found problems.
func (g *gitEnv) passed(rep *storageapiv1.VerifyReport, problems ...storageapiv1.Problem) {
	g.t.Helper()
	if rep.GitChecked == nil || !*rep.GitChecked || rep.GitError != nil {
		g.t.Fatalf("git_checked %v, git_error %q", rep.GitChecked, deref(rep.GitError))
	}
	if !slices.Equal(rep.Problems, problems) {
		g.t.Errorf("problems %v\nwant %v", rep.Problems, problems)
	}
}

// failed fails the test unless the check failed with an error that holds msg,
// and found no problem.
func (g *gitEnv) failed(rep *storageapiv1.VerifyReport, msg string) {
	g.t.Helper()
	if rep.GitChecked != nil || !strings.Contains(deref(rep.GitError), msg) {
		g.t.Errorf("git_checked %v, git_error %q, want an error with %q", rep.GitChecked, deref(rep.GitError), msg)
	}
	if len(rep.Problems) != 0 {
		g.t.Errorf("problems %v from a failed check", rep.Problems)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (g *gitEnv) missing(oid string) storageapiv1.Problem {
	return storageapiv1.Problem{Key: manifest.Key(g.src.id), Message: "object " + oid + " is missing"}
}

// packOf packs the objects with the given IDs.
func (s *source) packOf(oids ...string) (data, index []byte) {
	t := s.e.t
	t.Helper()
	base := filepath.Join(t.TempDir(), "p")
	hash := s.git(strings.NewReader(strings.Join(oids, "\n")+"\n"), "pack-objects", "-q", "--window=10", base)
	data, err := os.ReadFile(base + "-" + hash + ".pack")
	if err != nil {
		t.Fatal(err)
	}
	if index, err = os.ReadFile(base + "-" + hash + ".idx"); err != nil {
		t.Fatal(err)
	}
	return data, index
}

// objects returns the IDs of everything rev reaches, but not those in without.
func (s *source) objects(rev string, without ...string) []string {
	s.e.t.Helper()
	var out []string
	for line := range strings.Lines(s.git(nil, "rev-list", "--objects", rev)) {
		oid, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !slices.Contains(without, oid) {
			out = append(out, oid)
		}
	}
	return out
}

// pushPack sets ref to oid with the given pack, as a compromised git could.
func (s *source) pushPack(ref, oid string, data, index []byte) {
	t := s.e.t
	t.Helper()
	snap, err := manifest.Read(t.Context(), s.e.s, s.id)
	if err != nil {
		t.Fatal(err)
	}
	update := &margitv1.RefUpdate{Ref: []byte(ref), NewOid: oid}
	if _, err := s.e.w.Push(t.Context(), wal.Actor{}, s.id, snap, []*margitv1.RefUpdate{update},
		&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil); err != nil {
		t.Fatal(err)
	}
}

// packIndex is a version 2 pack index that a test changes.
type packIndex []byte

func (x packIndex) count() int { return int(binary.BigEndian.Uint32(x[8+255*4:])) }

// find returns the position of oid.
func (x packIndex) find(t *testing.T, oid string) int {
	t.Helper()
	want, err := hex.DecodeString(oid)
	if err != nil {
		t.Fatal(err)
	}
	for i := range x.count() {
		if bytes.Equal(x[1032+20*i:1032+20*i+20], want) {
			return i
		}
	}
	t.Fatalf("the index lacks %s", oid)
	return 0
}

// swap exchanges the content that two object IDs lead to.
func (x packIndex) swap(i, j int) {
	n := x.count()
	for _, table := range []int{1032 + 20*n, 1032 + 24*n} { // CRCs, then offsets
		a, b := x[table+4*i:table+4*i+4], x[table+4*j:table+4*j+4]
		old := bytes.Clone(a)
		copy(a, b)
		copy(b, old)
	}
	x.seal()
}

func (x packIndex) seal() {
	sum := sha1.Sum(x[:len(x)-20])
	copy(x[len(x)-20:], sum[:])
}

func TestVerifyGitClean(t *testing.T) {
	g := newGitEnv(t, func(*storageapi.Config) {})
	g.passed(g.verify())

	c1 := g.src.commit(g.src.tree("100644 blob " + g.src.blob("one") + "\tf"))
	g.src.push("refs/heads/main", c1)
	c2 := g.src.commit(g.src.tree("100644 blob "+g.src.blob("two")+"\tf", "160000 commit "+sub+"\tsub"), c1)
	g.src.push("refs/heads/main", c2)
	g.src.push("refs/tags/v1", g.src.git(strings.NewReader("object "+c2+"\ntype commit\ntag v1\n\nno tagger\n"), "mktag", "--no-strict"))
	rep := g.verify()
	g.passed(rep)
	if rep.Packs != 3 {
		t.Errorf("%d packs, want 3", rep.Packs)
	}

	// Without the parameter, the report doesn't mention git.
	for _, q := range []string{"", "?git=false"} {
		var plain storageapiv1.VerifyReport
		g.do("POST", "/-/api/v1/repos/acme/app/verify"+q, "admin", "").decode(t, http.StatusOK, &plain)
		if plain.GitChecked != nil || plain.GitError != nil || plain.Bytes != rep.Bytes {
			t.Errorf("verify%s = %+v", q, plain)
		}
	}
	for _, q := range []string{"", "1", "TRUE"} {
		if res := g.do("POST", "/-/api/v1/repos/acme/app/verify?git="+q, "admin", ""); res.status != http.StatusUnprocessableEntity {
			t.Errorf("git=%q: %d, want 422", q, res.status)
		}
	}
}

// TestVerifyGitForgedIndex checks that an index that files content under
// another ID is reported, also beside an intact copy of the object.
func TestVerifyGitForgedIndex(t *testing.T) {
	for _, intact := range []bool{false, true} {
		t.Run(fmt.Sprintf("intact copy %v", intact), func(t *testing.T) {
			g := newGitEnv(t, func(*storageapi.Config) {})
			blob := g.src.blob("content")
			c := g.src.commit(g.src.tree("100644 blob " + blob + "\tf"))
			if intact {
				g.src.push("refs/heads/intact", c)
			}
			data, index := g.src.packOf(g.src.objects(c)...)
			x := packIndex(index)
			x[1032+20*x.find(t, blob)+19] ^= 1
			x.seal()
			g.src.pushPack("refs/heads/main", c, data, index)

			packs := read(t, g.env, g.src.id).Manifest.GetPacks()
			g.passed(g.verify(), storageapiv1.Problem{
				Key: packs[len(packs)-1].GetIndex().GetKey(), Message: "doesn't match the index git builds from the pack",
			})
		})
	}
}

// TestVerifyGitLoopingIndex checks that the check ends for an index that sends
// a delta's base to the delta itself, on which git fsck never ends.
func TestVerifyGitLoopingIndex(t *testing.T) {
	g := newGitEnv(t, func(*storageapi.Config) {})
	long := strings.Repeat("some line of text that compresses\n", 200)
	var random strings.Builder
	for i := range 400 {
		fmt.Fprintf(&random, "%x\n", sha1.Sum([]byte{byte(i), byte(i >> 8)}))
	}
	a, b := g.src.blob(random.String()), g.src.blob(random.String()+long)
	c := g.src.commit(g.src.tree("100644 blob "+a+"\ta", "100644 blob "+b+"\tb"))
	data, index := g.src.packOf(g.src.objects(c)...)

	// One of the blobs is a delta of the other, so after the swap the base's
	// ID leads to the delta.
	base := filepath.Join(t.TempDir(), "p")
	for ext, content := range map[string][]byte{".pack": data, ".idx": index} {
		if err := os.WriteFile(base+ext, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out := g.src.git(nil, "verify-pack", "-v", base+".idx"); !strings.Contains(out, "chain length = 1") {
		t.Fatalf("the pack holds no delta:\n%s", out)
	}
	x := packIndex(index)
	x.swap(x.find(t, a), x.find(t, b))
	g.src.pushPack("refs/heads/main", c, data, index)
	key := read(t, g.env, g.src.id).Manifest.GetPacks()[0].GetIndex().GetKey()
	g.passed(g.verify(), storageapiv1.Problem{Key: key, Message: "doesn't match the index git builds from the pack"})
}

// TestVerifyGitMissing checks that each kind of object that a ref needs and no
// pack holds is reported.
func TestVerifyGitMissing(t *testing.T) {
	for _, kind := range []string{"blob", "tree", "parent", "tip", "tag"} {
		t.Run(kind, func(t *testing.T) {
			g := newGitEnv(t, func(*storageapi.Config) {})
			blob := g.src.blob("content")
			tree := g.src.tree("100644 blob " + blob + "\tf")
			parent := g.src.commit(g.src.tree("100644 blob " + blob + "\told"))
			tip := g.src.commit(tree, parent)
			tag := g.src.git(strings.NewReader("object "+tip+"\ntype commit\ntag v1\ntagger t <t@example.com> 0 +0000\n\nm\n"), "mktag")
			lost := map[string]string{"blob": blob, "tree": tree, "parent": parent, "tip": tip, "tag": tag}[kind]
			data, index := g.src.packOf(g.src.objects(tag, lost)...)
			g.src.pushPack("refs/tags/v1", tag, data, index)
			g.passed(g.verify(), g.missing(lost))
		})
	}
}

func TestVerifyGitManyMissing(t *testing.T) {
	g := newGitEnv(t, func(*storageapi.Config) {})
	entries := make([]string, 0, 150)
	for i := range 150 {
		entries = append(entries, fmt.Sprintf("100644 blob %040x\tf%d", i+1, i))
	}
	c := g.src.commit(g.src.tree(entries...))
	tree := g.src.git(nil, "rev-parse", c+"^{tree}")
	data, index := g.src.packOf(c, tree)
	g.src.pushPack("refs/heads/main", c, data, index)
	rep := g.verify()
	if rep.GitChecked == nil || !*rep.GitChecked || len(rep.Problems) != 101 || rep.Problems[100].Message != "150 objects are missing in total" {
		t.Errorf("git_checked %v, %d problems, the last %v", rep.GitChecked, len(rep.Problems), rep.Problems[len(rep.Problems)-1])
	}
}

// TestVerifyGitWrongType checks that what only git fsck finds fails the check.
func TestVerifyGitWrongType(t *testing.T) {
	g := newGitEnv(t, func(*storageapi.Config) {})
	blob := g.src.blob("content")
	data, index := g.src.packOf(blob)
	g.src.pushPack("refs/heads/main", blob, data, index)
	g.failed(g.verify(), "not a commit")

	// A tree that lists a tree as a file.
	g = newGitEnv(t, func(*storageapi.Config) {})
	blob = g.src.blob("content")
	inner := g.src.tree("100644 blob " + blob + "\tf")
	raw, err := hex.DecodeString(inner)
	if err != nil {
		t.Fatal(err)
	}
	outer := g.src.git(strings.NewReader("100644 f\x00"+string(raw)), "hash-object", "-t", "tree", "-w", "--stdin")
	c := g.src.commit(outer)
	data, index = g.src.packOf(c, outer, inner, blob)
	g.src.pushPack("refs/heads/main", c, data, index)
	g.failed(g.verify(), inner)
}

// TestVerifyGitDamagedPack checks that git reads no pack when one is damaged.
func TestVerifyGitDamagedPack(t *testing.T) {
	fakeGit(t, "*) echo ran >&2; exit 1 ;;")
	g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
	g.pushMain()
	ref := read(t, g.env, g.src.id).Manifest.GetPacks()[0].GetData()
	v := &verifyEnv{walEnv: &walEnv{env: g.env, id: g.src.id}}
	v.overwrite(t, ref.GetKey(), make([]byte, ref.GetSize()))
	rep := g.verify()
	if len(rep.Problems) != 1 || rep.Problems[0].Key != ref.GetKey() || rep.GitChecked != nil || rep.GitError == nil || strings.Contains(*rep.GitError, "ran") {
		t.Errorf("problems %v, git_error %q", rep.Problems, deref(rep.GitError))
	}
}

// TestVerifyGitMissingPack checks that git reads nothing when a pack or only
// its index is missing.
func TestVerifyGitMissingPack(t *testing.T) {
	for name, ref := range map[string]func(*margitv1.Pack) *margitv1.ObjectRef{
		"data": (*margitv1.Pack).GetData, "index": (*margitv1.Pack).GetIndex,
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitEnv(t, func(*storageapi.Config) {})
			g.pushMain()
			key := ref(read(t, g.env, g.src.id).Manifest.GetPacks()[0]).GetKey()
			if err := g.s.Delete(t.Context(), key); err != nil {
				t.Fatal(err)
			}
			rep := g.verify()
			if !slices.Equal(rep.Problems, []storageapiv1.Problem{{Key: key, Message: "missing"}}) || rep.GitChecked != nil || !strings.Contains(deref(rep.GitError), "git checked nothing") {
				t.Errorf("problems %v, git_checked %v, git_error %q", rep.Problems, rep.GitChecked, deref(rep.GitError))
			}
		})
	}
}

// TestVerifyGitHostileIndex checks that files a compromised index-pack leaves
// behind can't hold up the check.
func TestVerifyGitHostileIndex(t *testing.T) {
	for name, tc := range map[string]struct {
		arms     string
		problems int
	}{
		"FIFO for the directory": {`index-pack) rm -r "$GIT_DIR/objects/pack"; mkfifo "$GIT_DIR/objects/pack"; exit 0 ;;`, 0},
		"FIFO for the index":     {`index-pack) mkfifo "$3"; exit 0 ;;`, 0},
		"sparse index":           {"index-pack) dd if=/dev/null of=\"$3\" bs=1 count=0 seek=1000000000000 2>/dev/null; exit 0 ;;\nrev-list) echo stop >&2; exit 1 ;;", 1},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, tc.arms)
			g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
			g.pushMain()
			if rep := g.verify(); len(rep.Problems) != tc.problems || rep.GitChecked != nil || rep.GitError == nil {
				t.Errorf("problems %v, git_checked %v, git_error %q", rep.Problems, rep.GitChecked, deref(rep.GitError))
			}
		})
	}
}

// TestVerifyGitUnreadableLaterPack checks that every pack's index is searched
// before an object counts as missing.
func TestVerifyGitUnreadableLaterPack(t *testing.T) {
	fakeGit(t, "rev-list) echo \"?$(awk '/two/ {print $1}' \"$GIT_DIR/packed-refs\")\"; exit 0 ;;")
	g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
	g.pushMain()
	g.src.push("refs/heads/two", g.src.commit(g.src.tree("100644 blob "+g.src.blob("two")+"\tf")))
	g.failed(g.verify(), "which a pack holds")
}

// TestVerifyGitAccess checks that only index-pack may write.
func TestVerifyGitAccess(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	g := newGitEnv(t, func(c *storageapi.Config) {
		c.Git = gitexectest.PassThrough(t)
		pass := c.Git.Exe
		c.Git.Exe = filepath.Join(t.TempDir(), "log")
		script := "#!/bin/sh\necho \"$@\" >> " + calls + "\nexec " + pass + " \"$@\"\n"
		if err := os.WriteFile(c.Git.Exe, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	})
	g.pushMain()
	g.passed(g.verify())
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		i := slices.Index(f, "--")
		got = append(got, f[i-2]+" "+f[i+2])
	}
	if want := []string{"-write index-pack", "-read rev-list", "-read fsck"}; !slices.Equal(got, want) {
		t.Errorf("git ran with %v, want %v", got, want)
	}
}

// pushMain pushes a commit to main.
func (g *gitEnv) pushMain() {
	g.t.Helper()
	c := g.src.commit(g.src.tree("100644 blob " + g.src.blob("one") + "\tf"))
	g.src.push("refs/heads/main", c)
}

// fakeGit puts a git on PATH that runs the shell case arms on its subcommand,
// and the real git for any other.
func fakeGit(t *testing.T, arms string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\ninit|hash-object|mktree|commit-tree|pack-objects) exec " + git + " \"$@\" ;;\n" + arms + "\nesac\nexec " + git + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestVerifyGitFails checks that a git command that fails is never taken for
// damage.
func TestVerifyGitFails(t *testing.T) {
	present := "$(" + "awk '/main/ {print $1}' \"$GIT_DIR/packed-refs\")"
	for name, tc := range map[string]struct{ arms, want string }{
		"index-pack exits":        {"index-pack) echo oops >&2; exit 1 ;;", "git index-pack: exit status 1: oops"},
		"index-pack killed":       {"index-pack) kill -9 $$ ;;", "signal: killed"},
		"rev-list exits":          {"rev-list) echo \"?" + strings.Repeat("1", 40) + "\"; echo oops >&2; exit 128 ;;", "exit status 128: oops"},
		"rev-list warns":          {"rev-list) echo \"?" + strings.Repeat("1", 40) + "\"; echo 'warning: odd' >&2; exit 0 ;;", "git rev-list: warning: odd"},
		"rev-list prints present": {"rev-list) echo \"?" + present + "\"; exit 0 ;;", "which a pack holds"},
		"rev-list prints junk":    {"rev-list) echo '?junk'; exit 0 ;;", "unexpected output"},
		"fsck exits":              {"fsck) echo 'warning: many'; printf 'bad\\033[2J object'; exit 4 ;;", "exit status 4: bad [2J object"},
		"fsck killed":             {"fsck) kill -9 $$ ;;", "signal: killed"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeGit(t, tc.arms)
			g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
			g.pushMain()
			rep := g.verify()
			g.failed(rep, tc.want)
			if strings.ContainsAny(deref(rep.GitError), "\x1b\n") || strings.Contains(deref(rep.GitError), "many") {
				t.Errorf("git_error %q", deref(rep.GitError))
			}
		})
	}
	t.Run("can't start", func(t *testing.T) {
		g := newGitEnv(t, func(c *storageapi.Config) { c.Git.Exe = "/nonexistent" })
		g.pushMain()
		g.failed(g.verify(), "no such file")
	})
	t.Run("long output", func(t *testing.T) {
		fakeGit(t, "fsck) head -c 100000 /dev/zero | tr '\\0' x; exit 1 ;;")
		g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
		g.pushMain()
		if n := len(deref(g.verify().GitError)); n < 4000 || n > 4200 {
			t.Errorf("git_error has %d bytes, want about 4 KiB", n)
		}
	})
}

// TestVerifyGitNoSpace checks that a volume that takes no files fails the git
// check, and that the packs' hashes are still checked.
func TestVerifyGitNoSpace(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := newGitEnv(t, func(c *storageapi.Config) { c.RunDir = file })
	g.pushMain()
	rep := g.verify()
	g.failed(rep, "not a directory")
	if rep.Bytes == 0 {
		t.Error("verify read no pack")
	}
}

// TestVerifyGitOneAtATime checks that a second git check is refused, that
// verify without git still runs, and that a canceled check cleans up.
func TestVerifyGitOneAtATime(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	fakeGit(t, "fsck) : > "+started+"; sleep 60 ;;")
	g := newGitEnv(t, func(c *storageapi.Config) { c.Git = gitexectest.PassThrough(t) })
	g.pushMain()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.srv.URL+gitVerify, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer admin")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
		}
	}()
	wait(t, "git fsck", func() bool { _, err := os.Stat(started); return err == nil })

	res := g.do("POST", gitVerify, "admin", "")
	if res.status != http.StatusTooManyRequests || res.header.Get("Retry-After") != "10" {
		t.Errorf("a second check: %d, Retry-After %q", res.status, res.header.Get("Retry-After"))
	}
	if res := g.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", ""); res.status != http.StatusOK {
		t.Errorf("verify without git: %d", res.status)
	}
	cancel()
	<-done
	wait(t, "the cleanup", func() bool { left, err := os.ReadDir(g.run); return err == nil && len(left) == 0 })
	wait(t, "the next check", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		res, err := http.DefaultClient.Do(req.Clone(ctx))
		if err != nil {
			return true // It ran until the timeout.
		}
		_ = res.Body.Close()
		return res.StatusCode != http.StatusTooManyRequests
	})
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't happen in 10 seconds", what)
		}
	}
}
