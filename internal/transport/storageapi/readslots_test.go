package storageapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// A browse takes a read slot. With every slot held it waits, then gets 429
// with Retry-After, and it succeeds once a slot is free.
func TestBrowseTakesReadSlot(t *testing.T) {
	defer storageapi.SetReadWait(200 * time.Millisecond)()
	reads := make(chan struct{}, 1)
	b := newBrowseEnvWith(t, func(c *storageapi.Config) { c.ReadSlots = reads })
	const path = "/-/api/v1/repos/acme/app/tree"

	reads <- struct{}{}
	r := b.do("GET", path, "appreader", "")
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "10" || !r.close {
		t.Fatalf("browse with every slot held = %d, Retry-After %q, close %v, want 429, 10 and a closed connection: %s",
			r.status, r.header.Get("Retry-After"), r.close, r.body)
	}
	var e storageapiv1.Error
	if err := json.Unmarshal(r.body, &e); err != nil || e.Message == "" {
		t.Fatalf("429 body %s isn't an error: %v", r.body, err)
	}

	defer storageapi.SetReadWait(10 * time.Second)()
	done := make(chan int, 1)
	go func() { done <- b.do("GET", path, "appreader", "").status }()
	select {
	case s := <-done:
		t.Fatalf("browse finished with %d while every slot was held", s)
	case <-time.After(300 * time.Millisecond):
	}
	<-reads
	if s := <-done; s != http.StatusOK {
		t.Fatalf("browse after a slot freed = %d, want 200", s)
	}
	if n := len(reads); n != 0 {
		t.Fatalf("%d read slots held after the browse finished", n)
	}
}

func TestNewWithoutReadSlots(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New without read slots didn't panic")
		}
	}()
	storageapi.New(storageapi.Config{})
}
