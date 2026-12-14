package names_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const repoID = "01ARYZ6S41TSV4RRFFQ69G5FAV"

func valid() *margitv1.NameClaim {
	return &margitv1.NameClaim{
		SchemaVersion: names.SchemaVersion,
		WriterToken:   bytes.Repeat([]byte{7}, 16),
		RepoId:        repoID,
	}
}

func TestCheckOrg(t *testing.T) {
	for name, ok := range map[string]bool{
		"a":                     true,
		"acme":                  true,
		"acme-corp":             true,
		"a1-b2":                 true,
		strings.Repeat("a", 39): true,
		strings.Repeat("a", 40): false,
		"":                      false,
		"-acme":                 false,
		"acme-":                 false,
		"Acme":                  false,
		"acme_corp":             false,
		"acme.corp":             false,
		"a/b":                   false,
		"acme\n":                false,
		"api":                   false,
		"apis":                  true,
	} {
		err := names.CheckOrg(name)
		if ok && err != nil {
			t.Errorf("CheckOrg(%q) = %v, want nil", name, err)
		}
		if !ok && !errors.Is(err, names.ErrName) {
			t.Errorf("CheckOrg(%q) = %v, want ErrName", name, err)
		}
	}
}

func TestCheckRepo(t *testing.T) {
	for name, ok := range map[string]bool{
		"a":                      true,
		"app":                    true,
		"my-app_2.0":             true,
		"a.gitx":                 true,
		strings.Repeat("a", 100): true,
		strings.Repeat("a", 101): false,
		"":                       false,
		".":                      false,
		"..":                     false,
		".app":                   false,
		"-app":                   false,
		"_app":                   false,
		"a.git":                  false,
		"App":                    false,
		"a/b":                    false,
		"a b":                    false,
		"app\n":                  false,
	} {
		err := names.CheckRepo(name)
		if ok && err != nil {
			t.Errorf("CheckRepo(%q) = %v, want nil", name, err)
		}
		if !ok && !errors.Is(err, names.ErrName) {
			t.Errorf("CheckRepo(%q) = %v, want ErrName", name, err)
		}
	}
}

func TestKey(t *testing.T) {
	if got := names.Key("acme", "app"); got != "names/acme/app" {
		t.Fatalf("Key = %q", got)
	}
}

func TestRoundTrip(t *testing.T) {
	c := valid()
	b, err := names.Encode(c)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := names.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, c) {
		t.Fatalf("Decode(Encode(c)) = %v, want %v", got, c)
	}
}

func TestInvalid(t *testing.T) {
	// Spec 4 section 2.1 fixes the version writers set at 1.
	if names.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", names.SchemaVersion)
	}
	tests := map[string]struct {
		change func(*margitv1.NameClaim)
		want   error
	}{
		"schema version 0":  {func(c *margitv1.NameClaim) { c.SchemaVersion = 0 }, names.ErrSchemaVersion},
		"newer schema":      {func(c *margitv1.NameClaim) { c.SchemaVersion = names.SchemaVersion + 1 }, names.ErrSchemaVersion},
		"empty repo ID":     {func(c *margitv1.NameClaim) { c.RepoId = "" }, names.ErrRepoID},
		"repo ID with path": {func(c *margitv1.NameClaim) { c.RepoId = "../01ARYZ6S41TSV4RRFFQ69G5F" }, names.ErrRepoID},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := valid()
			tt.change(c)
			if _, err := names.Encode(c); !errors.Is(err, tt.want) {
				t.Errorf("Encode: got %v, want %v", err, tt.want)
			}
			b, err := proto.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := names.Decode(b); !errors.Is(err, tt.want) {
				t.Errorf("Decode: got %v, want %v", err, tt.want)
			}
		})
	}
}

// unknownField is field 99, which no NameClaim version defines.
func unknownField() []byte {
	b := protowire.AppendTag(nil, 99, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from a newer release"))
}

func TestUnknownFieldKept(t *testing.T) {
	b, err := names.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	c, err := names.Decode(append(b, unknownField()...))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	c.WriterToken = bytes.Repeat([]byte{8}, 16)
	out, err := names.Encode(c)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("unknown field lost on rewrite")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, err := names.Decode([]byte{0xff}); err == nil {
		t.Fatal("Decode of garbage succeeded")
	}
}

func TestRead(t *testing.T) {
	s := fake.New(nil)
	if _, err := names.Read(t.Context(), s, "acme", "app"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing claim: got %v, want ErrNotFound", err)
	}

	c := valid()
	b, err := names.Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), names.Key("acme", "app"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	got, err := names.Read(t.Context(), s, "acme", "app")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !proto.Equal(got, c) {
		t.Errorf("Read = %v, want %v", got, c)
	}

	bad := valid()
	bad.SchemaVersion = names.SchemaVersion + 1
	b, err = proto.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), names.Key("acme", "newer"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := names.Read(t.Context(), s, "acme", "newer"); !errors.Is(err, names.ErrSchemaVersion) {
		t.Errorf("newer claim: got %v, want ErrSchemaVersion", err)
	}
}

func TestReadInvalidName(t *testing.T) {
	// A store that holds the key proves Read refuses before any request.
	s := fake.New(nil)
	b, err := names.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{names.Key("acme", "../x"), names.Key("Acme", "app")} {
		if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := names.Read(t.Context(), s, "acme", "../x"); !errors.Is(err, names.ErrName) {
		t.Errorf("repo ../x: got %v, want ErrName", err)
	}
	if _, err := names.Read(t.Context(), s, "Acme", "app"); !errors.Is(err, names.ErrName) {
		t.Errorf("org Acme: got %v, want ErrName", err)
	}
}

func FuzzDecode(f *testing.F) {
	b, err := names.Encode(valid())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, unknownField()...))
	empty, err := proto.Marshal(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(empty)
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := names.Decode(b)
		if err != nil {
			return
		}
		out, err := names.Encode(c)
		if err != nil {
			t.Fatalf("Encode of a decoded claim: %v", err)
		}
		c2, err := names.Decode(out)
		if err != nil {
			t.Fatalf("Decode of a re-encoded claim: %v", err)
		}
		if !proto.Equal(c, c2) {
			t.Fatalf("re-encoded claim differs: %v, want %v", c2, c)
		}
	})
}

// gets counts Get calls.
type gets struct {
	objectstore.Getter
	n atomic.Int64
}

func (g *gets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	g.n.Add(1)
	return g.Getter.Get(ctx, key, v)
}

func TestCache(t *testing.T) {
	s := fake.New(nil)
	g := &gets{Getter: s}
	c := names.NewCache(g)

	// A missing claim and a failed read aren't cached.
	if _, err := c.Resolve(t.Context(), "acme", "app"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("missing claim: got %v, want ErrNotFound", err)
	}
	b, err := names.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), names.Key("acme", "app"), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	s.Add(fake.Rule{Op: fake.OpGet, Key: names.Key("acme", "app"), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if _, err := c.Resolve(t.Context(), "acme", "app"); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Fatalf("failed read: got %v, want ErrUnknownOutcome", err)
	}

	for range 3 {
		id, err := c.Resolve(t.Context(), "acme", "app")
		if err != nil || id != repoID {
			t.Fatalf("Resolve = %q, %v, want %q", id, err, repoID)
		}
	}
	if n := g.n.Load(); n != 3 {
		t.Fatalf("%d store reads, want 3: the miss, the failure and one success", n)
	}

	if _, err := c.Resolve(t.Context(), "acme", "../x"); !errors.Is(err, names.ErrName) {
		t.Fatalf("invalid name: got %v, want ErrName", err)
	}
}
