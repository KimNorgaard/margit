package faultproxy

import "testing"

func FuzzTemporaryFailure(f *testing.F) {
	f.Add([]byte("a"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 3 {
			t.Fatal("temporary failing target")
		}
	})
}
