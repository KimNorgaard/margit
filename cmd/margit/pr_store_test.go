package main

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

func commentToSave() savedPRWrite {
	return savedPRWrite{
		StorageOrigin: "https://git.example", ForgeOrigin: "https://forge.example",
		AccountID: aliceAccount, RepositoryID: statusRepo, Org: "acme", Repo: "app",
		Comment: client.CommentRequest{
			PullRequestID: approvePull, VersionID: approveVersion, ParentID: "01JF0000000000000000000004",
			Body: "Why <this>?\n", Intent: strings.Repeat("a", 64), IdempotencyKey: storedOperation,
		},
		State: prWriteState{Kind: prPending},
	}
}

func TestPRWriteStore(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	want := commentToSave()
	p, err := s.savePRWrite(want)
	if err != nil {
		t.Fatal(err)
	}
	busy := func() {
		t.Helper()
		if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("concurrent retry: %v, want directory locked before lookup", err)
		}
		other := commentToSave()
		other.Comment.IdempotencyKey = approvePull
		if _, err := s.savePRWrite(other); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("another key: %v, want directory locked", err)
		}
	}
	busy()
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.savePRWrite(want); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("key collision: %v", err)
	}
	load := func() *prWriteFile {
		t.Helper()
		got, f, err := s.loadPRWrite(storedOperation)
		if err != nil || got != want {
			t.Fatalf("saved write did not round trip: %v", err)
		}
		return f
	}
	p = load()
	if err := p.sync(); err != nil {
		t.Fatal(err)
	}
	fresh := strings.Repeat("b", 64)
	if p.transition(prWriteState{Kind: prStale}, fresh) == nil {
		t.Fatal("replaced a pending intent")
	}
	for _, state := range []prWriteState{{Kind: prStale}, {Kind: prPending}, {Kind: prStopped, Reason: prKeyReused, Unknown: true}} {
		want.State = state
		if state.Kind == prPending {
			want.Comment.Intent = fresh
		}
		if err := p.transition(state, want.Comment.Intent); err != nil {
			t.Fatal(err)
		}
		busy()
		if err := p.close(); err != nil {
			t.Fatal(err)
		}
		p = load()
	}
	if p.transition(prWriteState{Kind: prPending}, fresh) == nil {
		t.Fatal("resumed stopped request")
	}
	if err := p.remove(); err != nil {
		t.Fatal(err)
	}
	busy()
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after cleanup: %v", err)
	}
}

func TestPRWriteOwner(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Simulate different ownership without requiring privileges.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing ownership information")
	}
	stat.Uid++
	if prOwned(info) {
		t.Error("accepted a different owner")
	}
}

func TestPRWriteUnsafe(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	for _, key := range []string{"", "../" + storedOperation, "8" + storedOperation[1:], strings.ToLower(storedOperation)} {
		a := commentToSave()
		a.Comment.IdempotencyKey = key
		if _, err := s.savePRWrite(a); !errors.Is(err, errPRRecord) {
			t.Errorf("save invalid key: %v", err)
		}
		if _, _, err := s.loadPRWrite(key); !errors.Is(err, errPRRecord) {
			t.Errorf("load invalid key: %v", err)
		}
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("invalid key touched the store")
	}
	for name, replace := range map[string]func(string) error{
		"file": func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.WriteFile(path, nil, 0o600)
		},
		"symlink": func(path string) error {
			if err := os.Rename(path, path+".moved"); err != nil {
				return err
			}
			return os.Symlink(path+".moved", path)
		},
		"directory": func(path string) error {
			dir := filepath.Dir(path)
			if err := os.Rename(dir, dir+".moved"); err != nil {
				return err
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
			return os.Link(filepath.Join(dir+".moved", filepath.Base(path)), path)
		},
		"parent mode":    func(path string) error { return os.Chmod(filepath.Dir(filepath.Dir(path)), 0o777) },
		"file mode":      func(path string) error { return os.Chmod(path, 0o640) },
		"directory mode": func(path string) error { return os.Chmod(filepath.Dir(path), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &store{dir: filepath.Join(t.TempDir(), "margit")}
			a := commentToSave()
			p, err := s.savePRWrite(a)
			if err != nil {
				t.Fatal(err)
			}
			if err := replace(p.path); err != nil {
				t.Fatal(err)
			}
			if p.check() == nil || p.sync() == nil || p.transition(prWriteState{Kind: prStale}, a.Comment.Intent) == nil || p.remove() == nil {
				t.Fatal("allowed sending, replacement or removal")
			}
			if err := p.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(p.path); err != nil {
				t.Fatal(err)
			}
			if name == "directory mode" {
				if _, err := s.savePRWrite(a); err == nil || !strings.Contains(err.Error(), "pr-writes") {
					t.Errorf("unsafe directory: %v, want the pr-writes directory named", err)
				}
			}
			if name != "directory" {
				if _, _, err := s.loadPRWrite(storedOperation); err == nil {
					t.Error("loaded unsafe or empty record")
				}
			}
		})
	}
}

