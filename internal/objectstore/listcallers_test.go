package objectstore_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// listCallers are the functions allowed to call List or ListAfter, keyed by
// file and function. Readers never LIST, and LIST is used only to enumerate
// repositories and names, to read audit/, by GC, and by margit-store key
// revoke (docs/architecture.md, Storage invariants).
var listCallers = map[string]string{
	"cmd/margit-store/metrics.go countingStore.List":                  "forwards a listed caller's call",
	"cmd/margit-store/metrics.go countingStore.ListAfter":             "forwards a listed caller's call",
	"internal/gc/gc.go (*GC).repos":                                   "GC",
	"internal/gc/gc.go (*GC).named":                                   "GC",
	"internal/gc/gc.go (*GC).candidates":                              "GC",
	"internal/gc/gc.go (*GC).stillOld":                                "GC",
	"internal/gc/gc.go (*GC).unnamed":                                 "GC",
	"internal/gc/gc.go (*GC).probes":                                  "GC",
	"internal/gc/reviewnodes.go (*GC).listDated":                      "GC",
	"internal/maintenance/maintenance.go (*Maintainer).sweep":         "enumerates names",
	"internal/eventbridge/bridge.go (*Bridge).list":                   "enumerates names",
	"internal/transport/storageapi/repos.go (*handler).listRepos":     "enumerates repositories",
	"internal/transport/storageapi/allrepos.go (*handler).firstNames": "enumerates names",
	"internal/transport/storageapi/audit.go (*handler).listAudit":     "reads audit/",
	"internal/usecases/revokekey/revokekey.go repoIDs":                "key revoke",
	"internal/usecases/revokekey/revokekey.go lastModified":           "key revoke",
	"internal/usecases/revokekey/revokekey.go (*Plan).checkExisting":  "key revoke",
}

// TestListCallers fails when non-test code calls List or ListAfter outside
// listCallers. It matches by method name, without types, so any method named
// List or ListAfter counts and the check fails closed.
func TestListCallers(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			// The conformance suite exercises List itself.
			if rel != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || rel == "internal/objectstore/objectstoretest") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			// Selectors outside a function body, such as a method value in a
			// package-level var, belong to a name no allowlist entry uses.
			name := "(package level)"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				name = funcName(fn)
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "List" && sel.Sel.Name != "ListAfter") {
					return true
				}
				key := rel + " " + name
				seen[key] = true
				if _, ok := listCallers[key]; !ok {
					t.Errorf("%s: %s calls %s, which is not an allowed LIST caller", fset.Position(sel.Pos()), name, sel.Sel.Name)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for key := range listCallers {
		if !seen[key] {
			t.Errorf("allowed LIST caller %s no longer calls List; remove it from listCallers", key)
		}
	}
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	star := ""
	if s, ok := recv.(*ast.StarExpr); ok {
		star, recv = "*", s.X
	}
	if idx, ok := recv.(*ast.IndexExpr); ok {
		recv = idx.X
	}
	if id, ok := recv.(*ast.Ident); ok {
		if star != "" {
			return "(*" + id.Name + ")." + fn.Name.Name
		}
		return id.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}
