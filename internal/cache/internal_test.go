package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const testID = "01JF8ZQ3V5X6Y7Z8A9B0C1D2E3"

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Between its reconcile and its shared lock, Read holds only the pin.
func TestEvictSkipsPinWithoutLock(t *testing.T) {
	c := New(t.TempDir(), nil, nil, Options{MaxBytes: 1})
	r, err := c.acquire(testID)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(c.gitDir(testID), "HEAD")
	write(t, file, "text")
	c.measure(testID, r)
	c.evict()
	if !exists(file) {
		t.Fatal("evicted a pinned repository")
	}
	c.release(r)
	if exists(file) {
		t.Error("kept a repository over the budget without a pin")
	}
}

// drop deletes only the file that was checked. Another request may have
// evicted or downloaded it again since.
func TestDropKeepsOtherFile(t *testing.T) {
	const name = "pack-x"
	for label, c := range map[string]struct {
		cached, opened, replaced, gone bool
		want                           bool
	}{
		"checked file":           {cached: true, opened: true, want: true},
		"replaced":               {cached: true, opened: true, replaced: true},
		"evicted":                {opened: true, gone: true},
		"opens now":              {cached: true},
		"missing":                {cached: true, gone: true, want: true},
		"missing and not cached": {gone: true},
	} {
		t.Run(label, func(t *testing.T) {
			ca := New(t.TempDir(), nil, nil, Options{})
			r := &repo{rwLock: newRWLock(), packs: map[string]*margitv1.Pack{name: {}}}
			if c.cached {
				r.snap = &manifest.Snapshot{}
			}
			path := filepath.Join(ca.gitDir(testID), "objects", "pack", name+packExt)
			write(t, path, "old")
			var f *os.File
			if c.opened {
				var err error
				if f, err = os.Open(path); err != nil {
					t.Fatal(err)
				}
				defer f.Close() //nolint:errcheck // Read only.
			}
			if c.replaced || c.gone {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if c.replaced {
				write(t, path, "new")
			}
			if got, err := ca.drop(testID, r, name, path, f); got != c.want || err != nil {
				t.Errorf("drop = %v, %v, want %v", got, err, c.want)
			}
			if exists(path) != (!c.want && !c.gone) {
				t.Errorf("file exists %v after drop = %v", exists(path), c.want)
			}
			if c.want && r.snap != nil {
				t.Error("drop kept the snapshot")
			}
		})
	}
}

// A read error is returned as itself and not taken for the end of the file.
func TestCompareReadError(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // Read only.
	p := &pacer{ctx: context.WithoutCancel(t.Context()), buf: make([]byte, checkChunk)}
	if err := p.compare(f, dir, &margitv1.ObjectRef{}); err == nil || errors.Is(err, ErrCorrupt) {
		t.Errorf("compare of an unreadable file = %v, want the read error", err)
	}
}
