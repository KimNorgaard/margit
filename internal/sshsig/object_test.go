package sshsig_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/KimNorgaard/margit/internal/sshsig"
)

const pgpSignature = "-----BEGIN PGP SIGNATURE-----\n\nabcd\n-----END PGP SIGNATURE-----\n"

// TestObjectsByGit reads what git and ssh-keygen wrote to testdata.
func TestObjectsByGit(t *testing.T) {
	for name := range algorithms {
		want, err := sshsig.ParseKey(string(read(t, name+".pub")))
		if err != nil {
			t.Fatal(err)
		}
		commit, tag := read(t, name+".commit"), read(t, name+".tag")
		wantFormat := want.Algorithm
		if wantFormat == ssh.KeyAlgoRSA {
			wantFormat = ssh.KeyAlgoRSASHA512
		}
		if got, format, err := sshsig.VerifyCommit(commit); err != nil || got != want || format != wantFormat {
			t.Errorf("%s: commit: got %+v, %q, %v, want %+v, %q", name, got, format, err, want, wantFormat)
		}
		if got, err := sshsig.VerifyTag(tag, name); err != nil || got != want {
			t.Errorf("%s: tag: got %+v, %v, want %+v", name, got, err, want)
		}
		changed := bytes.Replace(commit, []byte("signed by"), []byte("Signed by"), 1)
		if _, format, err := sshsig.VerifyCommit(changed); !errors.Is(err, sshsig.ErrInvalid) || format != "" {
			t.Errorf("%s: changed commit: format %q, %v, want no format and ErrInvalid", name, format, err)
		}
		if _, err := sshsig.VerifyTag(bytes.Replace(tag, []byte("signed by"), []byte("Signed by"), 1), name); !errors.Is(err, sshsig.ErrInvalid) {
			t.Errorf("%s: changed tag: %v, want ErrInvalid", name, err)
		}
	}
}

type object struct {
	data string
	want error // nil for a valid signature

	// strict objects pass git's check, and margit refuses them on purpose.
	strict bool
}

// header indents a signature as git does in a header.
func header(name, sig string) string {
	return name + " " + strings.ReplaceAll(strings.TrimSuffix(sig, "\n"), "\n", "\n ") + "\n"
}

func commits(tb testing.TB) map[string]object {
	tb.Helper()
	good := string(read(tb, "ed25519.commit"))
	at := strings.Index(good, "gpgsig ")
	end := strings.Index(good, "\n\n") + 1
	head, sig, body := good[:at], good[at:end], good[end:]
	armor := string(read(tb, "ed25519.sig"))
	return map[string]object{
		"signed":                       {data: good},
		"unsigned":                     {data: head + body, want: sshsig.ErrUnsigned},
		"signature before other lines": {data: strings.Replace(head, "author ", sig+"author ", 1) + body},
		"text of a signature":          {data: head + body + "gpgsig x\n" + armor, want: sshsig.ErrUnsigned},
		"empty":                        {want: sshsig.ErrUnsigned},
		"another text":                 {data: head + header("gpgsig", armor) + body, want: sshsig.ErrInvalid},
		"signature twice":              {data: head + sig + sig + body, want: sshsig.ErrInvalid, strict: true},
		"two signatures":               {data: head + sig + "encoding UTF-8\n" + sig + body, want: sshsig.ErrInvalid},
		"empty signature":              {data: head + "gpgsig \n" + body, want: sshsig.ErrUnsupported},
		"SHA-256 signature":            {data: head + sig + header("gpgsig-sha256", armor) + body, want: sshsig.ErrUnsupported, strict: true},
		"unknown header":               {data: head + sig + "gpgsigx a\n b\n" + body, want: sshsig.ErrUnsupported, strict: true},
		"only a SHA-256 signature":     {data: head + header("gpgsig-sha256", armor) + body, want: sshsig.ErrUnsupported},
		"OpenPGP":                      {data: head + header("gpgsig", pgpSignature) + body, want: sshsig.ErrUnsupported},
		"line after the signature":     {data: head + sig + " x\n" + body, want: sshsig.ErrInvalid, strict: true},
		"other header":                 {data: head + sig + "encoding UTF-8\n" + body, want: sshsig.ErrInvalid},
		"signed tag in mergetag":       {data: head + header("mergetag", string(read(tb, "ed25519.tag"))) + body, want: sshsig.ErrUnsigned},
		"no newline at the end":        {data: strings.TrimSuffix(good, "\n"), want: sshsig.ErrInvalid},
		"no message":                   {data: head + sig, want: sshsig.ErrInvalid},
	}
}

