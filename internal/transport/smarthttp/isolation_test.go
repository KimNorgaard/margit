package smarthttp_test

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// refsOf returns the refs of repository id as "<name> <oid>" lines.
func (e *env) refsOf(id string) string {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, id)
	if err != nil {
		e.t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range snap.Manifest.GetRefs() {
		fmt.Fprintf(&b, "%s %s\n", r.GetName(), r.GetOid())
	}
	return b.String()
}

// pushRaw sends a receive-pack request that creates ref at oid with pack, and
// returns git's report.
func (e *env) pushRaw(repo, ref, oid string, pack []byte) string {
	e.t.Helper()
	line := strings.Repeat("0", 40) + " " + oid + " " + ref + "\x00report-status"
	body := fmt.Appendf(nil, "%04x%s0000%s", len(line)+4, line, pack)
	resp, out := e.do(http.MethodPost, "/acme/"+repo+"/git-receive-pack",
		http.Header{"Content-Type": {"application/x-git-receive-pack-request"}}, bytes.NewReader(body))
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("push to %s: status %d: %s", repo, resp.StatusCode, out)
	}
	return string(out)
}

// emptyPack is a pack without objects.
func emptyPack() []byte {
	p := []byte("PACK\x00\x00\x00\x02\x00\x00\x00\x00")
	sum := sha1.Sum(p)
	return append(p, sum[:]...)
}

// A repository must not give access to objects that only another repository
// on the same pod holds, whatever object ID a client names. Each request also
// runs against the repository that has the objects, where it succeeds, so a
// refusal isn't a malformed request.
func TestRepositoriesShareNoObjects(t *testing.T) {
	e := newEnv(t, allow)
	otherID, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "other", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Random hex doesn't compress away, so git sends a small change to it as
	// a delta.
	r := rand.New(rand.NewPCG(1, 2))
	secret := make([]byte, 0, 4096)
	for len(secret) < 4096 {
		secret = fmt.Appendf(secret, "%016x\n", r.Uint64())
	}
	w := work(t, e.url+"/acme/widgets")
	git(t, w, "checkout", "-q", "-b", "main")
	victim := commitFile(t, w, "f", secret)
	git(t, w, "push", "-q", "origin", "main")

	o := work(t, e.url+"/acme/other")
	git(t, o, "checkout", "-q", "-b", "main")
	commitFile(t, o, "g", []byte("g"))
	git(t, o, "push", "-q", "origin", "main")
	before := e.refsOf(otherID)

	// Both repositories are in the pod's cache from here on.
	for _, repo := range []string{"widgets", "other"} {
		work(t, e.url+"/acme/"+repo)
	}

	t.Run("fetch by object ID", func(t *testing.T) {
		for repo, want := range map[string]bool{"widgets": true, "other": false} {
			dst := t.TempDir()
			git(t, dst, "init", "-q")
			for _, oid := range []string{victim, git(t, w, "rev-parse", "main:f")} {
				out, err := gitErr(t, dst, "fetch", "-q", e.url+"/acme/"+repo, oid)
				if (err == nil) != want {
					t.Errorf("fetch %s from %s: %v, want success %v\n%s", oid, repo, err, want, out)
				}
			}
		}
	})

	t.Run("ref at an object ID", func(t *testing.T) {
		if out := e.pushRaw("widgets", "refs/heads/copy", victim, emptyPack()); !strings.Contains(out, "ok refs/heads/copy") {
			t.Errorf("control push was refused: %q", out)
		}
		if out := e.pushRaw("other", "refs/heads/copy", victim, emptyPack()); !strings.Contains(out, "ng refs/heads/copy") {
			t.Errorf("push of a ref at another repository's commit: %q, want ng", out)
		}
	})

	// A delta against the secret file would let the pusher read it back.
	t.Run("thin pack", func(t *testing.T) {
		git(t, w, "checkout", "-q", "--orphan", "thin")
		thin := commitFile(t, w, "f", append(bytes.Clone(secret), "x\n"...))

		// --shallow makes git use a file of the unrelated victim as a base.
		cmd := exec.CommandContext(t.Context(), "git", "pack-objects", "-q", "--revs", "--thin", "--shallow", "--stdout")
		cmd.Dir, cmd.Stdin = w, strings.NewReader(thin+"\n^"+victim+"\n")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		pack, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if len(pack) > 1024 {
			t.Fatalf("the pack has %d bytes, so it isn't thin", len(pack))
		}
		if out := e.pushRaw("widgets", "refs/heads/thin", thin, pack); !strings.Contains(out, "ok refs/heads/thin") {
			t.Errorf("control push was refused: %q", out)
		}
		if out := e.pushRaw("other", "refs/heads/thin", thin, pack); !strings.Contains(out, "ng refs/heads/thin unpacker error") {
			t.Errorf("push of a delta against another repository's file: %q, want an unpacker error", out)
		}
	})

	if got := e.refsOf(otherID); got != before {
		t.Errorf("other's refs changed to\n%s\nfrom\n%s", got, before)
	}
}
