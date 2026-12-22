//go:build e2e

package main

import (
	"encoding/json/v2"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// TestRecovery runs the procedures of docs/recovery.md, and shows that margit
// refuses what a wrong restore leaves.
func TestRecovery(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t)
	for name, drill := range map[string]func(t *testing.T, seed *crashSeed){
		"lost cache":          drillLostCache,
		"damaged claim":       drillDamagedClaim,
		"manifest restore":    drillManifestRestore,
		"manifest too old":    drillManifestTooOld,
		"backup out of order": drillBackupOutOfOrder,
		"backup":              drillBackup,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			drill(t, seed)
		})
	}
}

// restart kills the child and starts it again.
func (e *crashEnv) restart() {
	e.Helper()
	e.child.kill(e.T)
	e.start()
}

// refuses checks that a clone from addr fails.
func (e *crashEnv) refuses(addr string) {
	e.Helper()
	if out, err := git(e.T, e.TempDir(), "clone", "-q", e.seed.url(addr), "clone"); err == nil {
		e.Fatalf("%s served the repository:\n%s", addr, out)
	}
}

func (e *crashEnv) push(addr, commit string) {
	e.Helper()
	mustGit(e.T, e.seed.work, "push", "-q", e.seed.url(addr), commit+":refs/heads/main")
}

