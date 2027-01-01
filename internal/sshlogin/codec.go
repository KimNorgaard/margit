package sshlogin

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// MaxSize includes the registry, both signatures and their framing.
	MaxSize = 4 << 20

	maxSignatureSize = 5 << 10
	messagePrefix    = "margit.v1.SSHLoginKeys\x00"
)

// A verified payload we cannot decode may be from a newer release.
// Restore cannot treat it like a damaged object.
var errUnsupported = fmt.Errorf("%w: unsupported registry format", ErrCorrupt)

// Encode validates and signs the registry and checks the new signatures
// against the same trust list that a reader uses.
func Encode(ctx context.Context, s *signing.Signer, v *signing.Verifier, directoryID string, registry *margitv1.SSHLoginKeys) ([]byte, error) {
	if err := Validate(directoryID, registry); err != nil {
		return nil, err
	}
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(registry)
	if err != nil {
		return nil, ErrCorrupt
	}
	msg := append([]byte(messagePrefix), payload...)
	sigs, err := s.Sign(msg)
	if err != nil {
		return nil, fmt.Errorf("sshlogin: sign registry: %w", err)
	}
	if err := v.VerifyTrusted(ctx, msg, sigs); err != nil {
		return nil, fmt.Errorf("sshlogin: check own signatures: %w", err)
	}
	env := &margitv1.SignedSSHLoginKeys{SshLoginKeys: payload, Signatures: sigs}
	if proto.Size(env) > MaxSize || proto.Size(sigs[0]) > maxSignatureSize || proto.Size(sigs[1]) > maxSignatureSize {
		return nil, ErrCorrupt
	}
	out, err := proto.Marshal(env)
	if err != nil {
		return nil, ErrCorrupt
	}
	return out, nil
}

// Decode checks the signatures before decoding the registry. A failed key
// set read stays distinct from a bad signature or a corrupt payload.
func Decode(ctx context.Context, v *signing.Verifier, directoryID string, b []byte) (*margitv1.SSHLoginKeys, error) {
	payload, sigs, err := envelope(b)
	if err != nil && !errors.Is(err, errUnsupported) {
		return nil, err
	}
	if err := v.VerifyTrusted(ctx, append([]byte(messagePrefix), payload...), sigs); err != nil {
		// The verifier can name an untrusted key ID supplied by the bucket.
		if errors.Is(err, signing.ErrSignature) {
			return nil, signing.ErrSignature
		}
		return nil, fmt.Errorf("sshlogin: verify registry: %w", err)
	}
	if err != nil {
		return nil, err
	}
	keys, err := decodeRegistry(directoryID, payload)
	if err != nil {
		return nil, errUnsupported
	}
	return keys, nil
}

// An unauthenticated envelope could hold millions of empty signatures.
// Split the fields before asking protobuf to allocate any of them.
// With unknown fields, return the payload and signatures for verification
// only. A damaged tag alone cannot prove this is a newer registry.
func envelope(b []byte) ([]byte, []*margitv1.Signature, error) {
	if len(b) > MaxSize {
		return nil, nil, ErrCorrupt
	}
	var payload []byte
	var unknown bool
	sigs := make([]*margitv1.Signature, 0, 2)
	for len(b) > 0 {
		num, typ, tag := protowire.ConsumeTag(b)
		if tag >= 0 && num > 2 {
			n := protowire.ConsumeFieldValue(num, typ, b[tag:])
			if n < 0 {
				return nil, nil, ErrCorrupt
			}
			unknown = true
			b = b[tag+n:]
			continue
		}
		if tag < 0 || typ != protowire.BytesType {
			return nil, nil, ErrCorrupt
		}
		value, n := protowire.ConsumeBytes(b[tag:])
		if n < 0 || len(value) == 0 {
			return nil, nil, ErrCorrupt
		}
		switch {
		case num == 1 && payload == nil:
			payload = value
		case num == 2 && len(sigs) < 2 && len(value) <= maxSignatureSize:
			sig := new(margitv1.Signature)
			if proto.Unmarshal(value, sig) != nil {
				return nil, nil, ErrCorrupt
			}
			if len(sig.ProtoReflect().GetUnknown()) != 0 {
				unknown = true
			}
			sigs = append(sigs, sig)
		default:
			return nil, nil, ErrCorrupt
		}
		b = b[tag+n:]
	}
	if payload == nil || len(sigs) != 2 {
		return nil, nil, ErrCorrupt
	}
	if unknown {
		return payload, sigs, errUnsupported
	}
	return payload, sigs, nil
}

func decodeRegistry(directoryID string, payload []byte) (*margitv1.SSHLoginKeys, error) {
	// Decode one bounded field at a time. Reject an invalid key before
	// allocating another list of scopes, even for an authenticated payload.
	r := new(margitv1.SSHLoginKeys)
	merge := proto.UnmarshalOptions{Merge: true, RecursionLimit: 5}
	// All five header fields are required. Field 6 repeats once per key.
	const keysField = 6
	b := payload
	for i := 1; len(b) > 0; i++ {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 || n > 4<<10 || int(num) != min(i, keysField) || len(r.GetKeys()) >= maxKeys {
			return nil, ErrCorrupt
		}
		if merge.Unmarshal(b[:n], r) != nil || len(r.ProtoReflect().GetUnknown()) != 0 {
			return nil, ErrCorrupt
		}
		if num == keysField && (typ != protowire.BytesType || !validKey(r.GetKeys()[len(r.GetKeys())-1])) {
			return nil, ErrCorrupt
		}
		b = b[n:]
	}
	if err := Validate(directoryID, r); err != nil {
		return nil, err
	}
	// In particular, refuse duplicate fields and integers that narrowed
	// during decoding. This comparison never supplies bytes to the verifier.
	canonical, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
	if err != nil || !bytes.Equal(canonical, payload) {
		return nil, ErrCorrupt
	}
	return r, nil
}
