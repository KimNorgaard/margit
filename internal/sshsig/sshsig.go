// Package sshsig verifies SSH signatures in the SSHSIG format, which ssh-keygen
// -Y sign writes. See docs/adr/0104-ssh-commit-signatures.md.
package sshsig

import (
	"bytes"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	// maxEnvelope bounds the decoded signature. The largest one of a supported
	// algorithm takes about 4 KiB.
	maxEnvelope = 16 << 10

	magic   = "SSHSIG"
	version = 1

	begin = "-----BEGIN SSH SIGNATURE-----\n"
	end   = "\n-----END SSH SIGNATURE-----"

	minRSABits = 2048
	maxRSABits = 8192
)

var (
	// ErrInvalid means a signature or a key is malformed, or that the signature
	// doesn't match.
	ErrInvalid = errors.New("sshsig: invalid")

	// ErrUnsupported means the key or the signature has an algorithm that margit
	// doesn't accept.
	ErrUnsupported = errors.New("sshsig: unsupported algorithm")
)

// signatureFormats maps the type of each supported key to the formats that its
// signatures may have.
var signatureFormats = map[string][]string{
	ssh.KeyAlgoED25519:        {ssh.KeyAlgoED25519},
	ssh.KeyAlgoECDSA256:       {ssh.KeyAlgoECDSA256},
	ssh.KeyAlgoECDSA384:       {ssh.KeyAlgoECDSA384},
	ssh.KeyAlgoECDSA521:       {ssh.KeyAlgoECDSA521},
	ssh.KeyAlgoRSA:            {ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512},
	ssh.KeyAlgoSKED25519:      {ssh.KeyAlgoSKED25519},
	ssh.KeyAlgoSKECDSA256:     {ssh.KeyAlgoSKECDSA256},
	ssh.KeyAlgoMLDSA44Ed25519: {ssh.KeyAlgoMLDSA44Ed25519},
}

// SupportsFormat reports whether the verifier accepts this signature format.
// A key type such as ssh-rsa need not itself be a supported signature format.
func SupportsFormat(format string) bool {
	for _, formats := range signatureFormats {
		if slices.Contains(formats, format) {
			return true
		}
	}
	return false
}

// Fingerprint is the SHA-256 digest of a public key in the SSH wire format.
type Fingerprint [sha256.Size]byte

// String returns f as ssh-keygen prints it.
func (f Fingerprint) String() string {
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(f[:])
}

// Key is a public key of a supported algorithm.
type Key struct {
	Fingerprint Fingerprint

	// Algorithm is the type of the key, such as ssh-ed25519.
	Algorithm string

	// RSABits is the modulus size for RSA keys, zero otherwise.
	RSABits int
}

