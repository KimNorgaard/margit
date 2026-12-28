package wal

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
)

// previousReviewDir names the environment variable with the directory that
// TestPushRetryAcrossVersion5 writes buckets to and TestPreviousReviewReader reads.
const previousReviewDir = "MARGIT_TEST_PREVIOUS_REVIEW_DIR"

// TestPreviousReviewReader checks that a build that knows only manifest versions up to 4
// refuses a version 5 manifest stored as version 3 or 4 because of its review hash. It
// runs in a checkout of such a build, so this file must compile there. See
// docs/releasing.md and docs/adr/0114-version-five-review-hash.md.
func TestPreviousReviewReader(t *testing.T) {
	dir := os.Getenv(previousReviewDir)
	if dir == "" {
		t.Skip(previousReviewDir + " is not set")
	}
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		from := filepath.Join(dir, fmt.Sprint(version))

		// This also fails if the build under test knows version 5.
		t.Run(fmt.Sprintf("version 5 from %d", version), func(t *testing.T) {
			g, _ := previousReviewGuard(t, filepath.Join(from, "version5"))
			if _, err := g.Read(t.Context(), reviewRepo); !errors.Is(err, manifest.ErrSchemaVersion) {
				t.Errorf("Read = %v, want %v", err, manifest.ErrSchemaVersion)
			}
		})

		t.Run(fmt.Sprintf("copy as %d", version), func(t *testing.T) {
			g, s := previousReviewGuard(t, filepath.Join(from, "copy"))
			stored, err := manifest.Read(t.Context(), s, reviewRepo)
			if err != nil {
				t.Fatal(err)
			}
			entries := stored.Manifest.GetEntries()
			want := fmt.Sprintf("entry %s signs other review state", entries[len(entries)-1].GetKey())
			if _, err := g.Read(t.Context(), reviewRepo); !errors.Is(err, ErrStateRefused) || !strings.HasSuffix(err.Error(), want) {
				t.Errorf("Read = %v, want a refusal that ends with %q", err, want)
			}
		})

		t.Run(fmt.Sprintf("control as %d", version), func(t *testing.T) {
			g, _ := previousReviewGuard(t, filepath.Join(from, "control"))
			got, err := g.Read(t.Context(), reviewRepo)
			if err != nil {
				t.Fatal(err)
			}
			if v := got.Manifest.GetSchemaVersion(); v != version {
				t.Errorf("version %d, want %d", v, version)
			}
		})
	}
}

// previousReviewGuard returns the bucket in dir and a guard that trusts the signing keys
// in it.
func previousReviewGuard(t *testing.T, dir string) (*Guard, *fake.Store) {
	t.Helper()
	s := fake.New(time.Now)
	var ids []string
	fsys := os.DirFS(dir)
	err := fs.WalkDir(fsys, ".", func(key string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, key)
		if err != nil {
			return err
		}
		if key == signing.KeySetKey {
			ks, err := signing.Decode(b)
			if err != nil {
				return err
			}
			for _, k := range ks.GetKeys() {
				ids = append(ids, signing.KeyID(k))
			}
		}
		_, err = s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return NewGuard(s, signing.NewVerifier(s, ids, nil)), s
}
