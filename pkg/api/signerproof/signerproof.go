// Package signerproof holds the text that a person signs with a new SSH signer
// key, to prove to one margit server that they hold it. See
// docs/adr/0104-ssh-commit-signatures.md.
package signerproof

import (
	"errors"
	"net/url"
	"strings"
)

// Namespace is the SSHSIG namespace of a proof.
const Namespace = "margit-signer-key"

// ErrServer means a URL doesn't name only a server.
var ErrServer = errors.New("signerproof: not a server URL")

// Message returns the text to sign for the account on the server at the URL
// server, which holds only a scheme, a host and optionally a port. The person
// signs it exactly as it is.
func Message(server, accountID string) ([]byte, error) {
	u, err := url.Parse(server)
	if err != nil || u.Scheme == "" || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrServer
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); p == "" || u.Scheme == "https" && p == "443" || u.Scheme == "http" && p == "80" {
		host = strings.TrimSuffix(strings.TrimSuffix(host, p), ":")
	}
	return []byte("margit-signer-key-v1\n" + u.Scheme + "://" + host + "\n" + accountID + "\n"), nil
}
