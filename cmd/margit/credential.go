package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
)

// maxCredentialLine is git's limit on a credential line.
const maxCredentialLine = 65535

// parseCredential reads git's credential request
// (https://git-scm.com/docs/git-credential). It splits on LF alone and
// refuses a value with CR, NUL or another control character, so a value
// can't smuggle a second attribute. A key ending in [] keeps every value,
// and any other key keeps its last, as git does.
func parseCredential(r io.Reader) (url.Values, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxCredentialLine+1)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	attrs := url.Values{}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		// The buffer refuses a longer line, except a last one that the
		// reader returns together with io.EOF.
		if len(line) > maxCredentialLine {
			return nil, errors.New("credential: a line is too long")
		}
		if strings.IndexFunc(line, unicode.IsControl) >= 0 {
			return nil, errors.New("credential: a line holds a control character")
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			return nil, errors.New("credential: a line has no key")
		}
		if strings.HasSuffix(k, "[]") {
			attrs.Add(k, v)
		} else {
			attrs.Set(k, v)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("credential: %w", err)
	}
	return attrs, nil
}

func authGitCredentialCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:    "git-credential <operation>",
		Short:  "Answer git's credential requests",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			op := args[0]
			// git ignores store, and new operations, so this does too.
			if op != "get" && op != "erase" {
				return nil
			}
			attrs, err := parseCredential(g.stdin)
			if err != nil {
				return err
			}
			if attrs.Get("protocol") == "" || attrs.Get("host") == "" {
				return nil
			}
			host, err := normalizeHost(attrs.Get("protocol") + "://" + attrs.Get("host"))
			if err != nil {
				return g.noAnswer(err)
			}
			if op == "erase" {
				// git sends a token it got as a credential back the same way.
				token := attrs.Get("password")
				if attrs.Get("authtype") != "" {
					token = attrs.Get("credential")
				}
				return g.erase(cmd.Context(), host, token)
			}
			return g.answer(cmd.Context(), host, attrs)
		},
	}
}

// noAnswer tells the user why git gets no token, and lets git try its next
// helper.
func (g *globals) noAnswer(err error) error {
	_, werr := fmt.Fprintf(g.stderr, "margit: %s\n", sanitize(err.Error()))
	return werr
}

func (g *globals) answer(ctx context.Context, host string, attrs url.Values) error {
	g.host = host
	c, err := g.target(ctx)
	if errors.Is(err, errUsage) {
		return err
	}
	if err != nil {
		return g.noAnswer(err)
	}
	if c.token == "" {
		return g.noAnswer(fmt.Errorf("no token for %s: run margit auth login", host))
	}
	// A token with a control character would add attributes to the answer.
	if strings.IndexFunc(c.token, unicode.IsControl) >= 0 || len(c.token) > maxCredentialLine-len("credential=") {
		return g.noAnswer(fmt.Errorf("the token for %s from %s isn't one line of text", host, c.source))
	}
	// git still passes an ephemeral credential to every helper's store, and
	// the helpers that ship with git don't keep it. Older git gets a
	// password, which any other helper for the host may keep.
	if slices.Contains(attrs["capability[]"], "authtype") {
		_, err = fmt.Fprintf(g.stdout, "capability[]=authtype\nauthtype=Bearer\ncredential=%s\nephemeral=1\nprotocol=%s\nhost=%s\n", c.token, attrs.Get("protocol"), attrs.Get("host"))
		return err
	}
	_, err = fmt.Fprintf(g.stdout, "protocol=%s\nhost=%s\nusername=margit\npassword=%s\n", attrs.Get("protocol"), attrs.Get("host"), c.token)
	return err
}

// erase drops the stored access token if git used it, and keeps the
// refresh token. A token another process refreshed since then stays.
func (g *globals) erase(ctx context.Context, host, password string) error {
	if password == "" {
		return nil
	}
	s, err := g.store()
	if err != nil {
		return err
	}
	err = s.update(ctx, func(h *hostsFile) error {
		e := h.Hosts[host]
		if e == nil {
			return errUnchanged
		}
		if e.CredentialStore == "" {
			if e.Token != password {
				return errUnchanged
			}
			e.Token = ""
			return nil
		}
		sec, err := e.secret(ctx, host)
		if err != nil {
			return err
		}
		if sec.Token != password {
			return errUnchanged
		}
		sec.Token = ""
		if err := dockerHelper(e.CredentialStore).store(ctx, host, sec); err != nil {
			return err
		}
		return errUnchanged
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	return err
}

func authSetupGitCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "setup-git",
		Short: "Set margit as git's credential helper for the host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.store()
			if err != nil {
				return err
			}
			h, err := s.load()
			if err != nil {
				return err
			}
			host, err := g.chosenHost(h)
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			key := "credential." + host + ".helper"
			// The empty value clears helpers from lower-priority files. A
			// helper git reads after these entries still runs.
			for _, args := range [][]string{
				{"config", "--global", "--replace-all", key, ""},
				{"config", "--global", "--add", key, "!" + shellQuote(exe) + " auth git-credential"},
			} {
				if out, err := exec.CommandContext(cmd.Context(), "git", args...).CombinedOutput(); err != nil { //nolint:gosec // G204: No shell runs here, normalizeHost checked the host in key, and shellQuote quotes exe for git.
					return fmt.Errorf("git %s: %w: %s", strings.Join(args[:3], " "), err, bytes.TrimSpace(out))
				}
			}
			_, err = fmt.Fprintf(g.stderr, "git uses margit for %s\n", host)
			return err
		},
	}
}

// shellQuote quotes s for the shell git runs a "!" helper in.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
