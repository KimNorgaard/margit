package tracingtest

import (
	"bytes"
	"testing"
)

func TestCollector(t *testing.T) {
	r, next := Collector(t)
	for _, name := range []string{"git.upload-pack", "cache.wait"} {
		tr := r.Start("fetch")
		tr.Step(name).End()
		tr.End("ok", false)
		if !bytes.Contains(next(), []byte(name)) {
			t.Fatalf("missing step %s", name)
		}
	}
}