// problems returns the keys that margit admin verify reports.
func (e *crashEnv) problems(addr string) []string {
	e.Helper()
	req, err := http.NewRequestWithContext(e.Context(), http.MethodPost, "http://"+addr+"/-/api/v1/repos/acme/widgets/verify", nil)
	if err != nil {
		e.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+storeToken(e.T, e.bucket, "admin", "host:admin"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var r storageapiv1.VerifyReport
	if err := json.UnmarshalRead(res.Body, &r); err != nil || res.StatusCode != http.StatusOK {
		e.Fatalf("verify: status %d, %v", res.StatusCode, err)
	}
	keys := make([]string, 0, len(r.Problems))
	for _, p := range r.Problems {
		keys = append(keys, p.Key)
	}
	return keys
}

// backup copies the objects whose key keep accepts.
func (e *crashEnv) backup(into map[string][]byte, keep func(key string) bool) {
	e.Helper()
	for o, err := range e.store.List(e.Context(), "", "") {
		if err != nil {
			e.Fatal(err)
		}
		if keep(o.Key) {
			into[o.Key] = getObject(e.T, e.store, o.Key)
		}
	}
}

// pointer reports whether key is a name claim or a manifest, which a backup
// copies first.
func pointer(key string) bool {
	return strings.HasPrefix(key, "names/") || strings.HasSuffix(key, "/manifest")
}

// skipBackup reports whether key holds state that a restore leaves out.
func skipBackup(key string) bool {
	return strings.HasPrefix(key, "sessions/") || strings.HasPrefix(key, "events/") || strings.HasPrefix(key, "maintenance/") || strings.HasPrefix(key, "probe/")
}

// restored returns an environment on a new bucket that holds objects.
func restored(t *testing.T, seed *crashSeed, objects map[string][]byte) *crashEnv {
	t.Helper()
	s := *seed
	s.objects = maps.Clone(objects)
	// Older backups may contain sessions even when new backups omit them.
	maps.DeleteFunc(s.objects, func(key string, _ []byte) bool {
		return strings.HasPrefix(key, "sessions/")
	})
	e := newCrashEnv(t, &s, "")
	e.start()
	return e
}

// drillLostCache deletes the cache under a running pod.
func drillLostCache(t *testing.T, seed *crashSeed) {
	t.Helper()
	e := newCrashEnv(t, seed, "")
	e.startFilled()
	if err := os.RemoveAll(filepath.Join(e.cacheDir, seed.repoID+".git")); err != nil {
		t.Fatal(err)
	}
	e.refuses(e.addr)
	e.restart()
	e.clone(e.addr, seed.base)
	e.push(e.addr, seed.next)
	e.verify(seed.next)
}

// drillDamagedClaim points the name at another repository ID and repairs it.
func drillDamagedClaim(t *testing.T, seed *crashSeed) {
	t.Helper()
	e := newCrashEnv(t, seed, "")
	key := names.Key("acme", "widgets")
	good := getObject(t, e.store, key)
	c, err := names.Decode(good)
	if err != nil {
		t.Fatal(err)
	}
	c.RepoId = "0" + strings.Repeat("1", 25)
	bad, err := names.Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	e.overwrite(key, bad)
	e.start()
	e.refuses(e.addr)

	// The pod remembers the claim it read.
	e.overwrite(key, good)
	e.refuses(e.addr)
	e.restart()
	e.clone(e.addr, seed.base)
}

// drillManifestRestore puts an older manifest back.
func drillManifestRestore(t *testing.T, seed *crashSeed) {
	t.Helper()
	e := newCrashEnv(t, seed, "")
	old := getObject(t, e.store, manifest.Key(seed.repoID))
	e.startFilled()
	e.push(e.addr, seed.next)
	e.clone(e.second, seed.next)

	// The pack that the compaction replaces stays for the retention window.
	e.command("crash-compact", shortDir(t), seed.repoID)
	e.overwrite(manifest.Key(seed.repoID), old)
	e.refuses(e.addr)
	e.refuses(e.second)
	e.restart()
	e.clone(e.addr, seed.base)
	if p := e.problems(e.addr); len(p) > 0 {
		t.Fatalf("verify reports %v", p)
	}
	e.push(e.addr, seed.last)
	e.verify(seed.last)
	e.clone(e.addr, seed.last)
}

// drillManifestTooOld puts back a manifest whose packs GC has deleted.
func drillManifestTooOld(t *testing.T, seed *crashSeed) {
	t.Helper()
	e := newCrashEnv(t, seed, "")
	old := e.manifest().Manifest
	raw := getObject(t, e.store, manifest.Key(seed.repoID))
	e.command("crash-compact", shortDir(t), seed.repoID)
	e.command("crash-gc")
	e.overwrite(manifest.Key(seed.repoID), raw)
	e.start()
	e.refuses(e.addr)
	if p := e.problems(e.addr); len(p) < len(old.GetPacks()) {
		t.Fatalf("verify reports %v, want each of %d packs", p, len(old.GetPacks()))
	}
}

// drillBackupOutOfOrder copies the manifest after a push that the copy of the
// other objects missed.
func drillBackupOutOfOrder(t *testing.T, seed *crashSeed) {
	t.Helper()
	e := newCrashEnv(t, seed, "")
	objects := map[string][]byte{}
	e.backup(objects, func(key string) bool { return !pointer(key) && !skipBackup(key) })
	e.push(e.second, seed.next)
	e.backup(objects, pointer)

	r := restored(t, seed, objects)
	r.refuses(r.addr)
	if len(r.problems(r.addr)) == 0 {
		t.Fatal("verify reports no problem")
	}
}

// drillBackup copies the claims and manifests first, while pushes and a
// compaction go on, and restores the copy to a new bucket.
func drillBackup(t *testing.T, seed *crashSeed) {
	t.Helper()
	// A logout after this backup would leave the restored record live.
	const record = "sessions/01ARZ3NDEKTSV4RRFFQ69G5FAV/record"
	source := *seed
	source.objects = maps.Clone(seed.objects)
	source.objects[record] = []byte("session")
	e := newCrashEnv(t, &source, "")
	objects := map[string][]byte{}
	e.backup(objects, pointer)
	e.push(e.second, seed.next)
	e.command("crash-compact", shortDir(t), seed.repoID)
	rest := map[string][]byte{}
	e.backup(rest, func(key string) bool { return !pointer(key) && !skipBackup(key) })
	maps.Copy(objects, rest)
	if _, ok := objects[record]; ok {
		t.Fatal("backup retained a browser session")
	}

	objects[record] = source.objects[record]
	r := restored(t, seed, objects)
	for o, err := range r.store.List(t.Context(), "sessions/", "") {
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("restore retained %s", o.Key)
	}
	r.clone(r.addr, seed.base)
	if p := r.problems(r.addr); len(p) > 0 {
		t.Fatalf("verify reports %v", p)
	}
	r.push(r.addr, seed.last)
	r.verify(seed.last)
}
