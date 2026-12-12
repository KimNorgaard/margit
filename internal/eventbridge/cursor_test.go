package eventbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const repoID = "01JF8Z5Y6Q3W2V1T0S9R8P7N6M"

func storedCursor(t *testing.T, s objectstore.Getter) (*margitv1.Cursor, objectstore.Version) {
	t.Helper()
	c, v, err := readCursor(t.Context(), s, repoID)
	if err != nil {
		t.Fatal(err)
	}
	return c, v
}

func TestAdvance(t *testing.T) {
	s := fake.New(nil)
	if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 0, "flux": 3}); err != nil {
		t.Fatal(err)
	}
	c, v := storedCursor(t, s)
	if want := map[string]uint64{"tekton": 0, "flux": 3}; !maps.Equal(c.GetDelivered(), want) {
		t.Fatalf("delivered = %v, want %v, with a start value of 0 recorded", c.GetDelivered(), want)
	}

	// A lower or equal value writes nothing.
	if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 0, "flux": 2}); err != nil {
		t.Fatal(err)
	}
	if _, v2 := storedCursor(t, s); v2 != v {
		t.Fatal("advance to lower values wrote the cursor")
	}

	got, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 5, "flux": 1})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{"tekton": 5, "flux": 3}
	if c, _ := storedCursor(t, s); !maps.Equal(c.GetDelivered(), want) || !maps.Equal(got.GetDelivered(), want) {
		t.Fatalf("delivered = %v, returned %v, want %v", c.GetDelivered(), got.GetDelivered(), want)
	}
}

func TestAdvanceFaults(t *testing.T) {
	for name, f := range map[string]fake.Fault{
		"dropped reply":   fake.DropResponse(),
		"own 412":         fake.FailAfter(objectstore.ErrPreconditionFailed),
		"not applied 5xx": fake.Fail(objectstore.ErrUnknownOutcome),
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: f})
			if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 4}); err != nil {
				t.Fatal(err)
			}
			s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: f})
			if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 7}); err != nil {
				t.Fatal(err)
			}
			if c, _ := storedCursor(t, s); c.GetDelivered()["tekton"] != 7 {
				t.Fatalf("delivered = %v, want tekton at 7", c.GetDelivered())
			}
		})
	}
}

// TestAdvanceConcurrent advances one cursor from many writers with lost
// replies and 412s, and checks that no value ends lower than one a writer
// was told was written.
func TestAdvanceConcurrent(t *testing.T) {
	s := fake.New(nil)
	faults := []fake.Fault{
		fake.DropResponse(),
		fake.FailAfter(objectstore.ErrPreconditionFailed),
		fake.Fail(objectstore.ErrUnknownOutcome),
		fake.DelayReply(5 * time.Millisecond),
	}
	for i := range 100 {
		s.Add(fake.Rule{Op: fake.OpPut, Skip: 1, Times: 1, Fault: faults[i%len(faults)]})
	}
	var (
		mu   sync.Mutex
		want = map[string]uint64{}
		wg   sync.WaitGroup
	)
	for w := range 8 {
		wg.Go(func() {
			for i := range uint64(20) {
				name := fmt.Sprintf("hook-%d", (w+int(i))%3)
				seq := uint64(w)*100 + i
				if _, err := advance(t.Context(), s, repoID, map[string]uint64{name: seq}); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				want[name] = max(want[name], seq)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	c, _ := storedCursor(t, s)
	if !maps.Equal(c.GetDelivered(), want) {
		t.Fatalf("delivered = %v, want %v", c.GetDelivered(), want)
	}
}

func TestAdvanceSchemaVersion(t *testing.T) {
	s := fake.New(nil)
	b, err := proto.Marshal(&margitv1.Cursor{SchemaVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), CursorKey(repoID), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 1}); !errors.Is(err, ErrCursorSchemaVersion) {
		t.Fatalf("advance = %v, want ErrCursorSchemaVersion", err)
	}
}

func cursorUnknownField() []byte {
	return protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), "future")
}

func TestAdvanceKeepsUnknownFields(t *testing.T) {
	s := fake.New(nil)
	b, err := proto.Marshal(&margitv1.Cursor{SchemaVersion: CursorSchemaVersion})
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, cursorUnknownField()...)
	if _, err := s.Put(t.Context(), CursorKey(repoID), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 1}); err != nil {
		t.Fatal(err)
	}
	c, _ := storedCursor(t, s)
	out, err := proto.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, cursorUnknownField()) {
		t.Fatal("advance dropped an unknown field")
	}
}

func TestAdvanceGivesUp(t *testing.T) {
	s := fake.New(nil)
	s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errors.New("store down"))})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := advance(ctx, s, repoID, map[string]uint64{"tekton": 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("advance = %v, want DeadlineExceeded", err)
	}
}

func FuzzDecodeCursor(f *testing.F) {
	b, err := proto.Marshal(&margitv1.Cursor{SchemaVersion: CursorSchemaVersion, WriterToken: []byte("t"), Delivered: map[string]uint64{"a": 1}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, cursorUnknownField()...))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := DecodeCursor(b)
		if err != nil {
			return
		}
		if c.GetSchemaVersion() != CursorSchemaVersion {
			t.Fatalf("DecodeCursor accepted schema version %d", c.GetSchemaVersion())
		}
	})
}

func TestAdvancePerRepository(t *testing.T) {
	s := fake.New(nil)
	const other = "01JF8Z5Y6Q3W2V1T0S9R8P7N6N"
	if _, err := advance(t.Context(), s, other, map[string]uint64{"tekton": 9}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readCursor(t.Context(), s, repoID); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("cursor of an untouched repository: %v, want ErrNotFound", err)
	}
	if c, _, err := readCursor(t.Context(), s, other); err != nil || c.GetDelivered()["tekton"] != 9 {
		t.Fatalf("cursor of %s = %v, %v", other, c.GetDelivered(), err)
	}
}

func TestStartKeepsRecordedValues(t *testing.T) {
	s := fake.New(nil)
	if _, err := advance(t.Context(), s, repoID, map[string]uint64{"tekton": 1}); err != nil {
		t.Fatal(err)
	}
	c, err := start(t.Context(), s, repoID, map[string]uint64{"tekton": 2, "flux": 2})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{"tekton": 1, "flux": 2}
	if stored, _ := storedCursor(t, s); !maps.Equal(stored.GetDelivered(), want) || !maps.Equal(c.GetDelivered(), want) {
		t.Fatalf("delivered = %v, returned %v, want %v", stored.GetDelivered(), c.GetDelivered(), want)
	}
}
