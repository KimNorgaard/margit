package main

import (
	"errors"
	"flag"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

type pushCertConfig struct {
	seedFile string
	seed     []byte
	formats  []string
}

func (c *pushCertConfig) addFlags(fs *flag.FlagSet) {
	fs.Func("push-cert-seed-file", "`file` with 48 dedicated random bytes shared by all pods, requires -push-cert-signatures", func(path string) error {
		if path == "" || c.seedFile != "" {
			return errors.New("specify one nonempty seed file")
		}
		c.seedFile = path
		return nil
	})
	fs.Func("push-cert-signatures", "comma-separated SSH signature `formats` for signed pushes, requires -push-cert-seed-file", func(value string) error {
		return setSSHFormats(&c.formats, value)
	})
}

func (c pushCertConfig) check() string {
	if (c.seedFile == "") != (len(c.formats) == 0) {
		return "signed pushes require both -push-cert-seed-file and -push-cert-signatures"
	}
	return ""
}

func (c *pushCertConfig) load() error {
	if c.seedFile == "" {
		return nil
	}
	b, err := readSmallFile("-push-cert-seed-file", c.seedFile, 48)
	if err != nil {
		return err
	}
	if len(b) != 48 {
		return errors.New("-push-cert-seed-file must contain exactly 48 bytes")
	}
	c.seed = b
	return nil
}

func (c pushCertConfig) configure(git *smarthttp.Config, setup *authSetup, checker *policy.SignerChecker) {
	if c.seed == nil || setup.repo == nil || setup.signerKeys == nil {
		return
	}
	git.PushCertSeed, git.PushCertFormats = c.seed, c.formats
	git.OwnsSigner = checker.Owns
	git.SignersReady = setup.signerKeys.Ready
}
