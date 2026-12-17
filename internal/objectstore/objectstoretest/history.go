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

// keyState is the object at a key, or the zero value when there is none.
type keyState struct {
	version objectstore.Version
	body    string
}

// keyIn is a read, or a write that expects the version in ifMatch. An empty
// ifMatch is create-only.
type keyIn struct {
	read    bool
	ifMatch objectstore.Version
	body    string
}

// keyOut is what a read saw or a write stored, or that the store refused it.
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
		if i.read {
			return o.keyState == s, s
		}
		if o.refused {
			// S3 may answer 409 to a write that only raced another one, so a
			// refusal says nothing about the state.
			return true, s
		}
		// Without an object the version is empty, which create-only expects.
		return s.version == i.ifMatch && o.version != "" && o.version != s.version, o.keyState
	},
	DescribeOperation: func(in, out any) string { return fmt.Sprintf("%+v -> %+v", in, out) },
}

// testHistory has several clients read, create and replace the same key at
// once, and checks that one order of the requests explains every reply.
// Deletes are left out, because margit only deletes keys that nobody writes.
func testHistory(t *testing.T, s Store) {
	t.Helper()
	const keys, clients, rounds = 8, 6, 6
	for k := range keys {
		checkHistory(t, runHistory(t, s, fmt.Sprintf("k%d", k), clients, rounds))
	}
}

func runHistory(t *testing.T, s Store, key string, clients, rounds int) []porcupine.Operation {
	t.Helper()
	start := time.Now()
	var mu sync.Mutex
	var ops []porcupine.Operation
	// do times one request.
	do := func(c int, in keyIn, request func() (keyOut, error)) (keyOut, bool) {
		call := time.Since(start).Nanoseconds()
		out, err := request()
		ret := time.Since(start).Nanoseconds()
		if err != nil {
			t.Errorf("%+v: %v", in, err)
			return out, false
		}
		mu.Lock()
		defer mu.Unlock()
		ops = append(ops, porcupine.Operation{ClientId: c, Input: in, Output: out, Call: call, Return: ret})
		return out, true
	}
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			for r := range rounds {
				seen, ok := do(c, keyIn{read: true}, func() (keyOut, error) { return readKey(t, s, key) })
				if !ok {
					return
				}
				in := keyIn{ifMatch: seen.version, body: fmt.Sprintf("%d-%d", c, r)}
				// Some clients try to create the key although it exists.
				if (c+r)%3 == 0 {
					in.ifMatch = ""
				}
				if _, ok := do(c, in, func() (keyOut, error) { return writeKey(t, s, key, in) }); !ok {
					return
				}
			}
		})
	}
	wg.Wait()
	do(clients, keyIn{read: true}, func() (keyOut, error) { return readKey(t, s, key) })
	return ops
}

func checkHistory(t *testing.T, ops []porcupine.Operation) {
	t.Helper()
	res, info := porcupine.CheckOperationsVerbose(keyModel, ops, time.Minute)
	if res == porcupine.Ok {
		return
	}
	// Kept with go test -artifacts.
	path := t.ArtifactDir() + "/history.html"
	if err := porcupine.VisualizePath(keyModel, info, path); err == nil {
		t.Logf("history written to %s", path)
	}
	t.Fatalf("history is %s", res)
}

func readKey(t *testing.T, s Store, key string) (keyOut, error) {
	t.Helper()
	o, err := s.Get(t.Context(), key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return keyOut{}, nil
	}
	if err != nil {
		return keyOut{}, err
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	return keyOut{keyState: keyState{o.Version, string(b)}}, err
}

func writeKey(t *testing.T, s Store, key string, in keyIn) (keyOut, error) {
	t.Helper()
	cond := objectstore.CreateOnly()
	if in.ifMatch != "" {
		cond = objectstore.IfMatch(in.ifMatch)
	}
	v, err := put(t, s, key, in.body, cond)
	if errors.Is(err, objectstore.ErrPreconditionFailed) {
		return keyOut{refused: true}, nil
	}
	return keyOut{keyState: keyState{v, in.body}}, err
}
