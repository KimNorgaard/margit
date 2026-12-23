// Package eventbridge delivers push events from the WAL to webhooks. See
// docs/adr/0024-webhooks.md.
package eventbridge

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/KimNorgaard/margit/internal/names"
)

// ErrConfig means the webhook configuration is invalid.
var ErrConfig = errors.New("eventbridge: invalid webhook configuration")

var webhookName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// Webhook is one configured receiver.
type Webhook struct {
	// Name keys the webhook's cursor values, so a renamed webhook starts as a
	// new one.
	Name string
	URL  string

	// Repos holds <org>/<repo> and <org>/* patterns.
	Repos []string

	secret []byte
}

// Matches reports whether the webhook receives events of org/repo.
func (w Webhook) Matches(org, repo string) bool {
	for _, p := range w.Repos {
		if p == org+"/"+repo || p == org+"/*" {
			return true
		}
	}
	return false
}

// minSecret is the least bytes of a webhook secret. Anyone who sees one
// delivery has a body and its HMAC, and can guess a short secret offline.
const minSecret = 32

type fileConfig struct {
	Webhooks []struct {
		Name       string   `json:"name"`
		URL        string   `json:"url"`
		Repos      []string `json:"repos"`
		SecretFile string   `json:"secret_file"`
	} `json:"webhooks"`
}

// LoadConfig reads the webhook configuration at path and the secret files it
// names. It refuses unknown and duplicate members and trailing data, and a
// null reads as an empty value, which validation refuses.
func LoadConfig(path string) ([]Webhook, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: The path comes only from the operator's -webhooks flag.
	if err != nil {
		return nil, fmt.Errorf("eventbridge: %w", err)
	}
	var fc fileConfig
	if err := json.Unmarshal(b, &fc, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrConfig, path, err)
	}
	if len(fc.Webhooks) == 0 {
		return nil, fmt.Errorf("%w: %s: no webhooks", ErrConfig, path)
	}
	hooks := make([]Webhook, 0, len(fc.Webhooks))
	seen := map[string]bool{}
	for _, f := range fc.Webhooks {
		w := Webhook{Name: f.Name, URL: f.URL, Repos: f.Repos}
		if !webhookName.MatchString(w.Name) {
			return nil, fmt.Errorf("%w: webhook name %q", ErrConfig, w.Name)
		}
		if seen[w.Name] {
			return nil, fmt.Errorf("%w: webhook %q twice", ErrConfig, w.Name)
		}
		seen[w.Name] = true
		if err := checkURL(w.URL); err != nil {
			return nil, fmt.Errorf("%w: webhook %q: %w", ErrConfig, w.Name, err)
		}
		if len(w.Repos) == 0 {
			return nil, fmt.Errorf("%w: webhook %q has no repos", ErrConfig, w.Name)
		}
		for _, p := range w.Repos {
			if err := checkPattern(p); err != nil {
				return nil, fmt.Errorf("%w: webhook %q: %w", ErrConfig, w.Name, err)
			}
		}
		if f.SecretFile == "" {
			return nil, fmt.Errorf("%w: webhook %q has no secret_file", ErrConfig, w.Name)
		}
		s, err := os.ReadFile(f.SecretFile)
		if err != nil {
			return nil, fmt.Errorf("eventbridge: webhook %q secret: %w", w.Name, err)
		}
		if w.secret = bytes.TrimRight(s, " \t\r\n"); len(w.secret) < minSecret {
			return nil, fmt.Errorf("%w: webhook %q secret file %s has %d bytes, need at least %d", ErrConfig, w.Name, f.SecretFile, len(w.secret), minSecret)
		}
		hooks = append(hooks, w)
	}
	return hooks, nil
}

// checkURL allows http, because in-cluster Tekton and Flux receivers are
// usually plain http services. Its errors never quote the URL, which may hold
// a password or a token.
func checkURL(s string) error {
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return errors.New("url doesn't parse")
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("url isn't http or https")
	case u.Hostname() == "":
		return errors.New("url has no host")
	case u.User != nil:
		return errors.New("url has a user")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#"):
		return errors.New("url has a query or fragment")
	}
	return nil
}

func checkPattern(p string) error {
	org, repo, ok := strings.Cut(p, "/")
	if !ok {
		return fmt.Errorf("repos pattern %q isn't <org>/<repo> or <org>/*", p)
	}
	if repo == "*" {
		return names.CheckOrg(org)
	}
	return errors.Join(names.CheckOrg(org), names.CheckRepo(repo))
}