func TestPRWriteDamaged(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	a := commentToSave()
	p, err := s.savePRWrite(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{`"format":1`, `"format":2`},
		{`"command":"comment"`, `"command":"open"`},
		{storedOperation, approveVersion},
		{aliceAccount, ""},
		{statusRepo, "bad"},
		{a.Comment.Intent, "bad"},
		{a.StorageOrigin, a.ForgeOrigin},
		{a.ForgeOrigin, "http://localhost"},
		{a.ForgeOrigin, "https://FORGE.example"},
		{`"org":"acme"`, `"org":"api"`},
		{`"repo":"app"`, `"repo":"../app"`},
		{`"body":"{`, `"body":" {`},
		{approveVersion, "bad"},
		{a.Comment.ParentID, "bad"},
		{`"kind":"pending"`, `"kind":"bad"`},
		{`"kind":"pending"`, `"kind":"pending","unknown":false`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"key_reused"`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"stale_intent","unknown":true`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"bad","unknown":false`},
		{"{", `{"token":"secret",`},
		{"{", `{"format":1,`},
		{"{", strings.Repeat(" ", maxPRWriteBytes) + "{"},
	} {
		damaged := strings.Replace(string(data), change[0], change[1], 1)
		if damaged == string(data) {
			t.Fatalf("missing field %q", change[0])
		}
		if err := os.WriteFile(p.path, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, errPRRecord) {
			t.Errorf("accepted damaged %q: %v", change[0], err)
		}
	}
}

func TestPRWriteSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	a := commentToSave()
	var calls []string
	fail := -1
	failed := errors.New("sync failed")
	syncFile := func(f *os.File) error {
		name := f.Name()
		if strings.HasPrefix(filepath.Base(name), ".pr-write-") {
			name = "file"
		}
		calls = append(calls, name)
		if len(calls) == fail {
			return failed
		}
		return f.Sync()
	}
	fail = 1
	if _, err := s.writePR(a, syncFile); !errors.Is(err, failed) {
		t.Fatalf("save: %v", err)
	}
	if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("published unsynced file")
	}
	calls = nil
	fail = -1
	p, err := s.writePR(a, syncFile)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"file", filepath.Dir(p.path), s.dir, filepath.Dir(s.dir)}) {
		t.Fatalf("sync order: %v", calls)
	}
	for _, fail = range []int{1, 2} {
		calls = nil
		if err := p.transition(prWriteState{Kind: prStale}, a.Comment.Intent); !errors.Is(err, failed) {
			t.Fatalf("transition: %v", err)
		}
		if err := p.close(); err != nil {
			t.Fatal(err)
		}
		// Directory sync can fail after the replacement is visible.
		if fail == 2 {
			a.State.Kind = prStale
		}
		var got savedPRWrite
		got, p, err = s.loadPRWrite(storedOperation)
		if err != nil || got != a {
			t.Fatalf("after failure at %d: %v", fail, err)
		}
		p.syncFile = syncFile
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
}

// Exit with the directory locked, either side of the link or rename.
func TestPRWriteCrash(t *testing.T) {
	a := commentToSave()
	fresh := strings.Repeat("b", 64)
	if step := os.Getenv("MARGIT_TEST_PR_CRASH"); step != "" {
		s := &store{dir: filepath.Join(os.Getenv("MARGIT_TEST_PR_DIR"), "margit")}
		crash := func(f *os.File) error {
			if strings.HasPrefix(filepath.Base(f.Name()), ".pr-write-") {
				if err := f.Sync(); err != nil {
					return err
				}
				if strings.HasSuffix(step, "after") {
					return nil
				}
			} else if filepath.Base(f.Name()) != "pr-writes" {
				return f.Sync()
			}
			os.Exit(42) //nolint:forbidigo,revive // Simulate process death without cleanup.
			return nil
		}
		if strings.HasPrefix(step, "publish") {
			_, err := s.writePR(a, crash)
			t.Fatalf("no publication crash: %v", err)
		}
		_, p, err := s.loadPRWrite(storedOperation)
		if err != nil {
			t.Fatal(err)
		}
		p.syncFile = crash
		t.Fatalf("no transition crash: %v", p.transition(prWriteState{Kind: prPending}, fresh))
	}

	root := t.TempDir()
	s := &store{dir: filepath.Join(root, "margit")}
	for _, step := range []string{"publish-before", "publish-after", "replace-before", "replace-after"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPRWriteCrash$")
		cmd.Env = append(os.Environ(), "MARGIT_TEST_PR_CRASH="+step, "MARGIT_TEST_PR_DIR="+root)
		if out, err := cmd.CombinedOutput(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 42 {
			t.Fatalf("%s: %v %s", step, err, out)
		}
		got, p, err := s.loadPRWrite(storedOperation)
		if step == "publish-before" {
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("early publication: %v", err)
			}
			continue
		}
		if step == "replace-after" {
			a.Comment.Intent, a.State.Kind = fresh, prPending
		}
		if err != nil || got != a {
			t.Fatalf("%s: recovered wrong request or intent: %v", step, err)
		}
		if step == "publish-after" {
			a.State.Kind = prStale
			if err := p.transition(a.State, a.Comment.Intent); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.close(); err != nil {
			t.Fatal(err)
		}
	}
}

func FuzzPRWriteRecord(f *testing.F) {
	a := commentToSave()
	for _, state := range []prWriteState{{Kind: prPending}, {Kind: prStale}, {Kind: prStopped, Reason: prStaleIntent}} {
		a.State = state
		record, err := a.record()
		if err != nil {
			f.Fatal(err)
		}
		data, err := json.Marshal(record)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Add([]byte(`{"state":{"kind":"stopped"}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodePRWrite(data, storedOperation)
		if err != nil {
			return
		}
		if got.Comment.IdempotencyKey != storedOperation || got.ForgeOrigin == got.StorageOrigin {
			t.Error("accepted a different key or equal origins")
		}
		if _, err := client.CheckComment(got.Org, got.Repo, got.Comment); err != nil {
			t.Error("accepted an invalid comment")
		}
	})
}
