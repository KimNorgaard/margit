package status_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/status"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	repoID = "01JF0000000000000000000001"
	commit = "abcdef0123456789abcdef0123456789abcdef01"
)

func list(n int) *margitv1.CommitStatuses {
	m := &margitv1.CommitStatuses{SchemaVersion: 1, WriterToken: []byte("0123456789abcdef"), RepoId: repoID, Commit: commit}
	for i := range n {
		m.Rows = append(m.Rows, &margitv1.CommitStatus{
			RequestId: fmt.Sprintf("%026d", i+1), ReporterSubject: "serviceaccount:ci", TokenId: "01JF0000000000000000000002",
			Context: "ci/build", State: "warning",
		})
	}
	return m
}

func encode(tb testing.TB, m *margitv1.CommitStatuses) []byte {
	tb.Helper()
	b, err := status.Encode(repoID, commit, m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestRead(t *testing.T) {
	s := fake.New(nil)
	ctx := t.Context()
	if _, err := status.Read(ctx, s, repoID, commit); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}

	// All rows can name the same context and reporter, in any clock order.
	m := list(30)
	for i, state := range []string{"pending", "success", "failure", "error", "warning"} {
		m.Rows[i].State = state
	}
	for _, r := range m.GetRows() {
		r.Context = strings.Repeat("c", 255)
		r.Description = strings.Repeat("d", 255)
		r.TargetUrl = "https://ci.example/" + strings.Repeat("u", 1024-19)
		r.ReporterSubject = "serviceaccount:" + strings.Repeat("r", 39)
	}
	b := encode(t, m)
	v, err := s.Put(ctx, "compat/statuses/"+repoID+"/"+commit, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	got, err := status.Read(ctx, s, repoID, commit)
	if err != nil || v != got.Version || !proto.Equal(got.Statuses, m) {
		t.Fatalf("Read version %q, want %q and all rows in order: %v", got.Version, v, err)
	}
	for _, key := range [][2]string{{"../repo", commit}, {repoID, strings.ToUpper(commit)}, {repoID, strings.Repeat("0", 40)}} {
		if _, err := status.Read(ctx, s, key[0], key[1]); !errors.Is(err, status.ErrCorrupt) {
			t.Errorf("invalid key %q: %v", key, err)
		}
	}
}

type getter struct{ objectstore.Object }

func (g getter) Get(ctx context.Context, _ string, _ objectstore.Version) (*objectstore.Object, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
		return nil, errors.New("GET without deadline")
	}
	return &g.Object, nil
}

func TestReadDamaged(t *testing.T) {
	g := getter{objectstore.Object{Size: 1, Version: "v", Body: io.NopCloser(iotest.ErrReader(objectstore.ErrNotFound))}}
	if _, err := status.Read(t.Context(), g, repoID, commit); err == nil || errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("lost body reported as absence: %v", err)
	}

	b := encode(t, list(1))
	n := int64(len(b))
	for _, tc := range []struct {
		size    int64
		version objectstore.Version
		body    io.Reader
		want    error
	}{
		{0, "v", bytes.NewReader(nil), status.ErrCorrupt},
		{n, "", bytes.NewReader(b), status.ErrCorrupt},
		{n + 1, "v", bytes.NewReader(b), status.ErrCorrupt},
		{65537, "v", iotest.ErrReader(io.ErrUnexpectedEOF), status.ErrCorrupt},
		{n, "v", iotest.ErrReader(io.ErrUnexpectedEOF), io.ErrUnexpectedEOF},
	} {
		g := getter{objectstore.Object{Size: tc.size, Version: tc.version, Body: io.NopCloser(tc.body)}}
		got, err := status.Read(t.Context(), g, repoID, commit)
		if got != (status.Snapshot{}) || !errors.Is(err, tc.want) || errors.Is(err, objectstore.ErrNotFound) {
			t.Errorf("size %d: Read = %v, %v, want no snapshot and %v", tc.size, got, err, tc.want)
		}
	}
}

