package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// hostsFile is hosts.json (docs/adr/0041-cli-login-and-git-credentials.md).
type hostsFile struct {
	Hosts map[string]*entry `json:"hosts"`
}

// entry is one host's login. With a credential store, Token and
// RefreshToken are empty and the store holds them.
type entry struct {
	CredentialStore string `json:"credential_store"`
	Issuer          string `json:"issuer"`
	ClientID        string `json:"client_id"`
	TokenEndpoint   string `json:"token_endpoint"`
	Token           string `json:"token"`
	RefreshToken    string `json:"refresh_token"`
}

// secret is what a Docker credential helper holds for a host.
type secret struct {
	Token        string `json:"token"`
	RefreshToken string `json:"refresh_token"`
}

// store is the directory that holds hosts.json and its lock.
type store struct {
	dir string
}

func (g *globals) store() (*store, error) {
	d, err := g.configDir()
	if err != nil {
		return nil, fmt.Errorf("config directory: %w", err)
	}
	return &store{dir: filepath.Join(d, "margit")}, nil
}

func (s *store) path() string { return filepath.Join(s.dir, "hosts.json") }

var errHostsMode = errors.New("run chmod 600 on it")

// load reads hosts.json. Only a missing file reads as empty, so a damaged
// file is never overwritten.
func (s *store) load() (*hostsFile, error) {
	h := &hostsFile{}
	f, err := os.Open(s.path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		h.Hosts = map[string]*entry{}
		return h, nil
	case err != nil:
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %v, which other users can access: %w", s.path(), perm, errHostsMode)
	}
	// An older CLI refuses fields it doesn't know, so it never drops them.
	if err := json.UnmarshalRead(f, h, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path(), err)
	}
	if h.Hosts == nil {
		h.Hosts = map[string]*entry{}
	}
	return h, nil
}

// update runs fn on hosts.json under the store's lock and writes the result
// if fn succeeds.
func (s *store) update(ctx context.Context, fn func(*hostsFile) error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, "hosts.json.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := flock(ctx, lock); err != nil {
		return fmt.Errorf("lock %s: %w", lock.Name(), err)
	}
	h, err := s.load()
	if err != nil {
		return err
	}
	if err := fn(h); err != nil {
		return err
	}
	return s.write(h)
}

// flock takes an exclusive lock on f. It polls, because a blocking flock
// ignores ctx and the interrupt that cancels it.
func flock(ctx context.Context, f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// write replaces hosts.json atomically. CreateTemp makes the file 0600.
func (s *store) write(h *hostsFile) (err error) {
	b, err := json.Marshal(h, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, "hosts.json.*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if _, err = f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path()); err != nil {
		return err
	}
	// The rename is durable only once the directory is synced, and a
	// refresh may just have spent the old refresh token.
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// source names where an entry's tokens live.
func (s *store) source(e *entry) string {
	if e.CredentialStore != "" {
		return helperPrefix + e.CredentialStore
	}
	return s.path()
}

// secret returns the tokens of host's entry.
func (e *entry) secret(ctx context.Context, host string) (secret, error) {
	if e.CredentialStore == "" {
		return secret{Token: e.Token, RefreshToken: e.RefreshToken}, nil
	}
	return dockerHelper(e.CredentialStore).get(ctx, host)
}

const helperPrefix = "docker-credential-"

// dockerHelper is the name of a Docker credential helper, without its
// docker-credential- prefix.
type dockerHelper string

// helperName keeps a name in hosts.json from naming a path.
var helperName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)

// errNotFound is the error of a helper that holds no secret for the URL.
var errNotFound = errors.New("credentials not found")

// serverURL keeps margit's secrets apart from Docker's for the same host
// (docs/adr/0044-cli-credential-helper-key.md). osxkeychain matches a lookup
// without a port or path against any port and path on that server, so the
// git host never appears as the server.
func serverURL(host string) string { return "https://margit-cli.invalid/" + host }

func (d dockerHelper) run(ctx context.Context, op string, in []byte) ([]byte, error) {
	if !helperName.MatchString(string(d)) {
		return nil, fmt.Errorf("credential store %q: not a helper name", string(d))
	}
	cmd := exec.CommandContext(ctx, helperPrefix+string(d), op) // #nosec G204 -- No shell runs here, helperName allows no path in the name, and every caller passes a constant op.
	cmd.Stdin = bytes.NewReader(in)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if strings.Contains(out.String(), errNotFound.Error()) {
			return nil, errNotFound
		}
		// Helpers write their error to stdout, but the stdout of a get that
		// failed late may hold the secret.
		msg := errb.String()
		if op != "get" {
			msg = out.String() + " " + msg
		}
		return nil, fmt.Errorf("%s%s %s: %w: %s", helperPrefix, string(d), op, err, strings.TrimSpace(msg))
	}
	return out.Bytes(), nil
}

func (d dockerHelper) get(ctx context.Context, host string) (secret, error) {
	out, err := d.run(ctx, "get", []byte(serverURL(host)))
	if errors.Is(err, errNotFound) {
		return secret{}, nil
	}
	if err != nil {
		return secret{}, err
	}
	var c struct {
		Secret string `json:"Secret"`
	}
	var s secret
	if err := json.Unmarshal(out, &c); err != nil {
		return secret{}, fmt.Errorf("%s%s get: %w", helperPrefix, string(d), err)
	}
	if err := json.Unmarshal([]byte(c.Secret), &s, json.RejectUnknownMembers(true)); err != nil {
		return secret{}, fmt.Errorf("%s%s get: the secret: %w", helperPrefix, string(d), err)
	}
	return s, nil
}

func (d dockerHelper) store(ctx context.Context, host string, s secret) error {
	sb, err := json.Marshal(s)
	if err != nil {
		return err
	}
	in, err := json.Marshal(struct {
		ServerURL string `json:"ServerURL"`
		Username  string `json:"Username"`
		Secret    string `json:"Secret"`
	}{serverURL(host), "margit", string(sb)})
	if err != nil {
		return err
	}
	_, err = d.run(ctx, "store", in)
	return err
}

// erase succeeds when the helper holds no secret for host.
func (d dockerHelper) erase(ctx context.Context, host string) error {
	if _, err := d.run(ctx, "erase", []byte(serverURL(host))); err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	return nil
}
