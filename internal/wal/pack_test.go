package wal_test

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/sha1"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
)

// seal appends the SHA-1 of s, as a pack and an index end.
func seal(s string) string {
	var h [sha1.Size]byte
	fips140.WithoutEnforcement(func() { h = sha1.Sum([]byte(s)) })
	return s + string(h[:])
}

func sum(sealed string) string { return sealed[len(sealed)-sha1.Size:] }

// fakeFiles returns a pack and an index that pass Upload's checks, with name
// in the pack.
func fakeFiles(name string) (data, index string) {
	data = seal("pack " + name)
	return data, seal("index " + sum(data))
}

func fakePack(name string) *wal.Pack {
	data, index := fakeFiles(name)
	return &wal.Pack{Data: strings.NewReader(data), Index: strings.NewReader(index)}
}

func TestPackUpload(t *testing.T) {
	data := seal("PACK and some objects, longer than a checksum")
	empty := seal("PACK\x00\x00\x00\x02\x00\x00\x00\x00")
	index := seal("object IDs" + sum(data))
	for _, tc := range []struct {
		name, data, index string
		ok                bool
	}{
		{"intact", data, index, true},
		{"pack without objects", empty, seal("no IDs" + sum(empty)), true},
		{"damaged pack", "X" + data[1:], index, false},
		{"damaged pack header", "X" + empty[1:], seal("no IDs" + sum(empty)), false},
		{"damaged index", data, "X" + index[1:], false},
		{"cut pack", data[:len(data)-1], index, false},
		{"index of another pack", empty, index, false},
		{"empty pack file", "", index, false},
		{"empty index file", data, "", false},
		{"index without a pack checksum", data, seal(""), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fake.New(nil)
			_, err := (&wal.Pack{Data: strings.NewReader(tc.data), Index: strings.NewReader(tc.index)}).Upload(t.Context(), s, "p/x")
			if tc.ok {
				if err != nil {
					t.Fatalf("Upload = %v", err)
				}
				return
			}
			if !errors.Is(err, wal.ErrDamagedPack) {
				t.Errorf("Upload = %v, want ErrDamagedPack", err)
			}
			if k := keys(t, s); len(k) != 0 {
				t.Errorf("Upload wrote %q", k)
			}
		})
	}
}

// TestPackUploadFIPS runs TestPackUpload where Go refuses SHA-1. Go reads the
// setting at startup, so this needs a new process.
func TestPackUploadFIPS(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPackUpload$", "-test.v")
	cmd.Env = append(os.Environ(), "GODEBUG=fips140=only")
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--- PASS: TestPackUpload/intact")) {
		t.Errorf("%v: %s", err, out)
	}
}

// changing damages the file with its suffix before the store reads the body,
// and reads the body twice, as a client does that signs it first.
type changing struct {
	*fake.Store
	suffix string
	file   []byte
}

func (c *changing) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if _, err := io.Copy(io.Discard, body); err != nil {
		return "", err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if c.suffix != "" && strings.HasSuffix(key, c.suffix) {
		c.file[0] ^= 1
	}
	return c.Store.Put(ctx, key, body, size, cond)
}

// Upload fails when the file changed after the check, because the recorded
// hash then names bytes that the store doesn't have.
func TestPackChangesDuringUpload(t *testing.T) {
	for _, suffix := range []string{"", ".pack", ".idx"} {
		t.Run("changed "+suffix, func(t *testing.T) {
			d, i := fakeFiles("")
			data, index := []byte(d), []byte(i)
			c := &changing{Store: fake.New(nil), suffix: suffix, file: data}
			if suffix == ".idx" {
				c.file = index
			}
			_, err := (&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}).Upload(t.Context(), c, "p/x")
			if suffix == "" && err != nil || suffix != "" && !errors.Is(err, wal.ErrDamagedPack) {
				t.Errorf("Upload = %v", err)
			}
		})
	}
}

// CheckSum leaves the file at its start, because its caller reads it next.
func TestCheckSum(t *testing.T) {
	_, index := fakeFiles("")
	f := strings.NewReader(index)
	if err := wal.CheckSum(f); err != nil {
		t.Fatal(err)
	}
	if f.Len() != len(index) {
		t.Errorf("%d bytes left to read, want %d", f.Len(), len(index))
	}
	if err := wal.CheckSum(strings.NewReader("X" + index[1:])); !errors.Is(err, wal.ErrDamagedPack) {
		t.Errorf("CheckSum of a damaged index = %v, want ErrDamagedPack", err)
	}
}