func TestInvalid(t *testing.T) {
	for name, damage := range map[string]func(*margitv1.CommitStatuses){
		"missing version":  func(m *margitv1.CommitStatuses) { m.SchemaVersion = 0 },
		"future version":   func(m *margitv1.CommitStatuses) { m.SchemaVersion = 2 },
		"overflow":         func(m *margitv1.CommitStatuses) { m.SchemaVersion = 1<<32 + 1 },
		"other repository": func(m *margitv1.CommitStatuses) { m.RepoId = m.GetRows()[0].GetTokenId() },
		"other commit":     func(m *margitv1.CommitStatuses) { m.Commit = strings.Repeat("a", 40) },
		"short token":      func(m *margitv1.CommitStatuses) { m.WriterToken = m.GetWriterToken()[:15] },
		"long token":       func(m *margitv1.CommitStatuses) { m.WriterToken = append(m.WriterToken, 'x') },
		"empty":            func(m *margitv1.CommitStatuses) { m.Rows = nil },
		"over capacity":    func(m *margitv1.CommitStatuses) { m.Rows = list(31).GetRows() },
		"nil row":          func(m *margitv1.CommitStatuses) { m.Rows[1] = nil },
		"duplicate ID":     func(m *margitv1.CommitStatuses) { m.Rows[1].RequestId = m.GetRows()[0].GetRequestId() },
		"request ID":       func(m *margitv1.CommitStatuses) { m.Rows[1].RequestId = "id" },
		"reporter":         func(m *margitv1.CommitStatuses) { m.Rows[1].ReporterSubject = "ci" },
		"token ID":         func(m *margitv1.CommitStatuses) { m.Rows[1].TokenId = "" },
		"context":          func(m *margitv1.CommitStatuses) { m.Rows[1].Context = "" },
		"control":          func(m *margitv1.CommitStatuses) { m.Rows[1].Context = "ci\nbuild" },
		"native only":      func(m *margitv1.CommitStatuses) { m.Rows[1].State = "skipped" },
		"description":      func(m *margitv1.CommitStatuses) { m.Rows[1].Description = strings.Repeat("ø", 128) },
		"credentials":      func(m *margitv1.CommitStatuses) { m.Rows[1].TargetUrl = "https://ci.example/#token=secret" },
	} {
		t.Run(name, func(t *testing.T) {
			m := list(2)
			damage(m)
			if b, err := status.Encode(repoID, commit, m); b != nil || !errors.Is(err, status.ErrCorrupt) || strings.Contains(err.Error(), "secret") {
				t.Errorf("Encode: %v", err)
			}
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := status.Decode(repoID, commit, b); got != nil || !errors.Is(err, status.ErrCorrupt) || strings.Contains(err.Error(), "secret") {
				t.Errorf("Decode: %v", err)
			}
		})
	}
}

func TestInvalidText(t *testing.T) {
	m := list(1)
	m.Rows[0].Description = "desc"
	b := bytes.Replace(encode(t, m), []byte("desc"), []byte("bad\xff"), 1)
	if _, err := status.Decode(repoID, commit, b); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("invalid UTF-8 decode: %v", err)
	}
	m.Rows[0].Description = "bad\xff"
	if _, err := status.Encode(repoID, commit, m); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("invalid UTF-8 encode: %v", err)
	}
}

func TestUnknownFields(t *testing.T) {
	m := list(1)
	extra := protowire.AppendVarint(protowire.AppendTag(nil, 100, protowire.VarintType), 3)
	m.ProtoReflect().SetUnknown(extra)
	m.GetRows()[0].ProtoReflect().SetUnknown(extra)
	got, err := status.Decode(repoID, commit, encode(t, m))
	if err != nil {
		t.Fatal(err)
	}
	got.WriterToken[0]++
	got.Rows = []*margitv1.CommitStatus{list(2).GetRows()[1], got.GetRows()[0]}
	again, err := status.Decode(repoID, commit, encode(t, got))
	if err != nil || !proto.Equal(again.GetRows()[1], m.GetRows()[0]) || !bytes.Equal(again.ProtoReflect().GetUnknown(), extra) {
		t.Fatalf("rewrite lost unknown fields: %v, %v", again, err)
	}

	// An unknown field with a known number cannot override a checked value.
	m.GetRows()[0].ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), "success"))
	if _, err := status.Encode(repoID, commit, m); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("hidden state: %v", err)
	}
	b := append(encode(t, list(1)), protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), 1)...)
	if _, err := status.Decode(repoID, commit, b); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("wrong wire type: %v", err)
	}
}

func TestSize(t *testing.T) {
	const limit = 64 << 10
	m := list(1)
	tag := protowire.AppendTag(nil, 100, protowire.BytesType)
	padding := make([]byte, limit-proto.Size(m)-len(tag)-3+1) // three bytes for the length plus one byte over
	m.ProtoReflect().SetUnknown(protowire.AppendBytes(tag, padding[:len(padding)-1]))
	b := encode(t, m)
	if got, err := status.Decode(repoID, commit, b); len(b) != limit || err != nil || !proto.Equal(got, m) {
		t.Fatalf("%d bytes: %v", len(b), err)
	}
	m.ProtoReflect().SetUnknown(protowire.AppendBytes(tag, padding))
	if _, err := status.Encode(repoID, commit, m); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("oversized encode: %v", err)
	}
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := status.Decode(repoID, commit, b); !errors.Is(err, status.ErrCorrupt) {
		t.Errorf("oversized decode: %v", err)
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(encode(f, list(2)))
	f.Add([]byte{0x2a, 0x80})
	f.Add(bytes.Repeat([]byte{0x2a, 0}, 32768))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := status.Decode(repoID, commit, b)
		if err != nil {
			if got != nil || !errors.Is(err, status.ErrCorrupt) {
				t.Fatalf("Decode: %v, %v", got, err)
			}
			return
		}
		again, err := status.Decode(repoID, commit, encode(t, got))
		if err != nil || !proto.Equal(got, again) {
			t.Fatalf("round trip: %v, %v", again, err)
		}
	})
}
