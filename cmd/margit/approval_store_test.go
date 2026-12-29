package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const storedOperation = "01JF000000000000000000000Z"

func approvalToSave() savedApproval {
	return savedApproval{
		Origin: "https://git.example", Org: "acme", Repo: "app", Subject: approveSubject,
		Approval: client.Approval{
			PullRequestID: approvePull, VersionID: approveVersion, ReviewerAccountID: aliceAccount,
			Request: storageapiv1.ApproveRequest{
				OperationId: storedOperation, RepositoryId: statusRepo, Marker: statusMarker,
				SourceRefRaw: []byte(approveSource), TargetRefRaw: []byte(approveTarget),
				SourceOid: statusOID, TargetOid: approveTip, MergeBase: approveBase, LatestWithdrawalSeq: new(uint64),
			},
		},
	}
}

func TestApprovalStore(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	want := approvalToSave()
	p, err := s.saveApproval(want)
	if err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{p.path: 0o600, filepath.Dir(p.path): os.ModeDir | 0o700} {
		if fi, err := os.Lstat(path); err != nil || fi.Mode().Type() != mode.Type() || fi.Mode().Perm() != mode.Perm() {
			t.Fatalf("%s: %v, %v, want %v", path, fi, err, mode)
		}
	}
	busy := func() {
		t.Helper()
		if _, other, err := s.loadApproval(storedOperation); other != nil || !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("concurrent retry: %v, want lock held", err)
		}
	}
	busy()
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	other := want
	other.Subject = "other"
	if dup, err := s.saveApproval(other); dup != nil || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("replacement: %v, want file exists", err)
	}
	got, retry, err := s.loadApproval(storedOperation)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("retry: %+v, %v, want %+v", got, err, want)
	}
	if err := retry.sync(); err != nil {
		t.Fatal(err)
	}
	busy()

	// A second retry opens the file before this one settles and removes it.
	waiter, err := os.OpenFile(p.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = waiter.Close() }()
	if err := retry.remove(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(waiter.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("lock lost before close: %v", err)
	}
	if err := retry.close(); err != nil {
		t.Fatal(err)
	}
	if err := (&approvalFile{file: waiter, path: p.path}).lock(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("removed before locking: %v, want file missing", err)
	}
	if files, err := os.ReadDir(filepath.Dir(p.path)); err != nil || len(files) != 0 {
		t.Errorf("after cleanup: %v, %v", files, err)
	}
}

// On Linux, mkdir under a setgid directory inherits the setgid bit.
// Test the mode directly because some filesystems clear it on chmod.
func TestApprovalStoreSetgid(t *testing.T) {
	const inherited = os.ModeDir | os.ModeSetgid | 0o700
	if !privateApprovalDir(inherited) || privateApprovalDir(inherited|0o010) || privateApprovalDir(os.ModeSymlink|0o700) {
		t.Error("want only a private directory, including one with inherited setgid")
	}
}

func TestApprovalStoreReplaced(t *testing.T) {
	for name, replace := range map[string]func(string) error{
		"another file": func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.WriteFile(path, nil, 0o600)
		},
		"symlink to locked file": func(path string) error {
			if err := os.Rename(path, path+".moved"); err != nil {
				return err
			}
			return os.Symlink(path+".moved", path)
		},
		"unsafe parent":    func(path string) error { return os.Chmod(filepath.Dir(filepath.Dir(path)), 0o777) },
		"unsafe file":      func(path string) error { return os.Chmod(path, 0o640) },
		"unsafe directory": func(path string) error { return os.Chmod(filepath.Dir(path), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &store{dir: filepath.Join(t.TempDir(), "margit")}
			p, err := s.saveApproval(approvalToSave())
			if err != nil {
				t.Fatal(err)
			}
			if err := replace(p.path); err != nil {
				t.Fatal(err)
			}
			if p.sync() == nil || p.remove() == nil {
				t.Fatal("allowed sending or cleanup")
			}
			if err := p.close(); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.loadApproval(storedOperation); err == nil {
				t.Error("loaded unsafe or empty file")
			}
			if _, err := os.Lstat(p.path); err != nil {
				t.Fatalf("removed the replacement: %v", err)
			}
		})
	}
}

func TestApprovalStoreUnsafe(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	for _, id := range []string{"", "../" + storedOperation, "8" + storedOperation[1:], strings.ToLower(storedOperation)} {
		a := approvalToSave()
		a.Approval.Request.OperationId = id
		if _, err := s.saveApproval(a); err == nil {
			t.Errorf("saved %q", id)
		}
		if _, _, err := s.loadApproval(id); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("loaded %q: %v, want rejection before open", id, err)
		}
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid ID touched the store: %v", err)
	}
	if err := os.Mkdir(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.dir, "approvals")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.saveApproval(approvalToSave()); err == nil {
		t.Fatal("published in a symlinked directory")
	}
}