func tags(tb testing.TB) map[string]object {
	tb.Helper()
	good := string(read(tb, "ed25519.tag"))
	at := strings.Index(good, "-----BEGIN")
	text, sig := good[:at], good[at:]
	armor := string(read(tb, "ed25519.sig"))
	return map[string]object{
		"signed":                      {data: good},
		"no newline at the end":       {data: strings.TrimSuffix(good, "\n")},
		"unsigned":                    {data: text, want: sshsig.ErrUnsigned},
		"empty":                       {want: sshsig.ErrUnsigned},
		"another text":                {data: text + armor, want: sshsig.ErrInvalid},
		"another name":                {data: strings.Replace(good, "tag ed25519\n", "tag v2\n", 1), want: sshsig.ErrInvalid},
		"two names":                   {data: strings.Replace(good, "tag ed25519\n", "tag ed25519\ntag ed25519\n", 1), want: sshsig.ErrInvalid},
		"added signature header":      {data: strings.Replace(good, "\n\n", "\n"+header("gpgsig-sha256", armor)+"\n", 1), want: sshsig.ErrUnsupported, strict: true},
		"OpenPGP after SSH":           {data: good + pgpSignature, want: sshsig.ErrUnsupported},
		"SSH after OpenPGP":           {data: text + pgpSignature + sig, want: sshsig.ErrInvalid},
		"X.509":                       {data: text + "-----BEGIN SIGNED MESSAGE-----\nabcd\n-----END SIGNED MESSAGE-----\n", want: sshsig.ErrUnsupported},
		"text after the signature":    {data: good + "more\n", want: sshsig.ErrInvalid, strict: true},
		"signature in the text twice": {data: text + sig + sig, want: sshsig.ErrInvalid},
	}
}

func TestVerifyObject(t *testing.T) {
	for name, tc := range commits(t) {
		if _, format, err := sshsig.VerifyCommit([]byte(tc.data)); !errors.Is(err, tc.want) || err != nil && format != "" {
			t.Errorf("commit: %s: got format %q, %v, want %v", name, format, err, tc.want)
		}
	}
	for name, tc := range tags(t) {
		if _, err := sshsig.VerifyTag([]byte(tc.data), "ed25519"); !errors.Is(err, tc.want) {
			t.Errorf("tag: %s: got %v, want %v", name, err, tc.want)
		}
	}
	if _, err := sshsig.VerifyTag(read(t, "ed25519.tag"), "v2"); !errors.Is(err, sshsig.ErrInvalid) {
		t.Errorf("tag under another ref: %v, want ErrInvalid", err)
	}
}

// TestAgainstGit asks git about the same objects. margit may only be stricter,
// and only where the case says so.
func TestAgainstGit(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("git needs ssh-keygen to verify")
	}
	dir := t.TempDir()
	allowed := filepath.Join(dir, "allowed")
	if err := os.WriteFile(allowed, append([]byte("a@example.com "), read(t, "ed25519.pub")...), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(stdin string, args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "gpg.ssh.allowedSignersFile=" + allowed}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	if _, err := git("", "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for typ, objects := range map[string]map[string]object{"commit": commits(t), "tag": tags(t)} {
		for name, tc := range objects {
			oid, err := git(tc.data, "hash-object", "-t", typ, "-w", "--stdin", "--literally")
			if err != nil {
				t.Fatalf("%s: %s: %v", typ, name, err)
			}
			_, err = git("", "verify-"+typ, oid)
			if valid := err == nil; valid != (tc.want == nil || tc.strict) {
				t.Errorf("%s: %s: git says valid: %v, margit %v, strict %v", typ, name, valid, tc.want, tc.strict)
			}
		}
	}
}

func FuzzVerifyObject(f *testing.F) {
	for _, tc := range commits(f) {
		f.Add([]byte(tc.data))
	}
	for _, tc := range tags(f) {
		f.Add([]byte(tc.data))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		before := bytes.Clone(b)
		_, format, commitErr := sshsig.VerifyCommit(b)
		if (commitErr == nil) != (format != "") {
			t.Errorf("commit format %q, error %v", format, commitErr)
		}
		_, tagErr := sshsig.VerifyTag(b, "ed25519")
		for _, err := range []error{commitErr, tagErr} {
			if err != nil && !errors.Is(err, sshsig.ErrUnsigned) && !errors.Is(err, sshsig.ErrInvalid) && !errors.Is(err, sshsig.ErrUnsupported) {
				t.Errorf("unexpected error %v", err)
			}
		}
		if !bytes.Equal(b, before) {
			t.Error("the object changed")
		}
	})
}
