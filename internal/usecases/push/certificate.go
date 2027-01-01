package push

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// ErrCertificate hides the certificate and the reason for refusal (ADR 0139).
var ErrCertificate = errors.New("push certificate refused")

// Certificate holds the exact signed payload, its update lines and the SSH
// signature armor. The transport checks framing, limits and nonce once.
type Certificate struct {
	Payload, Updates, Signature []byte
}

// Verify checks one attempt after admission, before dropping no-op deletes.
// Only the account checked at authentication can own the signing key. The
// certificate's pusher and pushee fields supply no authority.
func (c Certificate) Verify(ctx context.Context, req Request, formats []string, owns func(context.Context, string, sshsig.Key) bool) (sshsig.Key, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if owns == nil || !authn.IsHuman(req.Principal.Subject) || !ulid.Valid(req.AccountID) || ctx.Err() != nil {
		return sshsig.Key{}, "", ErrCertificate
	}
	_, signed, ok := bytes.Cut(c.Payload, []byte("\n\n"))
	if !ok || len(signed) == 0 || !bytes.Equal(signed, c.Updates) || !bytes.Equal(signed, req.Lines) {
		return sshsig.Key{}, "", ErrCertificate
	}
	key, format, err := sshsig.VerifyPush(c.Payload, c.Signature)
	if err != nil || !slices.Contains(formats, format) || !owns(ctx, req.AccountID, key) || ctx.Err() != nil {
		return sshsig.Key{}, "", ErrCertificate
	}
	return key, format, nil
}