func TestApprovalStoreDamaged(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	p, err := s.saveApproval(approvalToSave())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	good := string(b)
	for name, body := range map[string]string{
		"truncated":       good[:len(good)-1],
		"trailing":        good + "{}",
		"unknown":         strings.Replace(good, `"operation_id":`, `"mgt_private":true,"operation_id":`, 1),
		"duplicate":       strings.Replace(good, `"subject":`, `"subject":"mgt_private","subject":`, 1),
		"other operation": strings.Replace(good, storedOperation, activeEvent, 1),
		"over limit":      good + strings.Repeat(" ", maxApprovalBytes),
	} {
		if err := os.WriteFile(p.path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, f, err := s.loadApproval(storedOperation); err == nil || f != nil || strings.Contains(err.Error(), "mgt_private") || errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("%s: %v, want invalid approval", name, err)
		}
		if got, err := os.ReadFile(p.path); err != nil || !bytes.Equal(got, []byte(body)) {
			t.Fatalf("%s: changed saved request, %v", name, err)
		}
	}
}

// A failed file sync leaves nothing to retry. Once published, even a failed
// directory sync leaves the request intact and unlocked.
func TestApprovalStoreSync(t *testing.T) {
	for fail := range 6 {
		root := t.TempDir()
		t.Setenv("HOME", root)
		config := filepath.Join(root, "config")
		s := &store{dir: filepath.Join(config, "margit")}
		dir := filepath.Join(s.dir, "approvals")
		path := filepath.Join(dir, storedOperation+".json")
		want := []string{config, root, "file", dir, s.dir, config}
		var synced []string
		boom := errors.New("sync failed")
		p, err := s.writeApproval(approvalToSave(), func(f *os.File) error {
			switch len(synced) {
			case 0, 1:
				synced = append(synced, f.Name())
			case 2:
				if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("published before sync: %v", err)
				}
				if fi, err := f.Stat(); err != nil || fi.Mode() != 0o600 || fi.Size() == 0 {
					t.Fatalf("temporary file at sync: %v, %v", fi, err)
				}
				synced = append(synced, "file")
			default:
				if _, _, err := s.loadApproval(storedOperation); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("missing or unlocked at directory sync: %v", err)
				}
				synced = append(synced, f.Name())
			}
			if len(synced) == fail+1 {
				return boom
			}
			return f.Sync()
		})
		if p != nil || !errors.Is(err, boom) || !slices.Equal(synced, want[:fail+1]) {
			t.Fatalf("failure at %d: synced %v, %v", fail, synced, err)
		}
		files, err := os.ReadDir(dir)
		if (err != nil && !errors.Is(err, fs.ErrNotExist)) || (fail <= 2 && len(files) != 0) || (fail > 2 && len(files) != 1) {
			t.Fatalf("failure at %d: files %v, %v", fail, files, err)
		}
		if fail > 2 {
			got, retry, err := s.loadApproval(storedOperation)
			if err != nil || !reflect.DeepEqual(got, approvalToSave()) {
				t.Fatalf("retry after failed sync: %+v, %v", got, err)
			}
			if err := errors.Join(retry.sync(), retry.close()); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A previous process may have created every directory and stopped before
// syncing the home directory. Existing names alone don't prove durability.
func TestApprovalStoreInterruptedSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	s := &store{dir: filepath.Join(home, "nested", "config", "margit")}
	boom := errors.New("home sync failed")
	for attempt := range 2 {
		p, err := s.writeApproval(approvalToSave(), func(f *os.File) error {
			if f.Name() == home {
				return boom
			}
			return f.Sync()
		})
		if p != nil || !errors.Is(err, boom) {
			t.Fatalf("attempt %d: %v, want the home sync error", attempt+1, err)
		}
	}
}

// A config directory outside home is itself the trusted root.
func TestApprovalStoreExternalConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	s := &store{dir: filepath.Join(root, "config", "margit")}
	if p, err := s.saveApproval(approvalToSave()); p != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing config root: %v, want file not found", err)
	}
	if err := os.Mkdir(filepath.Dir(s.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := s.writeApproval(approvalToSave(), func(f *os.File) error {
		if f.Name() == root {
			t.Fatal("synced above config root")
		}
		return f.Sync()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
}
