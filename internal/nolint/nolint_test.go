// Package nolint checks the repository's lint directives. It holds only tests,
// which `just lint` runs.
package nolint

import (
	"fmt"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRepository fails when a Go file can hide a gosec finding without naming
// its rule (docs/adr/0085-gosec-exceptions.md). It reads every file, whatever
// its build tags are.
func TestRepository(t *testing.T) {
	bad, files, err := check(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Fatal("found no Go files")
	}
	for _, b := range bad {
		t.Errorf("%s: name a linter other than gosec and all, and use #nosec with a rule ID for gosec", b)
	}
}

func TestCheckRefusesSymlink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "outside.go")
	if err := os.WriteFile(target, []byte("package outside //nolint:all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Symlink(target, filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	bad, files, err := check(root)
	if err == nil || files != 0 || len(bad) != 0 {
		t.Errorf("got %q, %d files read, error %v, want only an error", bad, files, err)
	}
}

func TestCheckReadsHiddenDirectories(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{".github/scripts", ".git"} {
		dir = filepath.Join(root, dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package main //nolint:gosec\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bad, files, err := check(root)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, ".github", "scripts", "x.go") + ":"
	if files != 1 || len(bad) != 1 || !strings.HasPrefix(bad[0], want) {
		t.Errorf("got %q, %d files read, want one directive in %s and .git skipped", bad, files, want)
	}
}

// check returns the refused directives in the Go files under root and the
// number of files it read. It skips .git directories.
func check(root string) (bad []string, files int, err error) {
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Other hidden directories, such as .github, can hold Go source.
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		// ReadFile would follow a symlink out of root, or block on a FIFO. An
		// error is safer than a skip, because go build compiles symlinked files.
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: not a regular file", path)
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		bad = append(bad, violations(path, src)...)
		return nil
	})
	return bad, files, err
}

func TestViolations(t *testing.T) {
	for _, tc := range []struct {
		src  string
		want int
	}{
		{"//nolint", 1},
		{"//nolint // reason", 1},
		{"//nolint:", 1},
		{"//nolint: // reason", 1},
		{"//nolint :errcheck // reason", 1},

		{"//nolint:gosec // reason", 1},
		{"//nolint:gosec,errcheck // reason", 1},
		{"//nolint:errcheck,gosec,revive // reason", 1},
		{"//nolint:errcheck,gosec // reason", 1},
		{"//nolint:gosec reason", 1},

		{"//nolint:all // reason", 1},
		{"//nolint:all,gocyclo // reason", 1},
		{"//nolint:gocyclo,all,revive // reason", 1},
		{"//nolint:gocyclo,all // reason", 1},
		{"//nolint:allfoo // reason", 1},
		{"///nolint:allfoo", 1},
		{"///nolint:allfoo,errcheck // reason", 1},

		{"//nolint:GoSec // reason", 1},
		{"//nolint:ALL // reason", 1},
		{"// nolint: errcheck , gosec // reason", 1},
		{"//\tnolint:\tgosec\t// reason", 1},

		{"/*nolint*/", 1},
		{"/* nolint:gosec */", 1},
		{"/*\n * nolint:errcheck,\n * all\n */", 1},
		{"f() //nolint:gosec // reason\ng() //nolint:all // reason", 2},

		{"//nolint:errcheck // gosec and all are only in the reason", 0},
		{"//nolint:errcheck,revive // reason", 0},
		{"//nolint:errcheck,allfoo // reason", 0},
		{"/* nolint:errcheck // gosec */", 0},
		{"// nolintlint checks the other linters", 0},
		{"// Don't write //nolint:gosec here", 0},
		{"// #nosec G115 -- reason", 0},
		{"s := \"//nolint:gosec\"", 0},
		{"s := `\n//nolint:all\n`", 0},
	} {
		t.Run(tc.src, func(t *testing.T) {
			if got := violations("x.go", []byte(tc.src)); len(got) != tc.want {
				t.Errorf("got %q, want %d", got, tc.want)
			}
		})
	}
}

// violations returns the position and text of each refused directive in src.
func violations(name string, src []byte) []string {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile(name, -1, len(src)), src, nil, scanner.ScanComments)
	var bad []string
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return bad
		}
		if tok == token.COMMENT && refused(lit) {
			bad = append(bad, fset.Position(pos).String()+": "+lit)
		}
	}
}

// refused reports whether comment is a nolint directive that names no linter,
// or names gosec or all. It also refuses forms that golangci-lint ignores
// today, such as block comments.
func refused(comment string) bool {
	const blank = " \t\r\n"
	text := strings.ToLower(strings.TrimSuffix(comment, "*/"))
	rest, ok := strings.CutPrefix(strings.TrimLeft(text, "/*"+blank), "nolint")
	if !ok || rest != "" && !strings.ContainsAny(rest[:1], ":/"+blank) {
		return false
	}
	list, ok := strings.CutPrefix(rest, ":")
	// golangci-lint suppresses every linter when the text after the colon only
	// starts with all, as in nolint:allfoo.
	if !ok || strings.HasPrefix(list, "all") {
		return true
	}
	list, _, _ = strings.Cut(list, "//")
	for item := range strings.SplitSeq(list, ",") {
		// In a block comment, a list can continue after a line's leading star.
		words := strings.Fields(strings.TrimLeft(item, "*"+blank))
		if len(words) == 0 || words[0] == "gosec" || words[0] == "all" {
			return true
		}
	}
	return false
}
