package accounts

import (
	"bytes"
	"context"
	"crypto/sha512"
	"fmt"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// CheckRecoveryCapacity returns the number of bindings in env, a signed version
// 1 directory, or ErrFull if they don't fit in version 2. It returns ErrParent
// unless env is the generation that last names, from evidence retained outside
// both buckets. It decodes the directory only after v accepted its signatures,
// and wraps an error from v.
//
// It has no Config, so it doesn't check the pin. Recovery.Publish checks the pin,
// the history and the capacity again.
func CheckRecoveryCapacity(ctx context.Context, v Verifier, env []byte, last *margitv1.AccountEpochParent) (int, error) {
	if sum := sha512.Sum384(env); !bytes.Equal(sum[:], last.GetSha384()) {
		return 0, fmt.Errorf("%w: found SHA-384 %x", ErrParent, sum)
	}

	// The digest doesn't replace this check, because a key can be revoked after
	// the evidence was recorded.
	b, err := verifyEnvelope(ctx, v, env)
	if err != nil {
		return 0, err
	}
	d, err := decodeUnpinned(b, SchemaVersion)
	if err != nil {
		return 0, err
	}

	// The evidence can have the right digest and the wrong generation.
	if err := (Recovery{Parent: last}).checkParent(Generation{Directory: d, Envelope: env}); err != nil {
		return 0, err
	}
	return len(d.GetBindings()), CheckStateCapacity(d.GetBindings())
}
