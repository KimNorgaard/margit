package sshlogin_test

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/pkg/api/signerproof"
)

const (
	server    = "https://git.example.com"
	account   = "01JF000000000000000000000A"
	namespace = "margit-ssh-login"
	message   = "margit-ssh-login-v1\n" + server + "\n" + account + "\n"
)

// sign makes an SSHSIG proof with a choice of RSA signature format.
func sign(t *testing.T, key crypto.Signer, format, ns, msg string) (publicKey, proof string) {
	t.Helper()
	signer, err := ssh.NewSignerFromSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := signer.(ssh.AlgorithmSigner)
	if !ok {
		t.Fatal("cannot choose signature format")
	}
	sum := sha512.Sum512([]byte(msg))
	data := ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Digest                    []byte
	}{ns, "", "sha512", sum[:]})
	sig, err := s.SignWithAlgorithm(rand.Reader, append([]byte("SSHSIG"), data...), format)
	if err != nil {
		t.Fatal(err)
	}
	body := ssh.Marshal(struct {
		Version                   uint32
		Key                       []byte
		Namespace, Reserved, Hash string
		Signature                 []byte
	}{1, s.PublicKey().Marshal(), ns, "", "sha512", ssh.Marshal(sig)})
	armor := base64.StdEncoding.EncodeToString(append([]byte("SSHSIG"), body...))
	return string(ssh.MarshalAuthorizedKey(s.PublicKey())), "-----BEGIN SSH SIGNATURE-----\n" + armor + "\n-----END SSH SIGNATURE-----\n"
}

func TestVerifyProof(t *testing.T) {
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	composite, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key    crypto.Signer
		format string
	}{
		{ed, ssh.KeyAlgoED25519},
		{composite, ssh.KeyAlgoMLDSA44Ed25519},
	} {
		pub, proof := sign(t, tc.key, tc.format, namespace, message)
		got, err := sshlogin.VerifyProof("https://Git.Example.com:443/", account, pub, proof, []string{ssh.KeyAlgoRSASHA256, tc.format})
		want, parseErr := sshsig.ParseKey(pub)
		if err != nil || parseErr != nil || got != want || got.Algorithm != tc.format {
			t.Errorf("%s: wrong key or proof rejected: %v", tc.format, err)
		}
		pub = strings.ReplaceAll(pub, "\n", "\r\n")
		proof = strings.ReplaceAll(proof, "\n", "\r\n")
		if got, err := sshlogin.VerifyProof(server, account, pub, proof, []string{tc.format}); err != nil || got != want {
			t.Errorf("%s: wrong key or browser proof rejected: %v", tc.format, err)
		}
	}
	for _, bits := range []int{2048, 3072, 4096} {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		for session, format := range map[string]string{
			ssh.KeyAlgoRSASHA256: ssh.KeyAlgoRSASHA512,
			ssh.KeyAlgoRSASHA512: ssh.KeyAlgoRSASHA256,
		} {
			pub, proof := sign(t, key, format, namespace, message)
			got, err := sshlogin.VerifyProof(server, account, pub, proof, []string{session})
			if bits == 2048 {
				if !errors.Is(err, sshlogin.ErrProof) {
					t.Errorf("accepted RSA 2048 with %s", format)
				}
			} else if err != nil || got.Algorithm != ssh.KeyAlgoRSA || got.RSABits != bits {
				t.Errorf("RSA %d with %s: wrong key or proof rejected: %v", bits, format, err)
			}
			if _, err := sshlogin.VerifyProof(server, account, pub, proof, []string{ssh.KeyAlgoED25519}); !errors.Is(err, sshlogin.ErrProof) {
				t.Error("RSA accepted when disabled")
			}
		}
	}
}

func TestVerifyProofRefused(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ssh.NewPublicKey(other)
	if err != nil {
		t.Fatal(err)
	}
	pub, proof := sign(t, key, ssh.KeyAlgoED25519, namespace, message)
	_, badID := sign(t, key, ssh.KeyAlgoED25519, namespace, strings.Replace(message, account, "secret", 1))
	_, wrongNS := sign(t, key, ssh.KeyAlgoED25519, signerproof.Namespace, message)
	_, wrongText := sign(t, key, ssh.KeyAlgoED25519, namespace, strings.Replace(message, "ssh-login", "signer-key", 1))
	_, wrongLines := sign(t, key, ssh.KeyAlgoED25519, namespace, strings.ReplaceAll(message, "\n", "\r\n"))
	// The CR pushes the combined form one byte over the limit.
	large := strings.TrimSuffix(pub, "\n") + " " + strings.Repeat("x", (64<<10)-len(pub)-len(proof)-1) + "\r\n"
	alg := []string{ssh.KeyAlgoED25519}
	for _, tc := range []struct {
		name, url, id, key, proof string
		formats                   []string
	}{
		{"no formats", server, account, pub, proof, nil},
		{"composite only", server, account, pub, proof, []string{ssh.KeyAlgoMLDSA44Ed25519}},
		{"unsupported composite", server, account, pub, proof, []string{ssh.KeyAlgoED25519, "ssh-mldsa87-p384"}},
		{"SHA-1", server, account, pub, proof, []string{ssh.KeyAlgoED25519, ssh.KeyAlgoRSA}},
		{"signer-only algorithm", server, account, pub, proof, []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256}},
		{"other origin", server + ":444", account, pub, proof, alg},
		{"bad origin", "https://secret@git.example.com", account, pub, proof, alg},
		{"insecure origin", "http://git.example.com", account, pub, proof, alg},
		{"other account", server, "01JF000000000000000000000B", pub, proof, alg},
		{"invalid account", server, "secret", pub, badID, alg},
		{"other key", server, account, string(ssh.MarshalAuthorizedKey(otherKey)), proof, alg},
		{"signer namespace", server, account, pub, wrongNS, alg},
		{"signer text", server, account, pub, wrongText, alg},
		{"bad key", server, account, "secret", proof, alg},
		{"bad proof", server, account, pub, "secret", alg},
		{"CRLF signed message", server, account, pub, wrongLines, alg},
		{"bare CR in key", server, account, strings.TrimSuffix(pub, "\n") + "\r", proof, alg},
		{"bare CR in proof", server, account, pub, strings.Replace(proof, "\n", "\r", 1), alg},
		{"multiple keys", server, account, strings.TrimSuffix(pub, "\n") + "\r\n" + pub, proof, alg},
		{"large form", server, account, large, proof, alg},
	} {
		got, err := sshlogin.VerifyProof(tc.url, tc.id, tc.key, tc.proof, tc.formats)
		if got != (sshsig.Key{}) || !errors.Is(err, sshlogin.ErrProof) || err.Error() != sshlogin.ErrProof.Error() {
			t.Errorf("%s: want an empty key and ErrProof", tc.name)
		}
	}
}
