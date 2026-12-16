//go:build e2e

package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// smallDisk returns an empty directory on the small filesystem that
// MARGIT_TEST_SMALL_DISK names. CI mounts one. CONTRIBUTING.md says how to
// make one locally.
func smallDisk(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("MARGIT_TEST_SMALL_DISK")
	if dir == "" {
		t.Skip("MARGIT_TEST_SMALL_DISK names no small filesystem")
	}
	if n := diskFree(t, dir); n < 32<<20 || n > 128<<20 {
		t.Fatalf("%s has %d bytes free, want 32 to 128 MiB", dir, n)
	}
	sub, err := os.MkdirTemp(dir, "c") //nolint:usetesting // It must be on that filesystem.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sub) })
	return sub
}

func diskFree(t *testing.T, dir string) int64 {
	t.Helper()
	var s syscall.Statfs_t
	if err := syscall.Statfs(dir, &s); err != nil {
		t.Fatal(err)
	}
	return int64(s.Bavail) * int64(s.Bsize) //nolint:gosec,unconvert,nolintlint // The types differ per OS.
}

// commitRandom adds n MiB of random bytes, which git can't compress.
func commitRandom(t *testing.T, dir, name string, n int64) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.Reader, n<<20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", name}, {"commit", "-q", "-m", name}} {
		if out, err := git(t, dir, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// diskEnv is a bucket with three repositories in acme: small, other, which
// holds 20 MiB, and big, which is larger than the small disk.
type diskEnv struct {
	t     *testing.T
	disk  string
	addr  string
	admin string
	token string
	work  string // a clone of small
}

func newDiskEnv(t *testing.T, flags ...string) *diskEnv {
	t.Helper()
	e := &diskEnv{t: t, disk: smallDisk(t), work: t.TempDir()}
	isolate(t)
	bucket, store := newBucket(t)

	// Compaction would use the same disk.
	holdMaintenance(t, store)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok.String())

	// Another pod, with room, fills the repositories in pushes of 16 MiB, so
	// a download runs out of space after some packs are in place.
	e.addr, _, _ = startPod(t, bucket, s3Endpoint(), "-cache-dir="+shortDir(t))
	for _, r := range []struct {
		name, dir string
		mib       []int64
	}{
		{"small", e.work, []int64{2}},
		{"other", t.TempDir(), []int64{20}},
		{"big", t.TempDir(), []int64{16, 16, 16, 16, 16, 16, 16, 16, 16}},
	} {
		if _, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", r.name, nil); err != nil {
			t.Fatal(err)
		}
		e.must(r.dir, "init", "-q", "-b", "main")
		for i, n := range r.mib {
			commitRandom(t, r.dir, fmt.Sprintf("f%d", i), n)
			e.must(r.dir, "push", "-q", e.url(r.name), "main")
		}
	}

	e.admin = freeAddr(t)
	e.addr, _, _ = startPod(t, bucket, s3Endpoint(), append([]string{"-cache-dir=" + e.disk, "-admin-listen=" + e.admin}, flags...)...)
	return e
}

func (e *diskEnv) url(repo string) string {
	return "http://ci:" + e.token + "@" + e.addr + "/acme/" + repo + ".git"
}

func (e *diskEnv) must(dir string, args ...string) string {
	e.t.Helper()
	out, err := git(e.t, dir, args...)
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// clone clones repo and checks every object in the clone.
func (e *diskEnv) clone(repo string) (head string, err error) {
	e.t.Helper()
	dir := filepath.Join(e.t.TempDir(), "clone")
	if out, err := git(e.t, e.t.TempDir(), "clone", "-q", e.url(repo), dir); err != nil {
		return "", fmt.Errorf("clone %s: %w\n%s", repo, err, out)
	}
	e.must(dir, "fsck", "--full", "--strict")
	return e.must(dir, "rev-parse", "HEAD"), nil
}

// serves fails the test unless small clones whole at want and the pod is ready.
func (e *diskEnv) serves(want string) {
	e.t.Helper()
	if got, err := e.clone("small"); err != nil || got != want {
		e.t.Fatalf("small is at %q, want %q: %v", got, want, err)
	}
	adminGet(e.t, e.admin, "/readyz")
}

// fill leaves at most n MiB free until the returned function runs.
func (e *diskEnv) fill(n int64) (empty func()) {
	e.t.Helper()
	name := filepath.Join(e.disk, "ballast")
	f, err := os.Create(name)
	if err != nil {
		e.t.Fatal(err)
	}
	if n > 0 {
		_, err = io.CopyN(f, rand.Reader, diskFree(e.t, e.disk)-n<<20)
	} else if _, err = io.Copy(f, rand.Reader); errors.Is(err, syscall.ENOSPC) {
		err = nil
	}
	if cerr := f.Close(); err != nil || cerr != nil {
		e.t.Fatal(err, cerr)
	}
	return func() {
		if err := os.Remove(name); err != nil {
			e.t.Fatal(err)
		}
	}
}

// A push that finds the disk full, at the spool or in git, fails and changes
// nothing. The pod keeps serving what it has, and takes the push once there is
// room.
func TestFullDiskPush(t *testing.T) {
	e := newDiskEnv(t)
	head := e.must(e.work, "rev-parse", "HEAD")
	e.serves(head)
	for i, free := range []int64{0, 6} {
		commitRandom(t, e.work, fmt.Sprintf("push%d", i), 4)
		empty := e.fill(free)
		if out, err := git(t, e.work, "push", e.url("small"), "main"); err == nil {
			t.Fatalf("a push of 4 MiB with %d MiB free succeeded: %s", free, out)
		} else {
			t.Logf("%d MiB free: %s", free, out)
		}
		e.serves(head)
		empty()
		e.must(e.work, "push", "-q", e.url("small"), "main")
		head = e.must(e.work, "rev-parse", "HEAD")
		e.serves(head)
	}
}

// A download that fills the disk fails, and the pod keeps serving what it has.
// The packs already downloaded stay, so without a budget nothing makes room
// for another repository. With one, the next download evicts them.
func TestFullDiskDownload(t *testing.T) {
	for _, tt := range []struct {
		name   string
		flags  []string
		evicts bool
	}{
		{"no budget", nil, false},
		// The 48 MiB that the failed download leaves fit in the budget, so
		// only the next download evicts them.
		{"budget", []string{fmt.Sprintf("-cache-max-bytes=%d", 52<<20)}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newDiskEnv(t, tt.flags...)
			head := e.must(e.work, "rev-parse", "HEAD")
			e.serves(head)
			if _, err := e.clone("big"); err == nil {
				t.Fatal("a repository larger than the disk was served")
			}
			e.serves(head)
			if _, err := e.clone("other"); (err == nil) != tt.evicts {
				t.Fatalf("clone of another repository: %v, want success %v", err, tt.evicts)
			}
			e.serves(head)
		})
	}
}
