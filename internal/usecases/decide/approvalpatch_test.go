package decide_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// file is a fast-import command that writes data to path, which is quoted if needed.
func file(path, data string) string {
	return fmt.Sprintf("M 100644 inline %s\ndata %d\n%s\n", path, len(data), data)
}

// commit makes a commit on parent with the fast-import commands of changes.
func (e *env) commit(parent string, changes ...string) string {
	e.t.Helper()
	in := fmt.Sprintf("commit refs/heads/chain\ncommitter t <t@example.com> 1700000000 +0000\ndata 0\nfrom %s\n%s", parent, strings.Join(changes, ""))
	git(e.t, e.src, in, "fast-import", "--quiet", "--force")
	return git(e.t, e.src, "", "rev-parse", "refs/heads/chain")
}

// propose registers the second pull request, from carol's commits up to source to
// target, as the version that the page is for.
func (b *browser) propose(mergeBase, target string, source ...string) {
	b.t.Helper()
	tip := source[len(source)-1]
	b.move(wal.Actor{}, nil, sideRef, b.base, target)
	b.move(carol, source, devRef, b.source, tip)
	_, err := b.w.RegisterPullRequest(b.t.Context(), alice, repoID, b.snapshot(), &margitv1.RegisterPullRequest{
		PullRequestId: pr2,
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: alice.AccountID, OpenerSubject: alice.Subject,
			SourceRef: []byte(devRef), TargetRef: []byte(sideRef), FirstVersionId: v2,
		},
		FirstVersion: &margitv1.ReviewVersion{
			AuthorAccountId: alice.AccountID, AuthorSubject: alice.Subject,
			SourceOid: tip, TargetOid: target, MergeBase: mergeBase,
		},
	}, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	b.version.PullRequestID, b.version.VersionID = pr2, v2
}

// The patch covers every proposed commit and nothing from the target branch. A file
// whose content it leaves out is named, also where the patch doesn't call it binary.
func TestApprovalPatch(t *testing.T) {
	b := newBrowser(t)
	blob := strings.Repeat("0123456789\n", 100) + "\x00"
	mergeBase := b.commit(b.base,
		file("text", "old\n"), file("changed.bin", "\x00old"), file("edited.bin", blob), file(`"a and b.bin"`, blob+"moved"),
		"M 160000 1111111111111111111111111111111111111111 sub\n", file(".gitmodules", "[submodule \"sub\"]\n\tpath = sub\n\turl = u\n\tignore = all\n"),
	)
	target := b.commit(mergeBase, file("target-only", "x\n"))
	first := b.commit(mergeBase, file("first", "first commit\n"), "R edited.bin renamed.bin\n", file("renamed.bin", blob+"edit"), "R \"a and b.bin\" moved.bin\n")
	second := b.commit(first,
		file("text", "a\u202eb\u2066c\u061cd\n"), file("changed.bin", "\x00new"),
		file(`"evil\342\200\256\n.bin"`, "\x00"), file(`"\377.bin"`, "\x00"),
		"M 160000 2222222222222222222222222222222222222222 sub\n",
	)
	b.propose(mergeBase, target, first, second)

	page := b.mustPage(0)
	if page.Refusal != nil || page.Patch == nil {
		t.Fatalf("page %+v, want a patch and no refusal", page)
	}
	p := page.Patch
	for _, want := range []string{
		"+first commit\n", "-old\n+a\ufffdb\ufffdc\ufffdd\n", "rename to moved.bin\n", "Binary files a/changed.bin and b/changed.bin differ\n",
		"-Subproject commit 1111111111111111111111111111111111111111\n+Subproject commit 2222222222222222222222222222222222222222\n",
	} {
		if !strings.Contains(p.Text, want) {
			t.Errorf("no %q in the patch\n%s", want, p.Text)
		}
	}
	if !p.HasBidi || strings.ContainsAny(p.Text, "\u202e\u2066\u061c") || strings.Contains(p.Text, "target-only") {
		t.Errorf("HasBidi %t with the patch\n%s", p.HasBidi, p.Text)
	}
	want := []decide.BinaryFile{
		{Path: "changed.bin"},
		{Path: `"evil\u202e\n.bin"`},
		{Path: "moved.bin", OldPath: "a and b.bin"},
		{Path: "renamed.bin", OldPath: "edited.bin"},
		{Path: `"\xff.bin"`},
	}
	if !slices.Equal(p.Binary, want) {
		t.Errorf("binary files %+v, want %+v", p.Binary, want)
	}
}

