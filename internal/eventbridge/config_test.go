package eventbridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testSecret has the least length LoadConfig accepts.
const testSecret = "webhook secret only for testing!"

// writeConfig writes a secret file and a config whose secret_file values
// SECRET stands for, and returns the config path.
func writeConfig(t *testing.T, config, secret string) string {
	t.Helper()
	dir := t.TempDir()
	sf := filepath.Join(dir, "secret")
	if err := os.WriteFile(sf, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "webhooks.json")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(config, "SECRET", sf)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfig(t *testing.T) {
	p := writeConfig(t, `{"webhooks": [
		{"name": "tekton", "url": "http://el-push.ci.svc:8080", "repos": ["acme/*", "infra/fleet"], "secret_file": "SECRET"},
		{"name": "flux", "url": "https://flux.example.com/hook/abc", "repos": ["infra/fleet"], "secret_file": "SECRET"}
	]}`, testSecret+"\n")
	hooks, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 2 || hooks[0].Name != "tekton" || hooks[1].URL != "https://flux.example.com/hook/abc" {
		t.Fatalf("hooks = %+v", hooks)
	}
	if string(hooks[0].secret) != testSecret {
		t.Fatalf("secret = %q, want trailing whitespace trimmed", hooks[0].secret)
	}
	for _, c := range []struct {
		org, repo string
		want      bool
	}{
		{"acme", "app", true},
		{"infra", "fleet", true},
		{"infra", "other", false},
		{"acmex", "app", false},
	} {
		if got := hooks[0].Matches(c.org, c.repo); got != c.want {
			t.Errorf("Matches(%s/%s) = %v, want %v", c.org, c.repo, got, c.want)
		}
	}
}

func TestLoadConfigRefuses(t *testing.T) {
	hook := func(fields string) string {
		return `{"webhooks": [{` + fields + `}]}`
	}
	const ok = `"name": "a", "url": "http://r.svc", "repos": ["o/r"], "secret_file": "SECRET"`
	for name, config := range map[string]string{
		"unknown member":    hook(ok + `, "insecure": true`),
		"unknown top-level": `{"webhooks": [{` + ok + `}], "retries": 3}`,
		"duplicate member":  hook(ok + `, "name": "b"`),
		"trailing data":     hook(ok) + ` {}`,
		"no webhooks":       `{"webhooks": []}`,
		"null webhooks":     `{"webhooks": null}`,
		"not an object":     `[]`,
		"bad name":          hook(`"name": "A_b", "url": "http://r.svc", "repos": ["o/r"], "secret_file": "SECRET"`),
		"null name":         hook(`"name": null, "url": "http://r.svc", "repos": ["o/r"], "secret_file": "SECRET"`),
		"repeated name":     `{"webhooks": [{` + ok + `}, {` + ok + `}]}`,
		"ftp url":           hook(`"name": "a", "url": "ftp://r.svc", "repos": ["o/r"], "secret_file": "SECRET"`),
		"no host":           hook(`"name": "a", "url": "http:///hook", "repos": ["o/r"], "secret_file": "SECRET"`),
		"port only":         hook(`"name": "a", "url": "http://:8080/hook", "repos": ["o/r"], "secret_file": "SECRET"`),
		"empty brackets":    hook(`"name": "a", "url": "http://[]/hook", "repos": ["o/r"], "secret_file": "SECRET"`),
		"user in url":       hook(`"name": "a", "url": "http://u:p@r.svc", "repos": ["o/r"], "secret_file": "SECRET"`),
		"query":             hook(`"name": "a", "url": "http://r.svc/?token=x", "repos": ["o/r"], "secret_file": "SECRET"`),
		"fragment":          hook(`"name": "a", "url": "http://r.svc/#x", "repos": ["o/r"], "secret_file": "SECRET"`),
		"empty fragment":    hook(`"name": "a", "url": "http://r.svc/#", "repos": ["o/r"], "secret_file": "SECRET"`),
		"empty query":       hook(`"name": "a", "url": "http://r.svc/?", "repos": ["o/r"], "secret_file": "SECRET"`),
		"no repos":          hook(`"name": "a", "url": "http://r.svc", "repos": [], "secret_file": "SECRET"`),
		"null repos":        hook(`"name": "a", "url": "http://r.svc", "repos": null, "secret_file": "SECRET"`),
		"bare org":          hook(`"name": "a", "url": "http://r.svc", "repos": ["o"], "secret_file": "SECRET"`),
		"wildcard org":      hook(`"name": "a", "url": "http://r.svc", "repos": ["*/r"], "secret_file": "SECRET"`),
		"bad repo":          hook(`"name": "a", "url": "http://r.svc", "repos": ["o/R"], "secret_file": "SECRET"`),
		"partial wildcard":  hook(`"name": "a", "url": "http://r.svc", "repos": ["o/r*"], "secret_file": "SECRET"`),
		"no secret file":    hook(`"name": "a", "url": "http://r.svc", "repos": ["o/r"]`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadConfig(writeConfig(t, config, testSecret)); !errors.Is(err, ErrConfig) {
				t.Fatalf("LoadConfig = %v, want ErrConfig", err)
			}
		})
	}
}

