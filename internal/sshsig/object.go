package sshsig

import (
	"bytes"
	"errors"
	"fmt"
)

// gitNamespace is the namespace Git uses for commits, tags and push certificates.
const gitNamespace = "git"

// ErrUnsigned means a git object has no signature.
var ErrUnsigned = errors.New("sshsig: not signed")

// signatureLines begin the signatures that git knows, SSH first.
var signatureLines = [][]byte{
	[]byte("-----BEGIN SSH SIGNATURE-----"),
	[]byte("-----BEGIN PGP SIGNATURE-----"),
	[]byte("-----BEGIN PGP MESSAGE-----"),
	[]byte("-----BEGIN SIGNED MESSAGE-----"),
}

// VerifyPush checks an SSH push certificate over the exact bytes preceding
// its signature armor. It returns the signing key and actual signature format.
func VerifyPush(payload, armor []byte) (Key, string, error) {
	return verifyWithFormat(armor, payload, gitNamespace)
}

// VerifyCommit checks the signature in the bytes of a git commit and returns the
// signing key and signature format. It returns an empty format on ErrUnsigned,
// ErrInvalid or ErrUnsupported.
func VerifyCommit(commit []byte) (Key, string, error) {
	var (
		sig, signed []byte
		signatures  int
		inSignature bool
		others      bool
	)
	rest := commit
	for len(rest) > 0 && rest[0] != '\n' {
		line, next := cutLine(rest)
		rest = next
		value, isSignature := bytes.CutPrefix(line, []byte("gpgsig "))
		switch {
		case inSignature && line[0] == ' ':
			sig = append(sig, line[1:]...)
			continue
		case isSignature:
			signatures, inSignature = signatures+1, true
			sig = append(sig, value...)
			continue
		case bytes.HasPrefix(line, []byte("gpgsig")):
			others = true
		}
		inSignature = false
		signed = append(signed, line...)
	}

	// git leaves every header that starts with gpgsig out of what it checks, so
	// anybody can add one to a signed commit.
	switch {
	case signatures > 1:
		return Key{}, "", fmt.Errorf("%w: several signatures", ErrInvalid)
	case others:
		return Key{}, "", fmt.Errorf("%w: another header with a signature", ErrUnsupported)
	case signatures == 0:
		return Key{}, "", ErrUnsigned
	case !bytes.HasPrefix(sig, signatureLines[0]):
		return Key{}, "", fmt.Errorf("%w: not an SSH signature", ErrUnsupported)
	}
	return verifyWithFormat(sig, append(signed, rest...), gitNamespace)
}

// VerifyTag checks the signature in the bytes of a git tag object, as
// VerifyCommit does. name is the tag's ref without refs/tags/. A signed tag with
// another name in it is invalid, because git accepts it under any ref.
func VerifyTag(tag []byte, name string) (Key, error) {
	header, _, _ := bytes.Cut(tag, []byte("\n\n"))
	var names []string
	others := false
	for line := range bytes.Lines(header) {
		others = others || bytes.HasPrefix(line, []byte("gpgsig"))
		if v, ok := bytes.CutPrefix(line, []byte("tag ")); ok {
			names = append(names, string(bytes.TrimSuffix(v, []byte("\n"))))
		}
	}

	// The signature starts at the last line that begins one of any format.
	start, ssh := -1, false
	for at := 0; at < len(tag); {
		line, _ := cutLine(tag[at:])
		for i, begin := range signatureLines {
			if bytes.HasPrefix(line, begin) {
				start, ssh = at, i == 0
			}
		}
		at += len(line)
	}
	switch {
	case others:
		return Key{}, fmt.Errorf("%w: a header with a signature", ErrUnsupported)
	case start < 0:
		return Key{}, ErrUnsigned
	case !ssh:
		return Key{}, fmt.Errorf("%w: not an SSH signature", ErrUnsupported)
	case len(names) != 1 || names[0] != name:
		return Key{}, fmt.Errorf("%w: another name than the ref", ErrInvalid)
	}
	return Verify(tag[start:], tag[:start], gitNamespace)
}

// cutLine returns the first line of b with its newline, and the rest.
func cutLine(b []byte) (line, rest []byte) {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i+1], b[i+1:]
	}
	return b, nil
}
