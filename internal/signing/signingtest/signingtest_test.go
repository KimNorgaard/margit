package signingtest_test

import (
	"bytes"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
)

// Coverage is counted per package, so the helpers need a test of their own.
func TestSignVerify(t *testing.T) {
	msg := []byte("entry")
	sigs, err := signingtest.Signer().Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	v := signingtest.Verifier(t, fake.New(nil))
	if err := v.Verify(t.Context(), "scope", msg, sigs); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if err := v.Verify(t.Context(), "scope", []byte("other"), sigs); err == nil {
		t.Fatal("Verify accepted a signature over another message")
	}
}

func TestNewSigner(t *testing.T) {
	a, b := signingtest.NewSigner(t), signingtest.NewSigner(t)
	if bytes.Equal(a.PublicKeys()[0], b.PublicKeys()[0]) {
		t.Fatal("two signers share a key")
	}
}
