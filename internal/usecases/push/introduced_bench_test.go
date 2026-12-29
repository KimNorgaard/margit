package push_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/usecases/push"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// attempt is one call of introducedCommits, and the commits it must return.
type attempt struct {
	req     push.Request
	m       *margitv1.Manifest
	updates []*margitv1.RefUpdate
	want    []string
}

func (a attempt) run(tb testing.TB) {
	tb.Helper()
	got, err := oids(push.IntroducedCommits(tb.Context(), a.req, a.m, a.updates))
	if err != nil || !slices.Equal(got, a.want) {
		tb.Fatalf("introduced %d commits, %v, want %v", len(got), err, a.want)
	}
}

// gitCommands runs a once and returns how many Git commands it took.
func (e *env) gitCommands(a attempt) int {
	e.t.Helper()
	calls := e.countGit()
	a.req.Git = e.runner()
	a.run(e.t)
	return calls()
}

// inHistories pushes branches with n unrelated histories of size commits each,
// and calls fn with an attempt that adds a commit to each history. Every branch
// ends in 20 more commits, as in TestIntroducedBackdated. If backdated, these
// are far older than the rest, and otherwise newer.
func (e *env) inHistories(n, size int, backdated bool, fn func(a attempt)) {
	e.t.Helper()
	first := 1800000000
	if backdated {
		first = 1000
	}
	var lines strings.Builder
	var a attempt
	mains, revs := make([]string, 0, n), make([]string, 0, 2*n)
	for i := range n {
		base := e.chain("", days(1700000000+i*size, size)...)[size-1]
		main := e.chain(base, days(first, 20)...)[19]
		next := e.chain(base, 1900000000+i)[0]
		lines.WriteString(line(zero, main, fmt.Sprintf("refs/heads/main%d", i)))
		mains = append(mains, main)
		a.updates = append(a.updates, update("", next, fmt.Sprintf("refs/heads/next%d", i)))
		a.want = append(a.want, next)
		revs = append(revs, next, "^"+base)
	}
	slices.Sort(a.want)
	e.mustPush(lines.String(), mains)
	e.inCache(func(gitDir string, snap manifest.Snapshot) {
		a.m = snap.Manifest
		a.req = push.Request{Git: e.runner(), GitDir: gitDir, Quarantine: e.quarantine(gitDir, revs)}
		fn(a)
	})
}

// walkCommands is how many Git commands an attempt of inHistories takes if each
// history fills the list on its own. The last round is a walk and a cat-file.
// Each backdated history adds a round before it, with a second walk from the old
// refs.
func walkCommands(n int, backdated bool) int {
	if backdated {
		return 3*n + 2
	}
	return 2
}

// The walks start over once for each backdated history that fills the list, and
// not at all if the wrong commits fit in it.
func TestIntroducedRepeatedWalks(t *testing.T) {
	for _, tc := range []struct {
		n, size   int
		backdated bool
		want      int
	}{
		{4, 1251, false, walkCommands(4, false)},
		{4, 100, true, 3},
		{1, 5004, true, walkCommands(1, true)},
		{4, 1251, true, walkCommands(4, true)},
	} {
		t.Run(fmt.Sprintf("histories=%d/size=%d/backdated=%t", tc.n, tc.size, tc.backdated), func(t *testing.T) {
			e := newEnv(t)
			e.inHistories(tc.n, tc.size, tc.backdated, func(a attempt) {
				if got := e.gitCommands(a); got != tc.want {
					t.Errorf("git ran %d times, want %d", got, tc.want)
				}
			})
		})
	}
}

// BenchmarkIntroducedWalks measures an attempt with the same number of shared
// commits split over one or more histories. The 20 commits that end each branch
// come on top, so the total grows with the number of histories.
func BenchmarkIntroducedWalks(b *testing.B) {
	const commits = 20016
	for _, backdated := range []bool{false, true} {
		for _, n := range []int{1, 4, 16} {
			b.Run(fmt.Sprintf("backdated=%t/histories=%d", backdated, n), func(b *testing.B) {
				e := newEnv(b)
				e.inHistories(n, commits/n, backdated, func(a attempt) {
					commands := e.gitCommands(a)
					if want := walkCommands(n, backdated); commands != want {
						b.Fatalf("git ran %d times, want %d", commands, want)
					}
					for b.Loop() {
						a.run(b)
					}
					b.ReportMetric(float64(commands), "git-commands/op")
				})
			})
		}
	}
}

// BenchmarkIntroducedPacks measures the pack checks, and a whole attempt that
// makes them, on the same objects in more or fewer packs.
func BenchmarkIntroducedPacks(b *testing.B) {
	const commits = 128000
	for _, packs := range []int{1, 16, 64} {
		b.Run(fmt.Sprintf("packs=%d", packs), func(b *testing.B) {
			e := newEnv(b)
			all := e.chain("", days(1700000000, commits)...)
			tip := zero
			for i := range packs {
				old := tip
				tip = all[(i+1)*(commits/packs)-1]
				revs := []string{tip}
				if old != zero {
					revs = append(revs, "^"+old)
				}
				e.mustPush(line(old, tip, "refs/heads/main"), revs)
			}
			next := e.chain(tip, 1900000000)[0]

			e.inCache(func(gitDir string, snap manifest.Snapshot) {
				// The commits share one tree.
				counts := strings.Split(git(b, "", "", "--git-dir="+gitDir, "count-objects", "-v"), "\n")
				for _, want := range []string{"count: 0", fmt.Sprintf("in-pack: %d", commits+1), fmt.Sprintf("packs: %d", packs)} {
					if !slices.Contains(counts, want) {
						b.Fatalf("the cache has %v, want %s", counts, want)
					}
				}
				var size uint64
				for _, p := range snap.Manifest.GetPacks() {
					size += p.GetIndex().GetSize()
				}

				// A push that only deletes ends after the pack checks.
				req := push.Request{Git: e.runner(), GitDir: gitDir, Quarantine: e.quarantine(gitDir, []string{next, "^" + tip})}
				check := attempt{req: req, m: snap.Manifest, updates: []*margitv1.RefUpdate{update(tip, "", "refs/heads/main")}}
				whole := attempt{req: req, m: snap.Manifest, updates: []*margitv1.RefUpdate{update(tip, next, "refs/heads/main")}, want: []string{next}}
				if n := e.gitCommands(whole); n != walkCommands(1, false) {
					b.Fatalf("git ran %d times, want %d", n, walkCommands(1, false))
				}
				for _, bc := range []struct {
					name string
					a    attempt
				}{{"check", check}, {"attempt", whole}} {
					b.Run(bc.name, func(b *testing.B) {
						for b.Loop() {
							bc.a.run(b)
						}
						b.ReportMetric(float64(size), "idx-bytes")
					})
				}
			})
		})
	}
}
