// Package signerkeys keeps the SSH keys that people sign commits and tags with,
// in the one object auth/signer-keys. See docs/adr/0104-ssh-commit-signatures.md.
package signerkeys

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	// Key is the key of the object that holds every signer key.
	Key = "auth/signer-keys"

	// SchemaVersion is the only schema version this code reads and writes.
	SchemaVersion = 1

	// MaxTitle is the longest title of a key, in characters.
	MaxTitle = 100

	// messagePrefix separates the object from other data signed with the same
	// keys.
	messagePrefix = "margit.v1.SignerKeys\x00"

	// maxKeys and maxKeysEver bound the keys of one account, without and with
	// those it removed.
	maxKeys     = 50
	maxKeysEver = 200

	// maxAddSize bounds the object after a key is added. maxSize is what a reader
	// accepts. It is larger, because removing a key makes the object grow too and
	// must always work.
	maxAddSize = 4 << 20
	maxSize    = 8 << 20
)

var (
	// ErrUnavailable means there is no object that this pod may use, so nobody
	// knows whose a key is.
	ErrUnavailable = errors.New("signerkeys: signer keys are unavailable")

	// ErrCorrupt means the object isn't valid. It comes with ErrUnavailable.
	ErrCorrupt = errors.New("signerkeys: corrupt")

	// ErrOwned means the key belongs to another account.
	ErrOwned = errors.New("signerkeys: key belongs to another account")

	// ErrLimit means the account or the object can hold no more keys.
	ErrLimit = errors.New("signerkeys: too many keys")

	// ErrNotFound means the key isn't registered.
	ErrNotFound = errors.New("signerkeys: no such key")

	// ErrExists means Initialize found an object.
	ErrExists = errors.New("signerkeys: object exists")

	// ErrUnknownOutcome means a write was sent and may have landed or may still
	// land.
	ErrUnknownOutcome = errors.New("signerkeys: outcome unknown")
)

// Signer signs the object. internal/signing implements it.
type Signer interface {
	// Sign returns one signature over msg per algorithm.
	Sign(msg []byte) ([]*margitv1.Signature, error)
}

// Verifier checks the signatures of the object. internal/signing implements it.
type Verifier interface {
	// VerifyTrusted returns an error unless sigs are exactly one valid signature
	// of msg per algorithm, both by trusted keys.
	VerifyTrusted(ctx context.Context, msg []byte, sigs []*margitv1.Signature) error
}

// Message returns the bytes that the signatures over an encoded SignerKeys cover.
func Message(keys []byte) []byte {
	return append([]byte(messagePrefix), keys...)
}

// decode returns the keys in the object b. trust decides on the encoded keys and
// their signatures before they are decoded.
func decode(b []byte, directoryID string, trust func(kb []byte, sigs []*margitv1.Signature) error) (*margitv1.SignerKeys, error) {
	signed := &margitv1.SignedSignerKeys{}
	if err := proto.Unmarshal(b, signed); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	if err := trust(signed.GetSignerKeys(), signed.GetSignatures()); err != nil {
		return nil, err
	}
	keys := &margitv1.SignerKeys{}
	if err := proto.Unmarshal(signed.GetSignerKeys(), keys); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return keys, validate(keys, directoryID)
}

func validate(keys *margitv1.SignerKeys, directoryID string) error {
	switch {
	case keys.GetSchemaVersion() != SchemaVersion:
		return fmt.Errorf("%w: schema version %d", ErrCorrupt, keys.GetSchemaVersion())
	case keys.GetDirectoryId() != directoryID:
		return fmt.Errorf("%w: of another account directory", ErrCorrupt)
	case len(keys.GetWriterToken()) != writerTokenSize || keys.GetGeneration() == 0:
		return fmt.Errorf("%w: no writer token or generation", ErrCorrupt)
	}
	seen := make(map[string]bool, len(keys.GetKeys()))
	for i, k := range keys.GetKeys() {
		fp := string(k.GetFingerprint())
		if len(fp) != sha256.Size || seen[fp] || k.GetAlgorithm() == "" || !ulid.Valid(k.GetAccountId()) || !ulid.Valid(k.GetEventId()) {
			return fmt.Errorf("%w: key %d is invalid or a duplicate", ErrCorrupt, i)
		}
		seen[fp] = true
	}
	return nil
}

const writerTokenSize = 16

// newWriterToken returns 16 random bytes.
func newWriterToken() []byte {
	b := make([]byte, writerTokenSize)
	_, _ = rand.Read(b)
	return b
}

// encode signs keys. It checks its own signatures, so an object that no pod
// would accept is never written.
func (r *Repository) encode(ctx context.Context, keys *margitv1.SignerKeys) ([]byte, error) {
	kb, err := proto.Marshal(keys)
	if err != nil {
		return nil, fmt.Errorf("signerkeys: encode: %w", err)
	}
	sigs, err := r.o.Signer.Sign(Message(kb))
	if err != nil {
		return nil, fmt.Errorf("signerkeys: sign: %w", err)
	}
	if err := r.o.Verifier.VerifyTrusted(ctx, Message(kb), sigs); err != nil {
		return nil, fmt.Errorf("signerkeys: check own signature: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedSignerKeys{SignerKeys: kb, Signatures: sigs})
	if err != nil {
		return nil, fmt.Errorf("signerkeys: encode: %w", err)
	}
	return b, nil
}

// get reads the object without looking at what it holds. If it still has the
// version known, get fails with objectstore.ErrNotModified.
func (r *Repository) get(ctx context.Context, known objectstore.Version) ([]byte, objectstore.Version, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	o, err := r.o.Store.Get(ctx, Key, known)
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", Key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, maxSize+1))
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", Key, err)
	}
	return b, o.Version, nil
}

// load returns the keys, if this pod may use them. known is as for get.
func (r *Repository) load(ctx context.Context, known objectstore.Version) (*margitv1.SignerKeys, objectstore.Version, error) {
	// A slow read may return what another one has replaced since, so only a
	// generation from before the request counts.
	highest := r.highest.Load()
	b, version, err := r.get(ctx, known)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if len(b) > maxSize {
		return nil, "", fmt.Errorf("%w: %w: over %d bytes", ErrUnavailable, ErrCorrupt, maxSize)
	}
	keys, err := decode(b, r.o.DirectoryID, func(kb []byte, sigs []*margitv1.Signature) error {
		return r.o.Verifier.VerifyTrusted(ctx, Message(kb), sigs)
	})
	if err == nil && keys.GetGeneration() < highest {
		err = fmt.Errorf("%w: generation %d, but this pod has seen %d", ErrCorrupt, keys.GetGeneration(), highest)
	}
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	r.saw(keys.GetGeneration())
	return keys, version, nil
}

func (r *Repository) saw(generation uint64) {
	for {
		old := r.highest.Load()
		if generation <= old || r.highest.CompareAndSwap(old, generation) {
			return
		}
	}
}

// find returns the key with this fingerprint, or nil.
func find(keys *margitv1.SignerKeys, f sshsig.Fingerprint) *margitv1.SignerKey {
	for _, k := range keys.GetKeys() {
		if bytes.Equal(k.GetFingerprint(), f[:]) {
			return k
		}
	}
	return nil
}
