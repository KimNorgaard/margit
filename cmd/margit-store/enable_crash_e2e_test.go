//go:build e2e

package main

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
)

func init() {
	// main gives the command its signal handling, and reads os.Args itself.
	crashCommands["review"] = func([]string) error {
		main()
		return nil
	}
}

// What review enable reports. Only the last one leaves the outcome open.
const (
	enableChangedNothing = "this run of review enable changed nothing in acme/widgets"
	enableUsable         = "with marker " + crashMarker + ", which this -review-markers-file has too, and the index is complete"
	enableUnknown        = "review may be enabled in acme/widgets, and another run of review enable settles it"
)

// beforeEnable returns the seed, which has no review state, as an operator has it
// before review enable. It has accounts, enough refs for an index of several leaves,
// and the marker in the file of every pod.
func (s *crashSeed) beforeEnable(t *testing.T) *crashSeed {
	t.Helper()
	r := *s
	bucket, store := s.store(t)
	holdMaintenance(t, store)
	addr, stop, done := startPod(t, bucket, s3Endpoint())
	s.pushRefs(t, addr)
	stop()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	r.load(t, store)
	r.markers = writeFile(t, "markers.json", `{"`+s.repoID+`": "`+crashMarker+`"}`)
	seeded, _, _ := r.withAccounts(t)
	return seeded
}

// enable starts review enable as the child, with rules in its proxy. It takes the
// flags that it shares with serve from the seed.
func (e *crashEnv) enable(rules ...faultproxy.Rule) {
	e.Helper()
	e.proxy = e.newProxy("review enable")
	for _, r := range rules {
		e.proxy.Add(r)
	}
	args := []string{
		"review", "enable", "-repo=acme/widgets", "-confirm-never-restored", "-review-markers-file=" + e.seed.markers,
		"-store=s3", "-bucket=" + e.bucket, "-s3-endpoint=" + e.proxy.URL(), "-s3-path-style",
		"-signing-key-dir=" + keyDir, "-trusted-key-ids=" + strings.Join(trustedIDs(e.T), ","),
	}
	for _, f := range e.seed.flags {
		name, value, _ := strings.Cut(f, "=")
		switch {
		case name == "-account-pin-file":
			args = append(args, "-pin-file="+value)
		case strings.HasPrefix(name, "-archive-"),
			slices.Contains([]string{"-oidc-issuer", "-oidc-client-id", "-oidc-cli-client-id", "-oidc-forge-client-id"}, name):
			args = append(args, f)
		}
	}
	e.child = e.spawn("", args...)
}

// checkExit waits for the child to end and checks that it succeeded, or failed with
// an error that has want if want isn't empty.
func (e *crashEnv) checkExit(want string) {
	e.Helper()
	<-e.child.done
	if want == "" {
		if e.child.err != nil {
			e.Fatalf("review enable: %v, want success", e.child.err)
		}
		return
	}
	stderr, err := os.ReadFile(e.child.log)
	if err != nil {
		e.Fatal(err)
	}

	// A panic exits with 2.
	var exit *exec.ExitError
	if !errors.As(e.child.err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(stderr), want) {
		e.Fatalf("review enable ended with %v, want exit status 1 and %q", e.child.err, want)
	}
}

