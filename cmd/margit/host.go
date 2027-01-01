package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

// globals holds the flags every command takes.
type globals struct {
	env
	host string
	json bool
}

// hostFlag is the value of --host. It refuses a value that starts with "-", which no host
// does. In "--host --dry-run --host H" the first --host takes --dry-run as its value, and a
// plain string flag would then keep only H and lose --dry-run.
type hostFlag string

func (h *hostFlag) String() string { return string(*h) }
func (h *hostFlag) Type() string   { return "string" }

func (h *hostFlag) Set(v string) error {
	if strings.HasPrefix(v, "-") {
		return errors.New(`a host can't start with "-"`)
	}
	*h = hostFlag(v)
	return nil
}

const (
	schemeHTTPS = "https"
	schemeHTTP  = "http"
)

// normalizeHost turns a host value into the key scheme://host[:port]. A bare
// host means https, and http is accepted only for a loopback address.
func normalizeHost(v string) (string, error) {
	raw := v
	if !strings.Contains(v, "://") {
		raw = "https://" + v
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", usagef("host %q: %w", v, err)
	}
	if u.Scheme != schemeHTTPS && u.Scheme != schemeHTTP {
		return "", usagef("host %q: scheme must be https", v)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", usagef("host %q: only a host and a port are allowed", v)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", usagef("host %q: no host name", v)
	}
	// url.Parse unescapes %25 in a host and an IPv6 zone, which the key
	// couldn't carry back.
	if strings.Contains(host, "%") {
		return "", usagef("host %q: escapes and zones are not allowed", v)
	}
	if u.Scheme == schemeHTTP && !isLoopback(host) {
		return "", usagef("host %q: http is allowed only for a loopback address", v)
	}
	port := u.Port()
	if (u.Scheme == schemeHTTPS && port == "443") || (u.Scheme == schemeHTTP && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// cred is the chosen host, its token and where the token came from.
type cred struct {
	host, token, source string
}

// target returns the chosen host and its token
// (docs/adr/0041-cli-login-and-git-credentials.md). MARGIT_TOKEN applies
// only to the host in MARGIT_HOST, and there the store isn't read.
func (g *globals) target(ctx context.Context) (cred, error) {
	return g.targetFor(ctx, "")
}

var errDifferentHost = errors.New("the saved approval is for a different host")

// targetFor checks a saved origin before any refresh, which itself contacts
// storage. An empty origin lets the caller choose any host.
func (g *globals) targetFor(ctx context.Context, origin string) (cred, error) {
	envHost, envToken := g.getenv("MARGIT_HOST"), g.getenv("MARGIT_TOKEN")
	if envToken != "" && envHost == "" {
		return cred{}, usagef("MARGIT_TOKEN needs MARGIT_HOST")
	}
	if envToken != "" {
		host, err := g.chosenHost(nil)
		if err != nil {
			return cred{}, err
		}
		eh, err := normalizeHost(envHost)
		if err != nil {
			return cred{}, err
		}
		if origin != "" && origin != host {
			return cred{}, errDifferentHost
		}
		if eh == host {
			return cred{host, envToken, "MARGIT_TOKEN"}, nil
		}
	}
	s, err := g.store()
	if err != nil {
		return cred{}, err
	}
	h, err := s.load()
	if err != nil {
		return cred{}, err
	}
	host, err := g.chosenHost(h)
	if err != nil {
		return cred{}, err
	}
	if origin != "" && origin != host {
		return cred{}, errDifferentHost
	}
	e := h.Hosts[host]
	if e == nil {
		return cred{host: host}, nil
	}
	sec, err := e.secret(ctx, host)
	if err != nil {
		return cred{}, err
	}
	if sec.RefreshToken != "" && needsRefresh(sec.Token) {
		if sec.Token, err = g.refresh(ctx, s, host); err != nil {
			return cred{}, err
		}
	}
	return cred{host, sec.Token, s.source(e)}, nil
}

// chosenHost returns --host, then MARGIT_HOST, then the only host in h.
func (g *globals) chosenHost(h *hostsFile) (string, error) {
	if v := cmp.Or(g.host, g.getenv("MARGIT_HOST")); v != "" {
		return normalizeHost(v)
	}
	if h != nil && len(h.Hosts) == 1 {
		for host := range h.Hosts {
			// A key from the file obeys the same rules as --host.
			if key, err := normalizeHost(host); err != nil || key != host {
				return "", fmt.Errorf("%q in hosts.json is not a host key", host)
			}
			return host, nil
		}
	}
	if h != nil && len(h.Hosts) > 1 {
		return "", usagef("several hosts are logged in: use --host or MARGIT_HOST")
	}
	return "", usagef("no host: use --host or MARGIT_HOST, or run margit auth login")
}

// newHTTPClient bounds connecting and waiting for headers, so a stalled server
// can't hang a command. A zero header timeout waits as long as the server
// needs, for verify.
func newHTTPClient(headerTimeout time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		IdleConnTimeout:       90 * time.Second,
	}}
}

// headerTimeout is the response header timeout of every request except verify,
// account changes and approvals.
const headerTimeout = 60 * time.Second

// client returns a Storage API client for the chosen host.
func (g *globals) client(ctx context.Context) (*client.Client, error) {
	c, err := g.target(ctx)
	if err != nil {
		return nil, err
	}
	return client.New(c.host, staticToken(c.token), newHTTPClient(headerTimeout)), nil
}

func staticToken(token string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return token, nil }
}
