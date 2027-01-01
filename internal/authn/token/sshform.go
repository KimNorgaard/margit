package token

import (
	"crypto/hmac"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	sshFormPrefix   = "margit.v1.SSHLoginForm\x00"
	maxSSHFormToken = 256
)

// SSHLoginForm identifies a change to confirm. For add, Key comes from
// VerifyProof and EventID is empty. For renew and revoke, both come from
// the active key in the registry, which doesn't store RSA sizes.
type SSHLoginForm struct {
	Action  string
	Key     sshsig.Key
	EventID string
}

// SealSSHLoginForm binds f to the exact SSH login confirmation cookie.
// The cookie fixes the owner, scopes and grant expiry. Only the MAC and
// its key and algorithm go in the page, never the cookie.
func SealSSHLoginForm(k Key, keys Keys, cookie string, f SSHLoginForm, now time.Time) (string, error) {
	if !k.valid() {
		return "", fmt.Errorf("%w: SSH form signing key", ErrInvalid)
	}
	body, err := f.message(keys, cookie, now)
	if err != nil {
		return "", err
	}
	b, err := proto.Marshal(&margitv1.Signature{
		Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(sshFormPrefix, body),
	})
	if err != nil || encoding.EncodedLen(len(b)) > maxSSHFormToken {
		return "", fmt.Errorf("%w: SSH form encoding", ErrInvalid)
	}
	return encoding.EncodeToString(b), nil
}

// CheckSSHLoginForm verifies the form and cookie together. On each write
// attempt the caller must recheck expiry, revocations, access, ownership,
// the epoch and the expected event or absence. Renewal also requires a
// strictly newer sign-in than the current grant. See ADR 0135.
func CheckSSHLoginForm(keys Keys, cookie string, f SSHLoginForm, value string, now time.Time) error {
	if len(value) > maxSSHFormToken || strings.ContainsAny(value, "\r\n") {
		return ErrInvalid
	}
	b, err := encoding.DecodeString(value)
	var mac margitv1.Signature
	if err != nil || proto.Unmarshal(b, &mac) != nil || len(mac.ProtoReflect().GetUnknown()) != 0 {
		return ErrInvalid
	}
	k, ok := keys[mac.GetKeyId()]
	if !ok || !k.valid() || mac.GetAlgorithm() != Algorithm {
		return ErrInvalid
	}
	body, err := f.message(keys, cookie, now)
	if err != nil {
		return err
	}
	if !hmac.Equal(k.macWith(sshFormPrefix, body), mac.GetValue()) {
		return ErrInvalid
	}
	return nil
}

func (f SSHLoginForm) message(keys Keys, cookie string, now time.Time) ([]byte, error) {
	c, err := OpenSSHLoginConfirmation(keys, cookie, now)
	if err != nil {
		return nil, ErrInvalid
	}
	switch f.Action {
	case "add":
		if f.EventID != "" || len(c.GetScopes()) == 0 {
			return nil, ErrInvalid
		}
	case "renew", "revoke":
		if !ulid.Valid(f.EventID) || f.Action == "renew" && len(c.GetScopes()) == 0 {
			return nil, ErrInvalid
		}
	default:
		return nil, ErrInvalid
	}
	bits := f.Key.RSABits
	switch f.Key.Algorithm {
	case ssh.KeyAlgoRSA:
		if f.Action == "add" {
			if bits != 3072 && bits != 4096 {
				return nil, ErrInvalid
			}
		} else if bits != 0 {
			return nil, ErrInvalid
		}
	case ssh.KeyAlgoED25519, ssh.KeyAlgoMLDSA44Ed25519:
		if bits != 0 {
			return nil, ErrInvalid
		}
	default:
		return nil, ErrInvalid
	}

	// All fields use alphabets that exclude NUL.
	return []byte(strings.Join([]string{
		cookie, f.Action, f.Key.Fingerprint.String(), f.Key.Algorithm, strconv.Itoa(bits), f.EventID,
	}, "\x00")), nil
}
