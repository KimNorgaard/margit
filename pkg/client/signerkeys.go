package client

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const signerKeysPath = "/-/api/v1/signer-keys"

// ListSignerKeys returns the caller's SSH signer keys, removed ones included.
func (c *Client) ListSignerKeys(ctx context.Context) (*storageapiv1.SignerKeyList, error) {
	out := &storageapiv1.SignerKeyList{}
	_, err := c.do(ctx, http.MethodGet, signerKeysPath, nil, out)
	return out, err
}

// AddSignerKey adds an SSH signer key to the caller's account. It succeeds also if
// the caller already has the key.
func (c *Client) AddSignerKey(ctx context.Context, req storageapiv1.AddSignerKeyRequest) (*storageapiv1.SignerKey, error) {
	out := &storageapiv1.SignerKey{}
	_, err := c.do(ctx, http.MethodPost, signerKeysPath, req, out)
	return out, err
}

// RemoveSignerKey removes the key with this fingerprint, as ssh-keygen prints it.
// Only a host administrator can remove the key of someone else.
func (c *Client) RemoveSignerKey(ctx context.Context, fingerprint string) (*storageapiv1.SignerKey, error) {
	digest, ok := strings.CutPrefix(fingerprint, "SHA256:")
	b, err := base64.RawStdEncoding.DecodeString(digest)
	if !ok || err != nil || len(b) != 32 {
		return nil, fmt.Errorf("%w: a fingerprint is SHA256: and 43 characters", ErrName)
	}
	out := &storageapiv1.SignerKey{}
	_, err = c.do(ctx, http.MethodDelete, signerKeysPath+"/"+base64.RawURLEncoding.EncodeToString(b), nil, out)
	return out, err
}
