package main

import (
	"errors"
	"fmt"
	"slices"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
)

// maxForgeClients bounds the forge client file. It is the most a Kubernetes
// Secret or ConfigMap holds.
const maxForgeClients = 1 << 20

var errForgeClientSecretReused = errors.New("-forge-clients-file: the secrets of forge clients must differ from the session secrets, the reviewer secrets and the OIDC client secret")

// loadForgeClients returns the clients in the file at path, or nil without a
// path.
func loadForgeClients(path string) (*forgeclient.Clients, error) {
	if path == "" {
		return nil, nil
	}
	b, err := readSmallFile("-forge-clients-file", path, maxForgeClients)
	if err != nil {
		return nil, err
	}
	c, err := forgeclient.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("-forge-clients-file: %w", err)
	}
	return c, nil
}

// Authentication and automatic version grants must use the same client file.
func setForgeClients(c *storageapi.Config, clients *forgeclient.Clients) {
	c.ForgeClients = clients
	c.AutomaticVersions = clients.AutomaticVersions
}

// checkForgeClients refuses clients that share a secret with another purpose,
// because no other secret may open the review routes. It runs after f has read
// its secrets.
func (f *authSetup) checkForgeClients(c *forgeclient.Clients) error {
	secrets := slices.Concat(f.sessionSecrets, f.reviewerSecrets, [][]byte{[]byte(f.secret)})

	// The OIDC client secret is free text, so it can also be the encoded form.
	if s, err := oidc.ParseSessionSecret(f.secret); err == nil {
		secrets = append(secrets, s)
	}
	if slices.ContainsFunc(secrets, c.UsesSecret) {
		return errForgeClientSecretReused
	}
	return nil
}
