package signing_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	keyA = []byte("key A")
	keyB = []byte("key B")
)

func now() time.Time { return time.Unix(1_800_000_000, 0) }

func marshal(tb testing.TB, ks proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(ks)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// withUnknownField appends field 99 to b, as a newer release would write it.
func withUnknownField(b []byte) []byte {
	b = protowire.AppendTag(b, 99, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from the future"))
}

func store(t *testing.T, s *fake.Store, b []byte) {
	t.Helper()
	if _, err := s.Put(t.Context(), signing.KeySetKey, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
}

// stored reads the key set and its raw bytes back from s.
func stored(t *testing.T, s *fake.Store) (*margitv1.KeySet, []byte, objectstore.Version) {
	t.Helper()
	o, err := s.Get(t.Context(), signing.KeySetKey, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := signing.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return ks, b, o.Version
}

func count(ks *margitv1.KeySet, k []byte) int {
	n := 0
	for _, have := range ks.GetKeys() {
		if bytes.Equal(have, k) {
			n++
		}
	}
	return n
}

func TestDecodeNotProtobuf(t *testing.T) {
	// A valid key set with a trailing byte, so only the decode error refuses it.
	if _, err := signing.Decode(append(marshal(t, &margitv1.KeySet{SchemaVersion: signing.SchemaVersion}), 0xff)); err == nil {
		t.Error("Decode accepted bytes that aren't a key set")
	}
}

func TestDecodeSchemaVersion(t *testing.T) {
	for _, v := range []uint32{0, 2} {
		_, err := signing.Decode(marshal(t, &margitv1.KeySet{SchemaVersion: v}))
		if !errors.Is(err, signing.ErrSchemaVersion) {
			t.Errorf("version %d: got %v, want ErrSchemaVersion", v, err)
		}
	}
}

func TestPublishCreates(t *testing.T) {
	s := fake.New(now)
	if _, err := signing.Publish(t.Context(), s, [][]byte{keyA, keyB}); err != nil {
		t.Fatal(err)
	}
	ks, _, _ := stored(t, s)
	if count(ks, keyA) != 1 || count(ks, keyB) != 1 {
		t.Errorf("keys = %q, want A and B once each", ks.GetKeys())
	}
	if len(ks.GetWriterToken()) != 16 {
		t.Errorf("writer token has %d bytes, want 16", len(ks.GetWriterToken()))
	}
}

func TestPublishKeepsUnknown(t *testing.T) {
	s := fake.New(now)
	unknownKey := []byte("a key of a later algorithm")
	store(t, s, withUnknownField(marshal(t, &margitv1.KeySet{SchemaVersion: 1, Keys: [][]byte{unknownKey}})))

	if _, err := signing.Publish(t.Context(), s, [][]byte{keyA}); err != nil {
		t.Fatal(err)
	}
	ks, b, _ := stored(t, s)
	if count(ks, unknownKey) != 1 || count(ks, keyA) != 1 {
		t.Errorf("keys = %q, want the unknown key and A", ks.GetKeys())
	}
	if !bytes.Contains(b, []byte("from the future")) {
		t.Error("unknown field dropped")
	}
}

func TestPublishPresentWritesNothing(t *testing.T) {
	s := fake.New(now)
	store(t, s, marshal(t, &margitv1.KeySet{SchemaVersion: 1, Keys: [][]byte{keyA, keyB}}))
	_, _, before := stored(t, s)

	if _, err := signing.Publish(t.Context(), s, [][]byte{keyB}); err != nil {
		t.Fatal(err)
	}
	if _, _, after := stored(t, s); after != before {
		t.Error("Publish rewrote a key set that already held its keys")
	}
}

func TestPublishFaults(t *testing.T) {
	tests := map[string]fake.Rule{
		"create reply lost": {Op: fake.OpPut, Cond: fake.CondCreateOnly, Times: 1, Fault: fake.DropResponse()},
		"update reply lost": {Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()},
		"update 412":        {Op: fake.OpPut, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)},
		"get fails":         {Op: fake.OpGet, Times: 2, Fault: fake.Fail(errors.New("503"))},
		"put fails":         {Op: fake.OpPut, Times: 2, Fault: fake.Fail(errors.New("503"))},
	}
	for name, rule := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(now)
			if rule.Cond == fake.CondIfMatch {
				store(t, s, marshal(t, &margitv1.KeySet{SchemaVersion: 1, Keys: [][]byte{keyA}}))
			}
			s.Add(rule)
			if _, err := signing.Publish(t.Context(), s, [][]byte{keyA, keyB}); err != nil {
				t.Fatal(err)
			}
			ks, _, _ := stored(t, s)
			if count(ks, keyA) != 1 || count(ks, keyB) != 1 {
				t.Errorf("keys = %q, want A and B once each", ks.GetKeys())
			}
		})
	}
}

func TestPublishConcurrent(t *testing.T) {
	s := fake.New(now)
	keys := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range keys {
		keys[i] = []byte{byte(i)}
		wg.Go(func() {
			if _, err := signing.Publish(t.Context(), s, [][]byte{keys[i]}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	ks, _, _ := stored(t, s)
	for _, k := range keys {
		if count(ks, k) != 1 {
			t.Errorf("key %x appears %d times, want once", k, count(ks, k))
		}
	}
}

func TestPublishSchemaVersion(t *testing.T) {
	s := fake.New(now)
	store(t, s, marshal(t, &margitv1.KeySet{SchemaVersion: 2}))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := signing.Publish(ctx, s, [][]byte{keyA})
	if !errors.Is(err, signing.ErrSchemaVersion) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want ErrSchemaVersion at once", err)
	}
}

func TestPublishGivesUpWhenContextEnds(t *testing.T) {
	s := fake.New(now)
	s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errors.New("503"))})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := signing.Publish(ctx, s, [][]byte{keyA}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want context.DeadlineExceeded", err)
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(marshal(f, &margitv1.KeySet{SchemaVersion: 1, WriterToken: make([]byte, 16), Keys: [][]byte{keyA, keyB}}))
	f.Fuzz(func(t *testing.T, b []byte) {
		ks, err := signing.Decode(b)
		if err != nil {
			return
		}
		ks2, err := signing.Decode(marshal(t, ks))
		if err != nil {
			t.Fatalf("Decode of a re-encoded key set: %v", err)
		}
		if !proto.Equal(ks, ks2) {
			t.Fatal("key set changed through Marshal and Decode")
		}
	})
}

// Publish returns only the keys its own write added, so concurrent pods
// don't both claim a key.
func TestPublishAdded(t *testing.T) {
	s := fake.New(nil)
	got, err := signing.Publish(t.Context(), s, [][]byte{keyA})
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], keyA) {
		t.Fatalf("new set: %q, %v, want key A", got, err)
	}
	got, err = signing.Publish(t.Context(), s, [][]byte{keyA, keyB})
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], keyB) {
		t.Fatalf("existing set: %q, %v, want key B", got, err)
	}
	if got, err := signing.Publish(t.Context(), s, [][]byte{keyA, keyB}); err != nil || len(got) != 0 {
		t.Errorf("nothing to add: %q, %v, want none", got, err)
	}

	// A write whose reply is lost did add key C, but the retry finds C
	// present and can't tell whose write added it.
	keyC := []byte("key C")
	s.Add(fake.Rule{Op: fake.OpPut, Key: signing.KeySetKey, Times: 1, Fault: fake.DropResponse()})
	if got, err := signing.Publish(t.Context(), s, [][]byte{keyC}); err != nil || len(got) != 0 {
		t.Errorf("lost reply: %q, %v, want none", got, err)
	}
}
