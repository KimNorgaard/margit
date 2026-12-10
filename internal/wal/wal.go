// Package wal encodes and decodes WAL entries.
// See docs/adr/0008-protobuf-formats.md.
package wal

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Encode encodes e and wraps it in a SignedEntry with no signatures.
func Encode(e *margitv1.Entry) ([]byte, error) {
	eb, err := proto.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("wal: encode entry: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: eb})
	if err != nil {
		return nil, fmt.Errorf("wal: encode signed entry: %w", err)
	}
	return b, nil
}

// Decode decodes a SignedEntry and the Entry inside it.
// The SignedEntry is returned too, because signatures cover its exact entry
// bytes. An entry whose body type this code doesn't know has no body, and
// callers skip it.
func Decode(b []byte) (*margitv1.SignedEntry, *margitv1.Entry, error) {
	se := &margitv1.SignedEntry{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, nil, fmt.Errorf("wal: decode signed entry: %w", err)
	}
	e := &margitv1.Entry{}
	if err := proto.Unmarshal(se.GetEntry(), e); err != nil {
		return nil, nil, fmt.Errorf("wal: decode entry: %w", err)
	}
	return se, e, nil
}
