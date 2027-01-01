// Package sshlogin checks proofs of possession for SSH login keys.
// See docs/adr/0135-ssh-login-grants.md and docs/adr/0136-ssh-git-sessions.md.
package sshlogin

import (
	"errors"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/origin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// ErrProof covers all refusals without echoing any part of the proof or key.
var ErrProof = errors.New("sshlogin: invalid login key or proof")

// VerifyProof checks a registration proof for this storage origin and account.
// signatures lists the signature formats enabled for SSH user authentication.
func VerifyProof(server, accountID, publicKey, proof string, signatures []string) (sshsig.Key, error) {
	// Both fields come from the same 64 KiB form.
	const limit = 64 << 10
	if len(publicKey) > limit || len(proof) > limit-len(publicKey) || !ulid.Valid(accountID) {
		return sshsig.Key{}, ErrProof
	}
	// Browsers submit pasted line breaks as CRLF.
	publicKey = strings.ReplaceAll(publicKey, "\r\n", "\n")
	proof = strings.ReplaceAll(proof, "\r\n", "\n")
	o, err := origin.Parse(server)
	if err != nil {
		return sshsig.Key{}, ErrProof
	}
	key, err := sshsig.ParseKey(publicKey)
	if err != nil || !Enabled(key, signatures) {
		return sshsig.Key{}, ErrProof
	}
	msg := []byte("margit-ssh-login-v1\n" + o.String() + "\n" + accountID + "\n")
	by, err := sshsig.Verify([]byte(proof), msg, "margit-ssh-login")
	if err != nil || by != key {
		return sshsig.Key{}, ErrProof
	}
	return key, nil
}

// Enabled checks a key again when a different pod confirms its addition.
func Enabled(key sshsig.Key, signatures []string) bool {
	supported := ssh.SupportedAlgorithms().PublicKeyAuths
	var match bool
	for _, format := range signatures {
		if !slices.Contains(supported, format) {
			return false
		}
		switch format {
		case ssh.KeyAlgoED25519, ssh.KeyAlgoMLDSA44Ed25519:
			match = match || key.Algorithm == format
		case ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512:
			// Either RSA session format permits both SHA-2 proofs.
			match = match || key.Algorithm == ssh.KeyAlgoRSA && (key.RSABits == 3072 || key.RSABits == 4096)
		default:
			return false
		}
	}
	return match
}
