package push_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestCommitSignatures(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("git needs ssh-keygen to sign commits")
	}
	e := newEnv(t)
	path := filepath.Join(t.TempDir(), "signer")
	if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "rsa", "-b", "2048", "-N", "", "-f", path).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	pub, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	key, err := sshsig.ParseKey(string(pub))
	if err != nil {
		t.Fatal(err)
	}
	base := e.commit()
	unsigned := e.commit()
	sign := func(msg string, parents ...string) string {
		args := make([]string, 0, 7+2*len(parents))
		args = append(args, "-c", "gpg.format=ssh", "-c", "user.signingkey="+path, "commit-tree", "-S", base+"^{tree}")
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return git(t, e.src, msg, args...)
	}
	left, right := sign("left", base), sign("right", base)
	merge := sign("merge", left, right)
	bad := sign("unsigned parent", unsigned)
	badSide := sign("unsigned side", left, unsigned)
	big := sign(strings.Repeat("x", 4<<20), base)
	const main, dev = "refs/heads/main", "refs/heads/dev"
	e.mustPush(line(zero, base, main)+line(zero, left, dev)+line(zero, merge, "refs/heads/source")+
		line(zero, unsigned, "refs/heads/other")+line(zero, base, "refs/heads/second"), []string{merge, unsigned})

	e.inCache(func(dir string, snap manifest.Snapshot) {
		req := push.Request{Git: e.runner(), GitDir: dir, Snapshot: snap}
		got, err := push.CommitSignatures(e.ctx, req, []*margitv1.RefUpdate{update(base, merge, main), update(left, merge, dev)})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{main + left, main + right, main + merge, dev + right, dev + merge}
		for _, c := range got {
			i := slices.Index(want, c.Ref+c.OID)
			if i < 0 || c.Key != key || c.Format != "rsa-sha2-512" {
				t.Fatalf("unexpected signature %+v", c)
			}
			want = slices.Delete(want, i, i+1)
		}
		if len(want) != 0 {
			t.Errorf("missing signatures %v", want)
		}
		ctx, cancel := context.WithCancel(e.ctx)
		cancel()
		if got, err := push.CommitSignatures(ctx, req, []*margitv1.RefUpdate{update(base, merge, main)}); err == nil || got != nil {
			t.Errorf("canceled: %v, %v", got, err)
		}

		// The large commit fits once and is available only in quarantine.
		req.Quarantine = e.quarantine(dir, []string{big, bad, badSide, "^" + merge, "^" + unsigned})
		if got, err := push.CommitSignatures(e.ctx, req, []*margitv1.RefUpdate{update(base, big, main)}); err != nil || len(got) != 1 || got[0].OID != big {
			t.Fatalf("quarantine: %v, %v", got, err)
		}
		for name, moves := range map[string][]*margitv1.RefUpdate{
			"no branches":       nil,
			"creation":          {update("", merge, main)},
			"deletion":          {update(base, "", main)},
			"no movement":       {update(base, base, main)},
			"missing":           {update(base, strings.Repeat("1", 40), main)},
			"unsigned ancestor": {update(base, bad, main)},
			"unsigned side":     {update(left, merge, dev), update(base, badSide, main)},
			"over 8 MiB":        {update(base, big, main), update(base, big, "refs/heads/second")},
		} {
			if got, err := push.CommitSignatures(e.ctx, req, moves); !errors.Is(err, push.ErrRefused) || got != nil {
				t.Errorf("%s: %v, %v, want refusal without evidence", name, got, err)
			}
		}
	})
}

// At 1,000 pairs the final batch runs and finds unsigned commits. One more
// pair must stop the read before that batch, even when both branches reach it.
func TestCommitSignatureLimit(t *testing.T) {
	e := newEnv(t)
	h := e.chain("", days(1700000000, 502)...)
	const a, b = "refs/heads/a", "refs/heads/b"
	e.mustPush(line(zero, h[0], a)+line(zero, h[0], b)+line(zero, h[501], "refs/heads/source"), []string{h[501]})
	e.inCache(func(dir string, snap manifest.Snapshot) {
		for end, want := range map[int]int{500: 7, 501: 6} {
			calls := e.countGit()
			req := push.Request{Git: e.runner(), GitDir: dir, Snapshot: snap}
			got, err := push.CommitSignatures(e.ctx, req, []*margitv1.RefUpdate{update(h[0], h[500], a), update(h[0], h[end], b)})
			if n := calls(); !errors.Is(err, push.ErrRefused) || got != nil || n != want {
				t.Errorf("%d pairs: %v after %d git commands, want refusal after %d", 500+end, err, n, want)
			}
		}
	})
}
