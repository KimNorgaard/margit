package storageapi

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A free slot runs fn even when ctx has ended, so browse answers the ended
// timeout with 503. With every slot held, only a deadline is errBusy, and a
// client that went away is not.
func TestReadEndedContext(t *testing.T) {
	defer SetReadWait(10 * time.Second)()
	h := &handler{Config: Config{ReadSlots: make(chan struct{}, 1)}}
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for range 50 {
		ran := false
		if err := h.read(expired, func() error { ran = true; return nil }); err != nil || !ran {
			t.Fatalf("read with a free slot and an expired context = %v, ran %v, want fn to run", err, ran)
		}
	}

	h.ReadSlots <- struct{}{}
	if err := h.read(expired, func() error { return nil }); !errors.Is(err, errBusy) {
		t.Errorf("read with every slot held past the deadline = %v, want errBusy", err)
	}
	gone, stop := context.WithCancel(t.Context())
	stop()
	if err := h.read(gone, func() error { return nil }); errors.Is(err, errBusy) || !errors.Is(err, context.Canceled) {
		t.Errorf("read with every slot held after the client left = %v, want context.Canceled and not errBusy", err)
	}
}
