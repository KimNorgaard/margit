package objectstoretest

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

type keyOp int

const (
	opGet keyOp = iota
	opCreate
	opReplace
	opDelete
)

// keyIn is one request on the key. version is what a replace expects, and
// body what a create or replace writes.
type keyIn struct {
	op      keyOp
	version objectstore.Version
	body    string
}

// keyState is the object, or the zero value when there is none.
type keyState struct {
	version objectstore.Version
	body    string
}

// keyOut is what a get saw or a write stored, or how the request failed.
type keyOut struct {
	keyState
	refused bool
}

// keyModel is one key with conditional writes.
var keyModel = porcupine.Model{
	Init: func() any { return keyState{} },
	Step: func(state, in, out any) (bool, any) {
		s, sok := state.(keyState)
		i, iok := in.(keyIn)
		o, ook := out.(keyOut)
		if !sok || !iok || !ook {
			return false, state
		}
		if i.op == opGet {
			if o.keyState == s {
				return true, s
			}
			return false, s
		}
		if i.op == opDelete {
			return true, keyState{}
		}
		allowed := s == keyState{}
		if i.op == opReplace {
			allowed = !allowed && s.version == i.version
		}
		switch {
		case o.refused && !allowed:
			return true, s
		case !o.refused && allowed:
			return true, o.keyState
		}
		return false, s
	},
	DescribeOperation: func(in, out any) string { return fmt.Sprintf("%+v -> %+v", in, out) },
}

// testHistory mixes creates, replaces, deletes and reads of one key from
// several clients, and checks that some order of them explains every result.
func testHistory(t *testing.T, s Store) {
	t.Helper()
	const clients, rounds = 6, 12
	start := time.Now()
	var mu sync.Mutex
	var ops []porcupine.Operation
	add := func(c int, in keyIn, out keyOut, call int64) {
		mu.Lock()
		defer mu.Unlock()
		ops = append(ops, porcupine.Operation{ClientId: c, Input: in, Output: out, Call: call, Return: time.Since(start).Nanoseconds()})
	}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			for r := range rounds {
				call := time.Since(start).Nanoseconds()
				seen, err := readKey(t, s)
				if err != nil {
					t.Errorf("get: %v", err)
					return
				}
				add(c, keyIn{op: opGet}, keyOut{keyState: seen}, call)

				call = time.Since(start).Nanoseconds()
				if (r+c)%4 == 3 {
					if err := s.Delete(t.Context(), "k"); err != nil {
						t.Errorf("delete: %v", err)
						return
					}
					add(c, keyIn{op: opDelete}, keyOut{}, call)
					continue
				}
				in := keyIn{op: opCreate, body: fmt.Sprintf("%d-%d", c, r)}
				cond := objectstore.CreateOnly()
				if seen.version != "" {
					in.op, in.version = opReplace, seen.version
					cond = objectstore.IfMatch(seen.version)
				}
				v, err := put(t, s, "k", in.body, cond)
				switch {
				case err == nil:
					add(c, in, keyOut{keyState: keyState{v, in.body}}, call)
				case errors.Is(err, objectstore.ErrPreconditionFailed):
					add(c, in, keyOut{refused: true}, call)
				default:
					t.Errorf("put: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	res, info := porcupine.CheckOperationsVerbose(keyModel, ops, time.Minute)
	if res != porcupine.Ok {
		path := t.ArtifactDir() + "/history.html"
		if err := porcupine.VisualizePath(keyModel, info, path); err == nil {
			t.Logf("history written to %s", path)
		}
		t.Fatalf("history is %s", res)
	}
}

// readKey returns the object at k, or the zero value when there is none.
func readKey(t *testing.T, s Store) (keyState, error) {
	t.Helper()
	o, err := s.Get(t.Context(), "k", "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return keyState{}, nil
	}
	if err != nil {
		return keyState{}, err
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	return keyState{o.Version, string(b)}, err
}
