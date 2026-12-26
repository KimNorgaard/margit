// Package wal encodes, signs, verifies and decodes WAL entries.
// See docs/adr/0008-protobuf-formats.md and docs/adr/0012-signing.md.
package wal

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Signer signs WAL entries. internal/signing implements it.
type Signer interface {
	// Sign returns one signature over msg per algorithm.
	Sign(msg []byte) ([]*margitv1.Signature, error)
}

// Verifier checks the signatures of WAL entries. internal/signing implements
// it.
type Verifier interface {
	// Verify returns an error unless sigs prove that trusted keys signed msg.
	// scope names what a revoked key's endorsement must cover.
	Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error
}

// messagePrefix separates signed WAL entries from other data signed with the
// same keys.
const messagePrefix = "margit.v1.Entry\x00"

// Message returns the bytes the signatures over entry cover.
func Message(entry []byte) []byte {
	return append([]byte(messagePrefix), entry...)
}

// Encode encodes e, signs it with s and wraps both in a SignedEntry. It refuses
// an EnableReview body that Decode would refuse, and an entry whose unknown fields
// add, remove or change such a body.
func Encode(e *margitv1.Entry, s Signer) ([]byte, error) {
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	eb, err := proto.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}

	// Unknown fields are encoded last, so they can replace the checked body.
	if b := e.GetEnableReview(); b != nil || len(e.ProtoReflect().GetUnknown()) > 0 {
		got := &margitv1.Entry{}
		if err := proto.Unmarshal(eb, got); err != nil {
			return nil, fmt.Errorf("wal: encode entry: %w", err)
		}
		signed := got.GetEnableReview()
		if (signed == nil) != (b == nil) || signed.GetMarker() != b.GetMarker() {
			return nil, errors.New("wal: encode entry: enable review: unknown fields replace the body")
		}
	}

	sigs, err := s.Sign(Message(eb))
	if err != nil {
		return nil, fmt.Errorf("wal: sign entry: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb, Signatures: sigs})
	if err != nil {
		return nil, fmt.Errorf("wal: encode signed entry: %w", err)
	}
	return b, nil
}

// Decode decodes a SignedEntry and the Entry inside it, without checking the
// signatures. Read checks them.
// The SignedEntry is returned too, because signatures cover its exact entry
// bytes. An entry whose body type this code doesn't know has no body, and
// callers skip it.
func Decode(b []byte) (*margitv1.SignedEntry, *margitv1.Entry, error) {
	se, err := decodeSigned(b)
	if err != nil {
		return nil, nil, err
	}
	e, err := decodeEntry(se)
	if err != nil {
		return nil, nil, err
	}
	return se, e, nil
}

func decodeSigned(b []byte) (*margitv1.SignedEntry, error) {
	se := &margitv1.SignedEntry{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, fmt.Errorf("%w: decode signed entry: %w", ErrCorrupt, err)
	}
	return se, nil
}

func decodeEntry(se *margitv1.SignedEntry) (*margitv1.Entry, error) {
	e := &margitv1.Entry{}
	if err := proto.Unmarshal(se.GetEntry(), e); err != nil {
		return nil, fmt.Errorf("%w: decode entry: %w", ErrCorrupt, err)
	}
	if err := checkBody(e); err != nil {
		return nil, fmt.Errorf("%w: decode entry: %w", ErrCorrupt, err)
	}
	return e, nil
}

// checkBody returns an error if e enables review with a marker that no manifest
// may have. It accepts every other body, unknown ones included.
func checkBody(e *margitv1.Entry) error {
	b, ok := e.GetBody().(*margitv1.Entry_EnableReview)
	if !ok {
		return nil
	}
	if b == nil {
		return errors.New("enable review: nil body")
	}
	if err := manifest.CheckMarker(b.EnableReview.GetMarker()); err != nil {
		return fmt.Errorf("enable review: %w", err)
	}
	return nil
}