// ParseKey reads a public key as in a .pub file, which is the algorithm, the key
// and optionally a comment on one line.
func ParseKey(line string) (Key, error) {
	line = strings.TrimSuffix(line, "\n")
	if strings.ContainsAny(line, "\r\n") {
		return Key{}, fmt.Errorf("%w: public key has several lines", ErrInvalid)
	}
	fields := strings.SplitN(line, " ", 3)
	if len(fields) < 2 {
		return Key{}, fmt.Errorf("%w: public key isn't an algorithm and a key", ErrInvalid)
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(fields[1])
	if err != nil {
		return Key{}, fmt.Errorf("%w: public key: %w", ErrInvalid, err)
	}
	k, _, err := parseBlob(blob)
	if err != nil {
		return Key{}, err
	}
	if k.Algorithm != fields[0] {
		return Key{}, fmt.Errorf("%w: public key has another algorithm than it says", ErrInvalid)
	}
	return k, nil
}

// parseBlob reads a key in the SSH wire format.
func parseBlob(blob []byte) (Key, ssh.PublicKey, error) {
	var head struct {
		Type string
		Rest []byte `ssh:"rest"`
	}
	if err := ssh.Unmarshal(blob, &head); err != nil {
		return Key{}, nil, fmt.Errorf("%w: public key: %w", ErrInvalid, err)
	}

	// The library also reads certificates and keys that margit doesn't accept.
	if signatureFormats[head.Type] == nil {
		return Key{}, nil, fmt.Errorf("%w: key", ErrUnsupported)
	}
	pub, err := ssh.ParsePublicKey(blob)
	if err != nil {
		return Key{}, nil, fmt.Errorf("%w: public key: %w", ErrInvalid, err)
	}

	// A second encoding of the same key would have another fingerprint.
	if !bytes.Equal(pub.Marshal(), blob) {
		return Key{}, nil, fmt.Errorf("%w: public key isn't in its canonical encoding", ErrInvalid)
	}
	k := Key{Fingerprint: sha256.Sum256(blob), Algorithm: head.Type}
	if head.Type == ssh.KeyAlgoRSA {
		bits, err := rsaBits(pub)
		if err != nil {
			return Key{}, nil, err
		}
		if bits < minRSABits || bits > maxRSABits {
			return Key{}, nil, fmt.Errorf("%w: RSA key with %d bits", ErrUnsupported, bits)
		}
		k.RSABits = bits
	}
	return k, pub, nil
}

// envelope is the SSHSIG blob after its magic.
type envelope struct {
	Version   uint32
	PublicKey []byte
	Namespace string
	Reserved  []byte
	Hash      string
	Signature []byte
}

// signed is what the key signs, after the magic.
type signed struct {
	Namespace string
	Reserved  []byte
	Hash      string
	Digest    []byte
}

// Verify checks the armored signature armor of msg in namespace and returns the
// key that made it. Whose key that is, the caller has to know. The last line of
// armor must be the end line, with or without a newline.
func Verify(armor, msg []byte, namespace string) (Key, error) {
	k, _, err := verifyWithFormat(armor, msg, namespace)
	return k, err
}

// verifyWithFormat returns the signature format separately because ssh-rsa
// keys can make both rsa-sha2-256 and rsa-sha2-512 signatures.
func verifyWithFormat(armor, msg []byte, namespace string) (Key, string, error) {
	blob, err := dearmor(armor)
	if err != nil {
		return Key{}, "", err
	}
	rest, ok := bytes.CutPrefix(blob, []byte(magic))
	if !ok {
		return Key{}, "", fmt.Errorf("%w: no SSHSIG data", ErrInvalid)
	}

	// Unmarshal refuses bytes after the last field.
	var e envelope
	if err := ssh.Unmarshal(rest, &e); err != nil {
		return Key{}, "", fmt.Errorf("%w: envelope: %w", ErrInvalid, err)
	}
	switch {
	case e.Version != version:
		return Key{}, "", fmt.Errorf("%w: envelope version %d", ErrInvalid, e.Version)
	case e.Namespace != namespace:
		return Key{}, "", fmt.Errorf("%w: another namespace", ErrInvalid)
	case len(e.Reserved) > 0:
		return Key{}, "", fmt.Errorf("%w: reserved field is set", ErrInvalid)
	}
	sum, err := digest(e.Hash, msg)
	if err != nil {
		return Key{}, "", err
	}
	k, pub, err := parseBlob(e.PublicKey)
	if err != nil {
		return Key{}, "", err
	}
	sig, err := parseSignature(k.Algorithm, e.Signature)
	if err != nil {
		return Key{}, "", err
	}

	// The library refuses a hardware key's signature without the touch flag.
	data := append([]byte(magic), ssh.Marshal(signed{Namespace: e.Namespace, Hash: e.Hash, Digest: sum})...)
	if err := pub.Verify(data, sig); err != nil {
		return Key{}, "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return k, sig.Format, nil
}

// dearmor returns the bytes between the begin and the end line.
func dearmor(armor []byte) ([]byte, error) {
	body, ok := bytes.CutPrefix(armor, []byte(begin))
	if ok {
		body, ok = bytes.CutSuffix(bytes.TrimSuffix(body, []byte("\n")), []byte(end))
	}
	if !ok {
		return nil, fmt.Errorf("%w: no begin or end line", ErrInvalid)
	}
	body = bytes.ReplaceAll(body, []byte("\n"), nil)

	// The decoder would skip carriage returns.
	if bytes.IndexByte(body, '\r') >= 0 || base64.StdEncoding.DecodedLen(len(body)) > maxEnvelope {
		return nil, fmt.Errorf("%w: envelope is too large or has a carriage return", ErrInvalid)
	}
	blob := make([]byte, base64.StdEncoding.DecodedLen(len(body)))
	n, err := base64.StdEncoding.Strict().Decode(blob, body)
	if err != nil {
		return nil, fmt.Errorf("%w: envelope: %w", ErrInvalid, err)
	}
	return blob[:n], nil
}

func digest(hash string, msg []byte) ([]byte, error) {
	switch hash {
	case "sha256":
		d := sha256.Sum256(msg)
		return d[:], nil
	case "sha512":
		d := sha512.Sum512(msg)
		return d[:], nil
	}
	return nil, fmt.Errorf("%w: unknown hash", ErrInvalid)
}

// parseSignature reads the signature of a key of type algorithm.
func parseSignature(algorithm string, b []byte) (*ssh.Signature, error) {
	sig := &ssh.Signature{}
	if err := ssh.Unmarshal(b, sig); err != nil {
		return nil, fmt.Errorf("%w: signature: %w", ErrInvalid, err)
	}
	if !slices.Contains(signatureFormats[algorithm], sig.Format) {
		if algorithm == ssh.KeyAlgoRSA && sig.Format == ssh.KeyAlgoRSA {
			return nil, fmt.Errorf("%w: RSA signature with SHA-1", ErrUnsupported)
		}
		return nil, fmt.Errorf("%w: signature of another algorithm than the key", ErrInvalid)
	}

	// Only hardware keys add fields, and the library checks theirs.
	if len(sig.Rest) > 0 && !strings.HasPrefix(algorithm, "sk-") {
		return nil, fmt.Errorf("%w: bytes after the signature", ErrInvalid)
	}
	return sig, nil
}

// rsaBits returns the size of an RSA key's modulus.
func rsaBits(pub ssh.PublicKey) (int, error) {
	if c, ok := pub.(ssh.CryptoPublicKey); ok {
		if k, ok := c.CryptoPublicKey().(*rsa.PublicKey); ok {
			return k.N.BitLen(), nil
		}
	}
	return 0, fmt.Errorf("%w: not an RSA key", ErrInvalid)
}
