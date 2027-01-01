package sshsig_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/sshsig"
)

const (
	namespace = "git"
	text      = "signed text\n"
	touched   = 1
)

// algorithms maps the files that ssh-keygen wrote to testdata to their key
// types. Two of them sign a SHA-256 digest and the others SHA-512.
var algorithms = map[string]string{
	"ed25519":         "ssh-ed25519",
	"ecdsa256":        "ecdsa-sha2-nistp256",
	"ecdsa384":        "ecdsa-sha2-nistp384",
	"ecdsa521":        "ecdsa-sha2-nistp521",
	"rsa2048":         "ssh-rsa",
	"rsa4096":         "ssh-rsa",
	"rsa8192":         "ssh-rsa",
	"mldsa44-ed25519": "ssh-mldsa44-ed25519",
}

func read(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func TestSupportsFormat(t *testing.T) {
	for _, format := range []string{
		"ssh-ed25519", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521",
		"rsa-sha2-256", "rsa-sha2-512", "sk-ssh-ed25519@openssh.com", "sk-ecdsa-sha2-nistp256@openssh.com",
		"ssh-mldsa44-ed25519",
	} {
		if !sshsig.SupportsFormat(format) {
			t.Errorf("refused %q", format)
		}
	}
	for _, format := range []string{"", "ssh-rsa", "ssh-dss", "ssh-mldsa87-p384"} {
		if sshsig.SupportsFormat(format) {
			t.Errorf("accepted %q", format)
		}
	}
}

func TestVerifyOpenSSH(t *testing.T) {
	for name, algorithm := range algorithms {
		want, err := sshsig.ParseKey(string(read(t, name+".pub")))
		if err != nil || want.Algorithm != algorithm {
			t.Errorf("%s: key %+v, %v, want algorithm %s", name, want, err, algorithm)
			continue
		}
		sig := read(t, name+".sig")
		if got, err := sshsig.Verify(sig, []byte(text), namespace); err != nil || got != want {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, want)
		}
		wantFormat := algorithm
		switch name {
		case "rsa2048":
			wantFormat = ssh.KeyAlgoRSASHA256
		case "rsa4096", "rsa8192":
			wantFormat = ssh.KeyAlgoRSASHA512
		}
		if got, format, err := sshsig.VerifyPush([]byte(text), sig); err != nil || got != want || format != wantFormat {
			t.Errorf("%s: push: got %+v, %q, %v, want %+v, %q", name, got, format, err, want, wantFormat)
		}
		if _, err := sshsig.Verify(sig, []byte("another text\n"), namespace); !errors.Is(err, sshsig.ErrInvalid) {
			t.Errorf("%s: another text: got %v, want ErrInvalid", name, err)
		}
		if _, err := sshsig.Verify(sig, []byte(text), "file"); !errors.Is(err, sshsig.ErrInvalid) {
			t.Errorf("%s: another namespace: got %v, want ErrInvalid", name, err)
		}
	}
	if _, err := sshsig.Verify(read(t, "namespace.sig"), []byte(text), namespace); !errors.Is(err, sshsig.ErrInvalid) {
		t.Errorf("signature in another namespace: got %v, want ErrInvalid", err)
	}
	if _, format, err := sshsig.VerifyPush([]byte(text), read(t, "namespace.sig")); !errors.Is(err, sshsig.ErrInvalid) || format != "" {
		t.Errorf("push in another namespace: got %q, %v, want no format and ErrInvalid", format, err)
	}
}

func TestFingerprint(t *testing.T) {
	k, err := sshsig.ParseKey(string(read(t, "ed25519.pub")))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := k.Fingerprint.String(), strings.TrimSpace(string(read(t, "ed25519.fingerprint"))); got != want {
		t.Errorf("got %s, want %s from ssh-keygen", got, want)
	}
}

// parts is a signature that a test can change before it armors it.
type parts struct {
	Version   uint32
	PublicKey []byte
	Namespace string
	Reserved  []byte
	Hash      string
	Signature []byte
}

func open(tb testing.TB, name string) parts {
	tb.Helper()
	lines := strings.Split(strings.TrimSpace(string(read(tb, name+".sig"))), "\n")
	b, err := base64.StdEncoding.DecodeString(strings.Join(lines[1:len(lines)-1], ""))
	if err != nil {
		tb.Fatal(err)
	}
	var p parts
	if err := ssh.Unmarshal(b[len("SSHSIG"):], &p); err != nil {
		tb.Fatal(err)
	}
	return p
}

func (p parts) armor() []byte {
	return armorBytes(append([]byte("SSHSIG"), ssh.Marshal(p)...))
}

