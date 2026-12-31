package signerkeystest_test

import (
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys/signerkeystest"
)

func TestRegister(t *testing.T) {
	_, key := signerkeystest.GenerateKey(t)
	s := signerkeystest.Register(t, fake.New(nil), fake.New(nil), key)
	for _, active := range []bool{true, false} {
		dir, err := s.Directory.Load(t.Context())
		if err != nil || dir.AllActive([]string{s.AccountID}) != active {
			t.Fatalf("want active %t, error %v", active, err)
		}
		keys, err := s.Reader.ByAccount(t.Context(), s.AccountID)
		if err != nil || len(keys) != 1 {
			t.Fatalf("got %d keys, %v", len(keys), err)
		}
		if active {
			s.Suspend(t)
		}
	}
}