// A change without content still has a patch and a count, and a version that changes no
// file has neither.
func TestApprovalPatchNoContent(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		want   string
		binary []decide.BinaryFile
	}{
		"mode":          {change: "M 100755 inline text\ndata 4\nold\n\n", want: "old mode 100644\nnew mode 100755\n"},
		"rename":        {change: "R text moved\n", want: "rename from text\nrename to moved\n"},
		"binary mode":   {change: "M 100755 inline a.bin\ndata 2\n\x00a\n", want: "new mode 100755\n", binary: []decide.BinaryFile{{Path: "a.bin"}}},
		"binary rename": {change: "R a.bin b.bin\n", want: "rename to b.bin\n", binary: []decide.BinaryFile{{Path: "b.bin", OldPath: "a.bin"}}},
		"empty file":    {change: file("empty", ""), want: "new file mode 100644\n"},
		"no change":     {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			mergeBase := b.commit(b.base, file("text", "old\n"), file("a.bin", "\x00a"))
			b.propose(mergeBase, mergeBase, b.commit(mergeBase, tc.change))
			page := b.mustPage(0)
			if page.Refusal != nil || page.Patch == nil {
				t.Fatalf("page %+v, want a patch and no refusal", page)
			}
			p := page.Patch
			if !strings.Contains(p.Text, tc.want) || (p.Text == "") != (tc.want == "") || strings.Contains(p.Text, "@@") {
				t.Errorf("patch %q, want only %q", p.Text, tc.want)
			}
			if !slices.Equal(p.Binary, tc.binary) {
				t.Errorf("binary files %+v, want %+v", p.Binary, tc.binary)
			}
		})
	}
}

// A patch of 1 MiB is shown whole. One byte more, or text in another encoding, leaves
// the registered values and no patch, and the person can't approve on the page.
func TestApprovalPatchNotShown(t *testing.T) {
	const limit = 1 << 20
	for name, tc := range map[string]struct {
		size   int
		text   string
		reason string
	}{
		"at the limit":   {size: limit},
		"over the limit": {size: limit + 1, reason: "larger than 1 MiB"},
		"not UTF-8":      {text: "caf\xe9\n", reason: "UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			text := tc.text
			if tc.size > 0 {
				// The headers have the same length for every one-line file.
				header := len(git(t, b.src, "", "diff", b.base, b.commit(b.base, file("f", "x\n")))) - len("x")
				text = strings.Repeat("x", tc.size-header-len("\n")) + "\n"
			}
			source := b.commit(b.base, file("f", text))
			b.propose(b.base, b.base, source)
			page := b.mustPage(0)
			if page.Approval.GetSourceOid() != source {
				t.Errorf("approval %v, want the registered values", page.Approval)
			}
			if tc.reason == "" {
				if page.Refusal != nil || page.Patch == nil || len(page.Patch.Text) != tc.size || !strings.HasSuffix(page.Patch.Text, text) {
					t.Errorf("refusal %v, want the whole patch", page.Refusal)
				}
				return
			}
			if !errors.Is(page.Refusal, decide.ErrPatchNotShown) || !strings.Contains(page.Refusal.Error(), tc.reason) || page.Patch != nil {
				t.Errorf("refusal %v with a patch %t, want only ErrPatchNotShown for %q", page.Refusal, page.Patch != nil, tc.reason)
			}

			// Another reason to refuse comes first.
			b.move(b.bob, []string{source}, mainRef, b.target, source)
			if got := b.mustPage(0).Refusal; got == nil || errors.Is(got, decide.ErrPatchNotShown) {
				t.Errorf("refusal %v for an introducer, want the rule that refuses them", got)
			}
		})
	}
}

// diffRunner returns a Runner that runs script in place of git diff.
func diffRunner(t *testing.T, script string) *gitexec.Runner {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := gitexectest.Runner()
	r.Exe = filepath.Join(t.TempDir(), "sandbox")
	script = fmt.Sprintf("#!/bin/sh\nfor a; do if [ \"$a\" = diff ]; then\n%s\nfi; done\nexec %s \"$@\"\n", script, gitexectest.ShellQuote(self))
	if err := os.WriteFile(r.Exe, []byte(script), 0o700); /* #nosec G306 -- The stand-in must be executable, and only its owner gets access. */ err != nil {
		t.Fatal(err)
	}
	return r
}

// A git that never stops printing is stopped at the limit, before the page's deadline.
func TestApprovalPatchEndless(t *testing.T) {
	b := newBrowser(t)
	b.runner = diffRunner(t, "exec yes")
	if page := b.mustPage(0); !errors.Is(page.Refusal, decide.ErrPatchNotShown) || page.Patch != nil {
		t.Errorf("refusal %v, want ErrPatchNotShown", page.Refusal)
	}
}

