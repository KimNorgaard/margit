package smarthttp

import (
	"bytes"
	"testing"
)

func TestCappedStderr(t *testing.T) {
	var c capped
	p := bytes.Repeat([]byte("x"), 40<<10)
	for range 3 {
		if n, err := c.Write(p); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if c.Len() != maxStderr {
		t.Fatalf("kept %d bytes, want %d", c.Len(), maxStderr)
	}
}