// checkEnabled checks that one commit turned review on in the manifest before and
// changed nothing else, with an entry and an index of which no object is in keys.
// verify compares the index with the log.
func (e *crashEnv) checkEnabled(before *margitv1.Manifest, keys map[string]bool) {
	e.Helper()
	want := proto.CloneOf(before)
	want.SchemaVersion = max(want.GetSchemaVersion(), manifest.ReviewSchemaVersion)
	want.Review = &margitv1.ReviewState{Marker: crashMarker}
	e.checkOneCommit(want)

	m := e.manifest().Manifest
	ref := e.entryAt(m.GetSeq())
	_, entry, err := wal.Read(e.Context(), e.store, signing.NewVerifier(e.store, trustedIDs(e.T), nil), e.seed.repoID, ref)
	if err != nil {
		e.Fatal(err)
	}
	if entry.GetEnableReview().GetMarker() != crashMarker || entry.GetActor() != operator {
		e.Fatalf("the last entry is %v, want EnableReview with marker %s by the operator", entry, crashMarker)
	}
	fresh := func(key string) error {
		if keys[key] {
			return fmt.Errorf("the commit names %s, which was stored before the run", key)
		}
		return nil
	}
	tree := reviewindex.Tree{RepoID: e.seed.repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}
	if err := errors.Join(fresh(ref.GetKey()), reviewindex.Walk(e.Context(), e.store, tree, fresh)); err != nil {
		e.Fatal(err)
	}
	e.verify(e.seed.base)
}

// settleEnable checks the bucket that the first run left, whose child is gone, and
// runs the command again until review is enabled. before and keys are from before
// the first run. Then another run must change nothing, and pods must serve the
// repository and advance the index.
func (e *crashEnv) settleEnable(before manifest.Snapshot, keys map[string]bool, landed bool) {
	e.Helper()
	if !landed {
		if e.manifest().Version != before.Version {
			e.Fatal("the manifest changed without a commit")
		}
		e.clone(e.second, e.seed.base)
		keys = e.keys()
		e.enable()
		e.checkExit("")
	}
	e.checkEnabled(before.Manifest, keys)

	enabled, replay := e.manifest().Version, time.Now()
	e.enable()
	e.checkExit(enableUsable)
	e.checkNoWrites(replay)
	if e.manifest().Version != enabled {
		e.Fatal("a run on an enabled repository changed the manifest")
	}
	e.recover(e.seed.base)
}

// checkUploads checks what the first run had stored when p stopped it. The entry
// follows every node, so without an entry the upload of the nodes can be partial.
func (e *crashEnv) checkUploads(p reviewCrash, before *margitv1.Manifest) {
	e.Helper()
	entries := 0
	for k := range e.keys() {
		if strings.HasPrefix(k, "repos/"+e.seed.repoID+"/wal/") {
			entries++
		}
	}
	want := 0
	if p.rule.Key == manifestCAS.Key || p.rule.Key == entryPut.Key && (p.applied || p.lost) {
		want = 1
	}
	if got := entries - len(before.GetEntries()); got != want {
		e.Fatalf("the run stored %d entries, want %d", got, want)
	}
	if p.rule.Key != nodePut.Key {
		e.checkFirstIndex(before)
	}
}

// checkFirstIndex checks that the nodes in the store are one whole index for the
// commit on before, and that each was stored before the run sent its entry. No
// manifest has to name the index, so its root is the only node above the leaves.
func (e *crashEnv) checkFirstIndex(before *margitv1.Manifest) {
	e.Helper()
	prefix := "repos/" + e.seed.repoID + "/review/"
	var root *margitv1.ObjectRef
	unnamed := map[string]bool{}
	for k := range e.keys() {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		unnamed[k] = true
		b := getObject(e.T, e.store, k)
		level, err := nodeLevel(b)
		if err != nil {
			e.Fatalf("%s: %v", k, err)
		}
		if level == 0 {
			continue
		}
		if root != nil {
			e.Fatalf("the run stored %s and %s above the leaves, want only a root", root.GetKey(), k)
		}
		sum := sha512.Sum384(b)
		root = &margitv1.ObjectRef{Key: k, Size: uint64(len(b)), Sha384: sum[:]}
	}
	tree := reviewindex.Tree{
		RepoID: e.seed.repoID, ManifestVersion: max(before.GetSchemaVersion(), manifest.ReviewSchemaVersion),
		Review: &margitv1.ReviewState{Marker: crashMarker, ThroughSeq: before.GetSeq() + 1, Root: root},
	}
	if err := reviewindex.Walk(e.Context(), e.store, tree, func(key string) error { delete(unnamed, key); return nil }); err != nil {
		e.Fatalf("the run sent an entry without a whole index: %v", err)
	}
	if len(unnamed) > 0 {
		e.Fatalf("the index of the run doesn't name %d of its nodes", len(unnamed))
	}

	// A late upload can still land before the walk, so the order needs the log. The
	// log can lack an entry upload that was held when the run died.
	log := e.proxy.Log()
	entry := slices.IndexFunc(log, func(r faultproxy.Request) bool {
		return r.Op == faultproxy.OpPut && strings.HasPrefix(r.Key, "repos/"+e.seed.repoID+"/wal/")
	})
	if entry < 0 {
		return
	}
	for _, r := range log {
		if r.Op == faultproxy.OpPut && strings.HasPrefix(r.Key, prefix) && r.End.After(log[entry].Start) {
			e.Fatalf("the run sent its entry before the upload of %s ended", r.Key)
		}
	}
}