func armorBytes(b []byte) []byte {
	return []byte("-----BEGIN SSH SIGNATURE-----\n" + base64.StdEncoding.EncodeToString(b) + "\n-----END SSH SIGNATURE-----\n")
}

// signCommit lets tests choose formats and flags that ssh-keygen doesn't offer.
func signCommit(key ssh.PublicKey, f func(data []byte) *ssh.Signature) []byte {
	const head = "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
		"author A <a@example.com> 1700000000 +0100\ncommitter A <a@example.com> 1700000000 +0100\n"
	p := parts{Version: 1, Namespace: namespace, Hash: "sha512", PublicKey: key.Marshal()}
	digest := sha512.Sum512([]byte(head + "\n" + text))
	p.Signature = ssh.Marshal(f(append([]byte("SSHSIG"), ssh.Marshal(struct {
		Namespace string
		Reserved  []byte
		Hash      string
		Digest    []byte
	}{namespace, nil, "sha512", digest[:]})...)))
	return []byte(head + header("gpgsig", string(p.armor())) + "\n" + text)
}

func TestVerifyEnvelope(t *testing.T) {
	good := open(t, "ed25519")
	change := func(f func(*parts)) []byte {
		p := good
		f(&p)
		return p.armor()
	}
	sig := string(read(t, "ed25519.sig"))
	tooLarge := good
	tooLarge.Signature = make([]byte, 16<<10)

	if _, err := sshsig.Verify(good.armor(), []byte(text), namespace); err != nil {
		t.Fatalf("unchanged: %v", err)
	}
	if _, err := sshsig.Verify([]byte(strings.TrimSuffix(sig, "\n")), []byte(text), namespace); err != nil {
		t.Errorf("no newline at the end: %v", err)
	}
	for name, tc := range map[string]struct {
		armor []byte
		want  error
	}{
		"empty":                {nil, sshsig.ErrInvalid},
		"no end line":          {[]byte(strings.Replace(sig, "-----END", "-----", 1)), sshsig.ErrInvalid},
		"text before":          {[]byte("a\n" + sig), sshsig.ErrInvalid},
		"text after":           {[]byte(sig + "a\n"), sshsig.ErrInvalid},
		"empty line after":     {[]byte(sig + "\n"), sshsig.ErrInvalid},
		"carriage returns":     {[]byte(strings.ReplaceAll(sig, "\n", "\r\n")), sshsig.ErrInvalid},
		"carriage return":      {[]byte(strings.Replace(sig, "U1NI", "U1\rNI", 1)), sshsig.ErrInvalid},
		"space":                {[]byte(strings.Replace(sig, "U1NI", "U1 NI", 1)), sshsig.ErrInvalid},
		"too large":            {tooLarge.armor(), sshsig.ErrInvalid},
		"another magic":        {armorBytes(append([]byte("SSHSIH"), ssh.Marshal(good)...)), sshsig.ErrInvalid},
		"cut off":              {armorBytes([]byte("SSHSIG\x00\x00\x00\x01")), sshsig.ErrInvalid},
		"bytes at the end":     {armorBytes(append(append([]byte("SSHSIG"), ssh.Marshal(good)...), 0)), sshsig.ErrInvalid},
		"version 2":            {change(func(p *parts) { p.Version = 2 }), sshsig.ErrInvalid},
		"reserved":             {change(func(p *parts) { p.Reserved = []byte("a") }), sshsig.ErrInvalid},
		"sha1":                 {change(func(p *parts) { p.Hash = "sha1" }), sshsig.ErrInvalid},
		"the other hash":       {change(func(p *parts) { p.Hash = "sha256" }), sshsig.ErrInvalid},
		"another key":          {change(func(p *parts) { p.PublicKey = open(t, "namespace").PublicKey[:len(p.PublicKey)-1] }), sshsig.ErrInvalid},
		"no signature":         {change(func(p *parts) { p.Signature = nil }), sshsig.ErrInvalid},
		"bytes after the sig":  {change(func(p *parts) { p.Signature = append(bytes.Clone(p.Signature), 0) }), sshsig.ErrInvalid},
		"another algorithm":    {change(func(p *parts) { p.Signature = open(t, "ecdsa256").Signature }), sshsig.ErrInvalid},
		"unknown key type":     {change(func(p *parts) { p.PublicKey = ssh.Marshal(struct{ T string }{"ssh-dss"}) }), sshsig.ErrUnsupported},
		"certificate":          {change(func(p *parts) { p.PublicKey = ssh.Marshal(struct{ T string }{ssh.CertAlgoED25519v01}) }), sshsig.ErrUnsupported},
		"another ML-DSA key":   {change(func(p *parts) { p.PublicKey = ssh.Marshal(struct{ T string }{"ssh-mldsa87-p384"}) }), sshsig.ErrUnsupported},
		"key without its data": {change(func(p *parts) { p.PublicKey = ssh.Marshal(struct{ T string }{ssh.KeyAlgoED25519}) }), sshsig.ErrInvalid},
	} {
		if _, err := sshsig.Verify(tc.armor, []byte(text), namespace); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}

// Both halves of the composite must verify.
func TestVerifyComposite(t *testing.T) {
	good := open(t, "mldsa44-ed25519")
	for name, fromEnd := range map[string]int{"Ed25519": 1, "ML-DSA-44": 1000} {
		p := good
		p.Signature = bytes.Clone(good.Signature)
		p.Signature[len(p.Signature)-fromEnd] ^= 1
		if _, err := sshsig.Verify(p.armor(), []byte(text), namespace); !errors.Is(err, sshsig.ErrInvalid) {
			t.Errorf("broken %s half: got %v, want ErrInvalid", name, err)
		}
		if _, format, err := sshsig.VerifyPush([]byte(text), p.armor()); !errors.Is(err, sshsig.ErrInvalid) || format != "" {
			t.Errorf("push with broken %s half: got %q, %v, want no format and ErrInvalid", name, format, err)
		}
	}
}

func TestVerifyRSA(t *testing.T) {
	key := func(bits int) *rsa.PrivateKey {
		priv, err := rsa.GenerateKey(rand.Reader, bits) // #nosec G403 -- One case tests that a small key is refused.
		if err != nil {
			t.Fatal(err)
		}
		return priv
	}
	priv := key(2048)
	for name, tc := range map[string]struct {
		key    *rsa.PrivateKey
		format string
		hash   crypto.Hash
		want   error
	}{
		"sha256":    {priv, ssh.KeyAlgoRSASHA256, crypto.SHA256, nil},
		"sha512":    {priv, ssh.KeyAlgoRSASHA512, crypto.SHA512, nil},
		"sha1":      {priv, ssh.KeyAlgoRSA, crypto.SHA1, sshsig.ErrUnsupported},
		"small key": {key(1024), ssh.KeyAlgoRSASHA256, crypto.SHA256, sshsig.ErrUnsupported},
	} {
		pub, err := ssh.NewPublicKey(&tc.key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		commit := signCommit(pub, func(data []byte) *ssh.Signature {
			h := tc.hash.New()
			h.Write(data)
			b, err := rsa.SignPKCS1v15(rand.Reader, tc.key, tc.hash, h.Sum(nil))
			if err != nil {
				t.Fatal(err)
			}
			return &ssh.Signature{Format: tc.format, Blob: b}
		})
		got, format, err := sshsig.VerifyCommit(commit)
		if !errors.Is(err, tc.want) || err != nil && format != "" {
			t.Errorf("%s: got format %q, %v, want %v", name, format, err, tc.want)
		}
		if err == nil && (got.Algorithm != ssh.KeyAlgoRSA || format != tc.format) {
			t.Errorf("%s: got key %q, format %q", name, got.Algorithm, format)
		}
	}
}

// hardware returns the data that a hardware key signs, and the fields that it
// adds to its signature.
func hardware(data []byte, flags byte) (signed, rest []byte) {
	app, msg := sha256.Sum256([]byte("ssh:")), sha256.Sum256(data)
	rest = []byte{flags, 0, 0, 0, 7}
	return append(append(app[:], rest...), msg[:]...), rest
}

// No ssh-keygen signature is possible without such a device, so the test makes
// them as PROTOCOL.u2f describes.
func TestVerifyHardwareKeys(t *testing.T) {
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := ecPriv.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	for algorithm, k := range map[string]struct {
		blob []byte
		sign func(data []byte) []byte
	}{
		ssh.KeyAlgoSKED25519: {
			ssh.Marshal(struct {
				T   string
				K   []byte
				App string
			}{ssh.KeyAlgoSKED25519, edPub, "ssh:"}),
			func(data []byte) []byte { return ed25519.Sign(edPriv, data) },
		},
		ssh.KeyAlgoSKECDSA256: {
			ssh.Marshal(struct {
				T, Curve string
				K        []byte
				App      string
			}{ssh.KeyAlgoSKECDSA256, "nistp256", point, "ssh:"}),
			func(data []byte) []byte {
				d := sha256.Sum256(data)
				r, s, err := ecdsa.Sign(rand.Reader, ecPriv, d[:])
				if err != nil {
					t.Fatal(err)
				}
				return ssh.Marshal(struct{ R, S *big.Int }{r, s})
			},
		},
	} {
		pub, err := ssh.ParsePublicKey(k.blob)
		if err != nil {
			t.Fatal(err)
		}
		for name, tc := range map[string]struct {
			flags byte
			extra []byte
			want  error
		}{
			"touched":          {touched, nil, nil},
			"not touched":      {0, nil, sshsig.ErrInvalid},
			"bytes at the end": {touched, []byte{0}, sshsig.ErrInvalid},
		} {
			commit := signCommit(pub, func(data []byte) *ssh.Signature {
				signed, rest := hardware(data, tc.flags)
				return &ssh.Signature{Format: algorithm, Blob: k.sign(signed), Rest: append(rest, tc.extra...)}
			})
			got, format, err := sshsig.VerifyCommit(commit)
			if !errors.Is(err, tc.want) || err != nil && format != "" {
				t.Errorf("%s, %s: got format %q, %v, want %v", algorithm, name, format, err, tc.want)
			}
			if err == nil && (got.Algorithm != algorithm || format != algorithm) {
				t.Errorf("%s, %s: got key %q, format %q", algorithm, name, got.Algorithm, format)
			}
		}
	}
}

func TestParseKey(t *testing.T) {
	line := strings.TrimSpace(string(read(t, "ed25519.pub")))
	_, blob, _ := strings.Cut(line, " ")
	if _, err := sshsig.ParseKey(line + " alice@example.com laptop\n"); err != nil {
		t.Errorf("with a comment: %v", err)
	}
	dsa := base64.StdEncoding.EncodeToString(ssh.Marshal(struct{ T string }{"ssh-dss"}))
	for name, tc := range map[string]struct {
		line string
		want error
	}{
		"empty":             {"", sshsig.ErrInvalid},
		"no key":            {"ssh-ed25519", sshsig.ErrInvalid},
		"options":           {"restrict " + line, sshsig.ErrInvalid},
		"two lines":         {line + "\n" + line, sshsig.ErrInvalid},
		"carriage return":   {line + "\r\n", sshsig.ErrInvalid},
		"another algorithm": {"ssh-rsa " + blob, sshsig.ErrInvalid},
		"cut off":           {"ssh-ed25519 " + blob[:40], sshsig.ErrInvalid},
		"DSA":               {"ssh-dss " + dsa, sshsig.ErrUnsupported},
	} {
		if _, err := sshsig.ParseKey(tc.line); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}

// An RSA key with a leading zero byte too many would have a second fingerprint.
func TestParseKeyEncoding(t *testing.T) {
	var k struct {
		T    string
		E, N []byte
	}
	blob, err := base64.StdEncoding.DecodeString(strings.Fields(string(read(t, "rsa2048.pub")))[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := ssh.Unmarshal(blob, &k); err != nil {
		t.Fatal(err)
	}
	k.E = append([]byte{0}, k.E...)
	if _, err := sshsig.ParseKey("ssh-rsa " + base64.StdEncoding.EncodeToString(ssh.Marshal(k))); !errors.Is(err, sshsig.ErrInvalid) {
		t.Errorf("got %v, want ErrInvalid", err)
	}
}

func FuzzVerify(f *testing.F) {
	for name := range algorithms {
		f.Add(read(f, name+".sig"))
	}
	f.Fuzz(func(t *testing.T, armor []byte) {
		k, err := sshsig.Verify(armor, []byte(text), namespace)
		if err != nil {
			if !errors.Is(err, sshsig.ErrInvalid) && !errors.Is(err, sshsig.ErrUnsupported) {
				t.Errorf("got %v, want ErrInvalid or ErrUnsupported", err)
			}
			return
		}

		// Nothing can sign the text with another key than those in testdata.
		for name := range algorithms {
			if want, err := sshsig.ParseKey(string(read(t, name+".pub"))); err == nil && want == k {
				return
			}
		}
		t.Errorf("accepted a signature by %s", k.Fingerprint)
	})
}

func FuzzParseKey(f *testing.F) {
	for name := range algorithms {
		f.Add(string(read(f, name+".pub")))
	}
	f.Fuzz(func(t *testing.T, line string) {
		k, err := sshsig.ParseKey(line)
		if err == nil && (k.Algorithm == "" || !strings.HasPrefix(line, k.Algorithm+" ")) {
			t.Errorf("got %+v from %q", k, line)
		}
	})
}
