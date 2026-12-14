package main

import (
	"context"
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

// target returns the chosen host and its token.
// MARGIT_TOKEN applies only to the host in MARGIT_HOST
// (docs/adr/0041-cli-login-and-git-credentials.md).
func (g *globals) target() (host, token string, err error) {
	envHost, envToken := g.getenv("MARGIT_HOST"), g.getenv("MARGIT_TOKEN")
	if envToken != "" && envHost == "" {
		return "", "", usagef("MARGIT_TOKEN needs MARGIT_HOST")
	}
	chosen := g.host
	if chosen == "" {
		chosen = envHost
	}
	if chosen == "" {
		return "", "", usagef("no host: use --host or MARGIT_HOST")
	}
	if host, err = normalizeHost(chosen); err != nil {
		return "", "", err
	}
	if envToken != "" {
		eh, err := normalizeHost(envHost)
		if err != nil {
			return "", "", err
		}
		if eh == host {
			token = envToken
		}
	}
	return host, token, nil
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

// headerTimeout is the response header timeout of every request but verify.
const headerTimeout = 60 * time.Second

// client returns a Storage API client for the chosen host.
func (g *globals) client() (*client.Client, error) {
	host, token, err := g.target()
	if err != nil {
		return nil, err
	}
	return client.New(host, staticToken(token), newHTTPClient(headerTimeout)), nil
}

func staticToken(token string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return token, nil }
}