func TestLoadConfigHidesURL(t *testing.T) {
	for _, u := range []string{
		"https://r.svc/hook?token=t0ps3cret",
		"ftp://user:t0ps3cret@r.svc",
		"http://user:t0ps3cret@",
		"http://user:t0ps3cret@r.svc:badport",
	} {
		config := `{"webhooks": [{"name": "a", "url": "` + u + `", "repos": ["o/r"], "secret_file": "SECRET"}]}`
		_, err := LoadConfig(writeConfig(t, config, testSecret))
		if !errors.Is(err, ErrConfig) || strings.Contains(err.Error(), "t0ps3cret") {
			t.Errorf("LoadConfig(%s) = %v, want ErrConfig without the URL", u, err)
		}
	}
}

func TestLoadConfigSecretFile(t *testing.T) {
	const config = `{"webhooks": [{"name": "a", "url": "http://r.svc", "repos": ["o/r"], "secret_file": "SECRET"}]}`
	for _, secret := range []string{" \n", testSecret[1:] + "\n"} {
		_, err := LoadConfig(writeConfig(t, config, secret))
		if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), `webhook "a"`) || !strings.Contains(err.Error(), "at least 32") {
			t.Errorf("secret %q: %v, want ErrConfig with the webhook and the limit", secret, err)
		}
	}
	p := writeConfig(t, config, testSecret)
	if err := os.Remove(filepath.Join(filepath.Dir(p), "secret")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing secret: %v, want ErrNotExist", err)
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing config: %v, want ErrNotExist", err)
	}
}

func FuzzLoadConfig(f *testing.F) {
	f.Add(`{"webhooks": [{"name": "a", "url": "http://r.svc", "repos": ["o/*", "o/r"], "secret_file": "SECRET"}]}`)
	f.Add(`{"webhooks": [{"name": "a", "name": "a"}]}`)
	f.Add(`{"webhooks": null}`)
	for _, u := range []string{"ftp://r.svc", "http://", "http://u:p@r.svc", "http://r.svc?q", "http://r.svc#f", "http://r.svc:port"} {
		f.Add(`{"webhooks": [{"name": "a", "url": "` + u + `", "repos": ["o/r"], "secret_file": "SECRET"}]}`)
	}
	for _, rest := range []string{`"repos": []`, `"repos": ["o"]`, `"repos": ["o/r"]`, `"repos": ["o/r"], "secret_file": "/missing"`} {
		f.Add(`{"webhooks": [{"name": "a", "url": "http://r.svc", ` + rest + `}]}`)
	}
	f.Add(`{"webhooks": [{"name": "a", "url": "http://r.svc", "repos": ["o/r"], "secret_file": "SECRET"}, {"name": "a"}]}`)
	dir := f.TempDir()
	sf := filepath.Join(dir, "secret")
	if err := os.WriteFile(sf, []byte(testSecret), 0o600); err != nil {
		f.Fatal(err)
	}
	p := filepath.Join(dir, "webhooks.json")
	f.Fuzz(func(t *testing.T, config string) {
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(config, "SECRET", sf)), 0o600); err != nil {
			t.Fatal(err)
		}
		hooks, err := LoadConfig(p)
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, w := range hooks {
			if !webhookName.MatchString(w.Name) || seen[w.Name] || checkURL(w.URL) != nil || len(w.Repos) == 0 || len(w.secret) < minSecret {
				t.Fatalf("LoadConfig accepted %+v", w)
			}
			seen[w.Name] = true
			for _, r := range w.Repos {
				if checkPattern(r) != nil {
					t.Fatalf("LoadConfig accepted pattern %q", r)
				}
			}
		}
	})
}
