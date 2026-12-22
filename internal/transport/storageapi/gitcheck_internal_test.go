package storageapi

import (
	"errors"
	"os"
	"testing"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestSpillError checks that a pack that can't be written fails the git check
// and not the write, which also feeds the check of the pack's hash.
func TestSpillError(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(t *testing.T, g *gitCheck, s *spill)
		want    error
	}{
		"write": {func(_ *testing.T, _ *gitCheck, s *spill) { _ = s.f.Close() }, os.ErrClosed},
		"open": {func(t *testing.T, g *gitCheck, _ *spill) {
			t.Helper()
			if err := os.RemoveAll(g.packDir()); err != nil {
				t.Fatal(err)
			}
			_ = g.spill().Close()
		}, os.ErrNotExist},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := newGitCheck(nil, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s := g.spill()
			tc.breakIt(t, g, s)
			if n, err := s.Write([]byte("PACK")); n != 4 || err != nil {
				t.Errorf("Write = %d, %v", n, err)
			}
			if err := g.check(t.Context(), "", &margitv1.Manifest{}, nil); !errors.Is(err, tc.want) {
				t.Errorf("check = %v, want %v", err, tc.want)
			}
		})
	}
}