// Without the whole patch or the names of the binary files there is no page.
func TestApprovalPatchFails(t *testing.T) {
	const counts = `for c; do if [ "$c" = --numstat ]; then %s; fi; done; exit 0`
	const patchAndCounts = `for c; do if [ "$c" = --numstat ]; then %s; fi; done; echo patch; exit 0`
	for name, script := range map[string]string{
		"patch":                  "echo partial; exit 1",
		"counts":                 fmt.Sprintf(counts, "exit 1"),
		"malformed counts":       fmt.Sprintf(counts, "echo x; exit 0"),
		"count not a number":     fmt.Sprintf(patchAndCounts, `printf 'x\t2\tfile.bin\0'; exit 0`),
		"count half binary":      fmt.Sprintf(patchAndCounts, `printf -- '-\t1\tfile.bin\0'; exit 0`),
		"counts without a patch": fmt.Sprintf(counts, `printf '1\t0\tfile.txt\0'; exit 0`),
		"patch without counts":   fmt.Sprintf(patchAndCounts, "exit 0"),

		// Each record has 8 bytes, so the limit falls between two of them.
		"endless counts": fmt.Sprintf(counts, `yes "$(printf '1\t1\tabc')" | tr '\n' '\0'; exit 0`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBrowser(t)
			b.runner = diffRunner(t, script)
			if page, err := b.page(0); err == nil || page.Approval != nil || page.Patch != nil || page.Refusal != nil {
				t.Errorf("page %+v, %v, want only an error", page, err)
			}
		})
	}
}

// With RequirePatch, Approve refuses what the page can't show, on every attempt. A
// receipt comes first, and the merge base is the registered one before git uses it.
func TestApproveRequirePatch(t *testing.T) {
	b := newBrowser(t)
	tip := b.commit(b.base, file("bad", "\xff"))
	b.propose(b.base, b.base, tip)
	cas := 0
	d := b.pod(func() { cas++ })
	r := &margitv1.Approve{
		OperationId: op1, PullRequestId: pr2, VersionId: v2,
		SourceRef: []byte(devRef), TargetRef: []byte(sideRef), SourceOid: tip, TargetOid: b.base, MergeBase: b.base,
	}
	d.RequirePatch = true
	if _, err := d.Approve(t.Context(), b.caller(), repoID, here, r); !errors.Is(err, decide.ErrPatchNotShown) || cas != 0 {
		t.Errorf("%v after %d CASes, want ErrPatchNotShown and none", err, cas)
	}
	r.MergeBase = strings.Repeat("a", 40)
	if _, err := d.Approve(t.Context(), b.caller(), repoID, here, r); !errors.Is(err, reviewindex.ErrApprovalRefused) || cas != 0 {
		t.Errorf("%v after %d CASes, want ErrApprovalRefused for another merge base", err, cas)
	}
	r.MergeBase = b.base

	d.RequirePatch = false
	first := b.must(d.Approve(t.Context(), b.caller(), repoID, here, r))
	d.RequirePatch = true
	if again := b.must(d.Approve(t.Context(), b.caller(), repoID, here, r)); !equal(again, first) || cas != 1 {
		t.Errorf("receipt %v after %d CASes, want the first one, %v", again, cas, first)
	}
}

// The check of the patch reads the paths to the receipt and the approval, which the
// commit changes, once for the whole attempt, even with no room to keep more nodes.
func TestApproveRequirePatchReadsOnce(t *testing.T) {
	e := newEnv(t)

	// Withdrawals and alice's receipts sort between bob's approval and his receipt, so
	// the two are in different leaves.
	for range 80 {
		e.must(e.withdraw(e.pod(nil), alice, withdrawal(ulid.New(time.Now()), person("other", ulid.New(time.Now())))))
	}
	gets := &countedGets{Getter: e.s, gets: map[string]int{}}
	d := e.pod(nil)
	d.RequirePatch = true
	d.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	d.WAL = wal.NewWriter(e.s, d.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	snap := e.snapshot()

	approvalKey, err := reviewindex.ApprovalKey(pr1, v1, bob.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	receiptKey, err := reviewindex.AccountOperationKey(bob.AccountID, op1)
	if err != nil {
		t.Fatal(err)
	}
	path := func(key []byte) map[string]int {
		clear(gets.gets)
		if _, found, err := d.WAL.ReviewReads().Lookup(t.Context(), repoID, snap.Manifest, key); err != nil || found {
			t.Fatalf("Lookup = %v, %v, want no record", found, err)
		}
		return maps.Clone(gets.gets)
	}
	paths, receipt := path(approvalKey), path(receiptKey)
	if maps.Equal(paths, receipt) {
		t.Fatal("the approval and the receipt are in one leaf")
	}
	maps.Copy(paths, receipt)

	// Nodes of 16 KiB fill the 16 MiB to the last byte.
	reads := d.WAL.ReviewReads()
	full := make([]byte, 16<<10)
	for i := range 1024 {
		reads.Keep(fmt.Sprintf("full/%d", i), full)
	}
	reads.Keep("one more", []byte("x"))
	if _, err := reads.Get(t.Context(), "one more", ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("Get = %v, want no room for another node", err)
	}

	clear(gets.gets)
	r := e.approval(op1, 0)
	commits, err := decide.Proposed(d, t.Context(), bob.AccountID, repoID, marker, snap, r, reads)
	if err != nil {
		t.Fatal(err)
	}
	e.must(d.WAL.ApproveWithReads(t.Context(), bob, repoID, snap, marker, r, commits, reads))
	for key := range paths {
		if n := gets.gets[key]; n != 1 {
			t.Errorf("read %s %d times, want once", key, n)
		}
	}
}
