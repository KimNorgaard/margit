package push

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const testOID = "1111111111111111111111111111111111111111"

func manifestOf(names ...string) *margitv1.Manifest {
	m := &margitv1.Manifest{}
	for _, n := range names {
		m.Refs = append(m.Refs, &margitv1.Ref{Name: []byte(n), Oid: testOID})
	}
	return m
}

// TestCheckNamesModel compares checkNames with a scan of every ref per
// update, on random pushes over names that often nest.
func TestCheckNamesModel(t *testing.T) {
	names := []string{"a/a", "a/a/b", "a/a/b/c", "a/b", "a/b/c", "a/ab", "b/a", "b/a/a"}
	r := rand.New(rand.NewPCG(1, 2))
	refused := 0
	for range 20000 {
		refs := map[string]bool{}
		var have []string
		for _, n := range names {
			if n = "refs/" + n; r.IntN(3) == 0 && !nested(refs, n) {
				refs[n] = true
				have = append(have, n)
			}
		}
		want := true
		pushed := map[string]bool{} // the names so far, true for a delete
		picked := r.Perm(len(names))[:1+r.IntN(5)]
		updates := make([]*margitv1.RefUpdate, 0, len(picked))
		for _, i := range picked {
			n := "refs/" + names[i]
			u := &margitv1.RefUpdate{Ref: []byte(n)}
			if r.IntN(2) == 0 {
				u.NewOid = testOID
			}
			updates = append(updates, u)
			remove := u.GetNewOid() == ""
			for other, removed := range pushed {
				if removed && remove && nested(map[string]bool{other: true}, n) {
					want = false
				}
			}
			pushed[n] = remove
			switch {
			case !want:
			case nested(refs, n):
				want = false
			case remove:
				delete(refs, n)
			default:
				refs[n] = true
			}
		}
		err := checkNames(manifestOf(have...), updates, false)
		if (err == nil) != want || (err != nil && !errors.Is(err, ErrRefused)) {
			t.Fatalf("refs %q, updates %v: %v, want accepted %v", have, updates, err, want)
		}
		if !want {
			refused++
		}
	}
	if refused < 1000 {
		t.Errorf("only %d pushes were refused, so the test covers little", refused)
	}
}

// The limits keep the path of git's lock file within what macOS allows.
func TestNameLimits(t *testing.T) {
	c := strings.Repeat("x", 250)
	for name, ok := range map[string]bool{
		"refs/heads/" + c:                               true,
		"refs/heads/" + c + "x":                         false,
		"refs/" + c + "/" + c + "/" + c + "/" + c[:242]: true, // 1000 bytes
		"refs/" + c + "/" + c + "/" + c + "/" + c[:243]: false,
	} {
		err := checkNames(manifestOf(), []*margitv1.RefUpdate{{Ref: []byte(name), NewOid: testOID}}, false)
		if (err == nil) != ok {
			t.Errorf("a name of %d bytes: %v, want accepted %v", len(name), err, ok)
		}
	}
}

// nested reports whether a ref is a directory of name, or under it.
func nested(refs map[string]bool, name string) bool {
	for r := range refs {
		if strings.HasPrefix(r, name+"/") || strings.HasPrefix(name, r+"/") {
			return true
		}
	}
	return false
}

// A push of as many creates as the hook accepts must not take time that grows
// with the square of their number. A scan per create took about a minute.
func TestCheckNamesManyRefs(t *testing.T) {
	const n = 80000
	updates := make([]*margitv1.RefUpdate, n)
	for i := range updates {
		updates[i] = &margitv1.RefUpdate{Ref: fmt.Appendf(nil, "refs/t/%05d", i), NewOid: testOID}
	}
	start := time.Now()
	if err := checkNames(manifestOf("refs/heads/main"), updates, true); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("checkNames took %v for %d creates", d, n)
	} else {
		t.Logf("checkNames took %v for %d creates", d, n)
	}
}