// crashEnable kills review enable before and after the store applied an upload of
// each kind and the manifest CAS, or loses the store's reply to one. It also
// interrupts the command while it can't learn the outcome of its CAS. The operator
// then runs the same command again, which must enable review once. The repository has
// a ref policy, and one case without it covers the raise of the schema version.
func crashEnable(t *testing.T, seed *crashSeed) {
	t.Helper()
	plain := seed.beforeEnable(t)
	seed = plain.withPolicy(t)
	crash := func(seed *crashSeed, p reviewCrash, from, to uint32) {
		t.Run(seed.name("enable "+p.name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before, keys := e.manifest(), e.keys()
			if got := before.Manifest.GetSchemaVersion(); got != from {
				t.Fatalf("the manifest has version %d before review enable, want %d", got, from)
			}
			if p.lost {
				r := p.rule
				r.Times, r.Fault = 1, faultproxy.DropResponse()
				e.enable(r)
				want := enableChangedNothing
				if p.landed {
					want = ""
				}
				e.checkExit(want)
				e.checkLostReply(p.landed)
			} else {
				e.enable(e.hold(p.rule, p.applied))
				e.crashDuring(func() { <-e.child.done })
			}
			e.checkUploads(p, before.Manifest)
			e.settleEnable(before, keys, p.landed)
			if got := e.manifest().Manifest.GetSchemaVersion(); got != to {
				t.Fatalf("the manifest has version %d after review enable, want %d", got, to)
			}
		})
	}
	for _, p := range reviewCrashes() {
		crash(seed, p, manifest.RefPolicySchemaVersion, manifest.RefPolicySchemaVersion)
		if p.lost && p.landed {
			crash(plain, p, manifest.SchemaVersion, manifest.ReviewSchemaVersion)
		}
	}

	for name, landed := range map[string]bool{"landed": true, "not landed": false} {
		t.Run(seed.name("enable unknown outcome "+name), func(t *testing.T) {
			t.Parallel()
			e := newCrashEnv(t, seed, "")
			before, keys := e.manifest(), e.keys()
			cas := manifestCAS
			cas.Times, cas.Fault = 1, faultproxy.DropResponse()
			if !landed {
				cas.Fault = faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")
			}

			// The first manifest read after the entry upload is the read-back.
			after := entryPut
			after.Times, after.Fault = 1, faultproxy.DelayReply(0)
			after.Held = func() { e.proxy.Add(e.hold(manifestGet, true)) }
			e.enable(cas, after)
			select {
			case <-e.held:
			case <-e.child.done:
				t.Fatalf("review enable ended with %v before it read the manifest back", e.child.err)
			case <-time.After(time.Minute):
				t.Fatal("review enable didn't read the manifest back in a minute")
			}
			if err := syscall.Kill(e.child.pid, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			e.checkExit(enableUnknown)
			e.settleEnable(before, keys, landed)
		})
	}
}
