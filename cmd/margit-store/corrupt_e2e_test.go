//go:build e2e

package main

import (
	"bytes"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestCorruptBucket changes one byte of each kind of object in the bucket. A
// pod with an empty cache must refuse the repository, a pod with a filled
// cache must refuse a corrupt manifest and serve the right state otherwise,
// and both must serve the repository once the object is repaired.
func TestCorruptBucket(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t)
	for name, tc := range map[string]struct {
		// compacted folds every entry into a checkpoint first.
		compacted bool
		key       func(m *margitv1.Manifest) string
	}{
		"pack":  {key: func(m *margitv1.Manifest) string { return m.GetPacks()[0].GetData().GetKey() }},
		"index": {key: func(m *margitv1.Manifest) string { return m.GetPacks()[0].GetIndex().GetKey() }},
		"entry": {key: func(m *margitv1.Manifest) string { return m.GetEntries()[len(m.GetEntries())-1].GetKey() }},
		"checkpoint": {compacted: true, key: func(m *margitv1.Manifest) string {
			return m.GetCheckpoint().GetKey()
		}},
		"manifest": {key: func(*margitv1.Manifest) string { return manifest.Key(seed.repoID) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			if tc.compacted {
				e.command("crash-compact", shortDir(t), seed.repoID)
			}
			e.clone(e.second, seed.base)

			key := tc.key(e.manifest().Manifest)
			good := getObject(t, e.store, key)
			bad := bytes.Clone(good)
			at := len(bad) / 2
			if name == "manifest" {
				// Another valid object ID for main, so the manifest still decodes.
				if at = bytes.Index(bad, []byte(seed.base)); at < 0 {
					t.Fatal("the manifest doesn't hold main's object ID")
				}
				bad[at] = map[bool]byte{true: 'b', false: 'a'}[bad[at] == 'a']
			} else {
				bad[at] ^= 1
			}
			e.overwrite(key, bad)

			e.start()
			if out, err := git(t, t.TempDir(), "clone", "-q", seed.url(e.addr), "clone"); err == nil {
				t.Fatalf("a pod with an empty cache served the repository:\n%s", out)
			}

			// The other objects are only read while a cache is filled.
			if name != "manifest" {
				e.clone(e.second, seed.base)
			} else if out, err := git(t, t.TempDir(), "clone", "-q", seed.url(e.second), "clone"); err == nil {
				t.Fatalf("a pod with a filled cache served a corrupt manifest:\n%s", out)
			}

			e.overwrite(key, good)
			e.clone(e.addr, seed.base)
			e.clone(e.second, seed.base)
		})
	}
}

// overwrite replaces the object at key, as nothing in margit does.
func (e *crashEnv) overwrite(key string, b []byte) {
	e.Helper()
	o, err := e.store.Get(e.Context(), key, "")
	if err != nil {
		e.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.store.Put(e.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(o.Version)); err != nil {
		e.Fatal(err)
	}
}
