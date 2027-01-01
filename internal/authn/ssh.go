package authn

import "context"

// SSHAuthenticator resolves a verified login key at sign-in and again for each
// command. The two reads have separate slots. Algorithm is the public key type
// (ssh-rsa for either RSA SHA-2 signature) and fingerprint is SHA-256 of the
// canonical SSH wire key. Each successful check returns the current grant and
// its checked account ID. Neither method permits anonymous access.
type SSHAuthenticator interface {
	// AuthenticateSSH checks the key after the client proves possession.
	AuthenticateSSH(ctx context.Context, algorithm string, fingerprint [32]byte) (Principal, string, error)
	// SSHCommand checks current ownership and access on an open connection.
	SSHCommand(ctx context.Context, algorithm string, fingerprint [32]byte) (Principal, string, error)
}
