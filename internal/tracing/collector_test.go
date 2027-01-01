package tracing

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type identity struct {
	cert, key string
	pool      *x509.CertPool
}

func writeFile(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func makeIdentity(t *testing.T, ca bool, expires time.Time) identity {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: expires,
		BasicConstraintsValid: true, IsCA: ca, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	if ca {
		template.KeyUsage |= x509.KeyUsageCertSign
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(cert) {
		t.Fatal("invalid fixture certificate")
	}
	return identity{writeFile(t, cert), writeFile(t, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})), pool}
}

func TestCollectorSettings(t *testing.T) {
	if c, err := newCollector("", "", "", ""); err != nil || c != nil {
		t.Fatal("enabled without settings")
	}
	ca := makeIdentity(t, true, time.Now().Add(time.Hour))
	client := makeIdentity(t, false, time.Now().Add(-time.Hour))
	for origin, want := range map[string]string{
		"https://collector.pilot.svc": "collector.pilot.svc:443",
		"https://127.0.0.1:4318":      "127.0.0.1:4318",
		"https://[::1]:4318":          "[::1]:4318",
	} {
		c, err := newCollector(origin, ca.cert, client.cert, client.key)
		if err != nil || c.address != want || c.endpoint != origin+"/v1/traces" {
			t.Errorf("valid origin %q with expired client certificate: %v", origin, err)
		}
	}
	for _, origin := range []string{"", "http://private", "https://", "https://private:", "https://private:0", "https://private:65536", "https://private:abc", "https://user@private", "https://private/", "https://private/path", "https://private?", "https://private#", "https://private?token=secret", "https://[private]", "https://private..svc", "https://-private", "https://127.1", "https://::1", "https://[fe80::1%25eth0]"} {
		if c, err := newCollector(origin, ca.cert, client.cert, client.key); c != nil || err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("accepted or disclosed invalid origin %q", origin)
		}
	}
	bad := writeFile(t, []byte("private"))
	pemData, err := os.ReadFile(ca.cert)
	if err != nil {
		t.Fatal(err)
	}
	junk := writeFile(t, append([]byte("private\n"), pemData...))
	malformed := writeFile(t, append(pemData, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("private")})...))
	for _, files := range [][3]string{
		{"", client.cert, client.key},
		{ca.cert, "", client.key},
		{ca.cert, client.cert, ""},
		{bad, client.cert, client.key},
		{junk, client.cert, client.key},
		{malformed, client.cert, client.key},
		{client.cert, client.cert, client.key},
		{ca.cert, bad, client.key},
		{ca.cert, client.cert, bad},
		{ca.cert, client.cert, ca.key},
	} {
		if c, err := newCollector("https://collector", files[0], files[1], files[2]); c != nil || err == nil || strings.Contains(err.Error(), "private") {
			t.Error("accepted or disclosed invalid files")
		}
	}
}

func TestCollectorReadErrors(t *testing.T) {
	ca := makeIdentity(t, true, time.Now().Add(time.Hour))
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	malformed := writeFile(t, []byte("private"))
	missing := filepath.Join(t.TempDir(), "private")
	// A directory exists but can't be read as a file, even by root.
	directory := t.TempDir()

	const (
		badCA   = "tracing: invalid collector CA file"
		badCert = "tracing: invalid collector client certificate file"
		badKey  = "tracing: invalid collector client key file"
	)
	for _, tt := range []struct {
		name   string
		change func(*Config)
		want   string
		read   bool
	}{
		{"missing CA", func(c *Config) { c.CAFile = missing }, badCA, true},
		{"unreadable CA", func(c *Config) { c.CAFile = directory }, badCA, true},
		{"malformed CA", func(c *Config) { c.CAFile = malformed }, badCA, false},
		{"missing certificate", func(c *Config) { c.CertFile = missing }, badCert, true},
		{"unreadable certificate", func(c *Config) { c.CertFile = directory }, badCert, true},
		{"malformed certificate", func(c *Config) { c.CertFile = malformed }, badCert, false},
		{"missing key", func(c *Config) { c.KeyFile = missing }, badKey, true},
		{"unreadable key", func(c *Config) { c.KeyFile = directory }, badKey, true},
		{"malformed key", func(c *Config) { c.KeyFile = malformed }, badKey, false},
		{"mismatched key", func(c *Config) { c.KeyFile = ca.key }, "tracing: invalid collector client certificate and key pair", false},
		{"percentage before files", func(c *Config) { c.Percent, c.CAFile = 101, missing }, "tracing: sample percentage must be between 1 and 100", false},
		{"origin before files", func(c *Config) { c.Collector, c.CAFile = "http://private", missing }, "tracing: collector must be an HTTPS origin", false},
		{"unset key before files", func(c *Config) { c.CAFile, c.KeyFile = missing, "" }, "tracing: collector requires CA, client certificate and key files", false},
		{"malformed CA before missing certificate", func(c *Config) { c.CAFile, c.CertFile = malformed, missing }, badCA, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Collector: "https://collector", CAFile: ca.cert, CertFile: client.cert, KeyFile: client.key, Percent: 1}
			tt.change(&cfg)
			r, err := New(cfg, nil)
			if r != nil {
				_ = r.Stop()
				t.Fatal("accepted invalid settings")
			}
			for _, err := range []error{err, Validate(cfg)} {
				if err == nil || err.Error() != tt.want || errors.Is(err, ErrRead) != tt.read {
					t.Errorf("got %v, want %q with ErrRead %t", err, tt.want, tt.read)
				}
				if _, ok := errors.AsType[*fs.PathError](err); ok {
					t.Error("exposed the file error")
				}
			}
		})
	}
}

func collectorServer(t *testing.T, client identity, handler http.HandlerFunc) (Config, *httptest.Server) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	t.Cleanup(srv.Close)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if client.pool != nil {
		srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: client.pool}
	}
	srv.StartTLS()
	ca := writeFile(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	return Config{Collector: srv.URL, CAFile: ca, CertFile: client.cert, KeyFile: client.key, Percent: 100}, srv
}

func testCollector(t *testing.T, client identity, handler http.HandlerFunc) (*collectorTransport, *httptest.Server) {
	t.Helper()
	cfg, srv := collectorServer(t, client, handler)
	c, err := newCollector(cfg.Collector, cfg.CAFile, cfg.CertFile, cfg.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func sealed(t *testing.T) *recording {
	t.Helper()
	r := recorder(t)
	tr := r.Start(push)
	tr.Step("git.receive-pack").End()
	tr.End("committed", true)
	return next(t, r)
}

func TestCollectorSend(t *testing.T) {
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	d := sealed(t)
	want, _ := d.marshalOTLP()
	for _, env := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "HTTPS_PROXY"} {
		t.Setenv(env, "http://127.0.0.1:1/private")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=private")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_INSECURE", "true")
	var calls atomic.Int32
	c, _ := testCollector(t, client, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(b, want) || r.Method != http.MethodPost || r.RequestURI != "/v1/traces" || r.Header.Get("Content-Type") != protobufType || len(r.TLS.VerifiedChains) == 0 {
			t.Error("unexpected request or missing client authentication")
		}
		for _, name := range []string{"Cookie", "Authorization", "Content-Encoding", "Accept-Encoding", "Traceparent", "Tracestate", "Baggage"} {
			if len(r.Header.Values(name)) != 0 {
				t.Errorf("unexpected %s", name)
			}
		}
		w.Header().Set("Content-Type", protobufType)
		switch n {
		case 1:
			w.WriteHeader(http.StatusOK)
		case 2:
			_, _ = w.Write([]byte{10, 2, 8, 1})
		case 3:
			w.Header().Set("Location", "/private")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case 4:
			w.Header().Set("Retry-After", "0")
			http.Error(w, "private", http.StatusServiceUnavailable)
		case 5:
			panic(http.ErrAbortHandler)
		default:
			t.Error("unexpected retry")
		}
	})
	for _, path := range []string{client.cert, client.key} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		rejected, confirmed := c.send(t.Context(), d)
		if confirmed != (i < 2) || (rejected == 1) != (i == 1) || calls.Load() != int32(i+1) {
			t.Fatalf("send %d, confirmed %t, rejected %d, calls %d", i, confirmed, rejected, calls.Load())
		}
	}
}

func TestCollectorTLS(t *testing.T) {
	d := sealed(t)
	fail := func(http.ResponseWriter, *http.Request) { t.Error("trace sent without mutual authentication") }
	valid := makeIdentity(t, false, time.Now().Add(time.Hour))
	c, srv := testCollector(t, valid, fail)
	c.config.ServerName = "wrong.invalid"
	if _, ok := c.send(t.Context(), d); ok {
		t.Fatal("ignored hostname")
	}
	c.config.ServerName = srv.Certificate().IPAddresses[0].String()
	c.config.RootCAs = valid.pool
	if _, ok := c.send(t.Context(), d); ok {
		t.Fatal("ignored CA")
	}
	expired := makeIdentity(t, false, time.Now().Add(-time.Hour))
	c, _ = testCollector(t, expired, fail)
	if _, ok := c.send(t.Context(), d); ok {
		t.Fatal("expired client cert delivered a trace")
	}
	valid.pool = nil
	c, _ = testCollector(t, valid, fail)
	if _, ok := c.send(t.Context(), d); ok {
		t.Fatal("collector without client authentication")
	}
}

func TestCollectorDeadline(t *testing.T) {
	d := sealed(t)
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	done := make(chan struct{})
	defer close(done)
	c, _ := testCollector(t, client, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", protobufType)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-done:
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	start := time.Now()
	if _, ok := c.send(t.Context(), d); ok {
		t.Fatal("accepted stalled reply")
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 4*time.Second {
		t.Fatalf("send took %v", elapsed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := c.send(ctx, d); ok {
		t.Fatal("accepted canceled send")
	}
}

const replyHeader = "HTTP/1.1 200 OK\r\nContent-Type: application/x-protobuf\r\n"

func TestCollectorReply(t *testing.T) {
	d := sealed(t)
	req := &http.Request{Method: http.MethodPost}
	const interim = "HTTP/1.1 103 Early Hints\r\n\r\n"
	const head = interim + replyHeader + "X-Pad: "
	const end = "\r\nContent-Length: 0\r\n\r\n"
	padded := head + strings.Repeat("x", maxResponse-len(head)-len(end))
	const chunked = replyHeader + "Transfer-Encoding: chunked\r\n\r\n"
	// Repeated unknown varint fields make a valid protobuf at the limit.
	body := strings.Repeat("\x10\x01", maxResponse/2)
	for _, raw := range []string{
		padded + end,
		chunked + "0\r\n\r\n",
		chunked + "4000\r\n" + body + "\r\n0\r\n\r\n",
	} {
		if n, ok := d.readReply(strings.NewReader(raw), req); !ok || n != 0 {
			t.Error("valid reply not confirmed")
		}
	}
	for i, raw := range []string{
		padded + "x" + end,
		strings.Repeat(interim, 1024) + replyHeader + "\r\n",
		"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n",
		replyHeader + "Content-Type: application/json\r\n\r\n",
		replyHeader + "Content-Encoding: gzip\r\n\r\n",
		replyHeader + "Content-Length: 2\r\n\r\n",
		replyHeader + "Content-Length: 16386\r\n\r\n" + body + "\x10\x01",
		chunked + "0\r\nX-Private: diagnostic\r\n\r\n",
		chunked + "1\r\n",
		chunked + "4002\r\n" + body + "\x10\x01\r\n0\r\n\r\n",
	} {
		if _, ok := d.readReply(strings.NewReader(raw), req); ok {
			t.Errorf("confirmed invalid reply %d", i)
		}
	}
	// Closing an oversized chunked body normally drains it.
	r := strings.NewReader(chunked + "10000\r\n" + strings.Repeat(body, 4) + "\r\n0\r\n\r\n")
	if _, ok := d.readReply(r, req); ok || r.Len() < maxResponse {
		t.Fatal("accepted or drained an oversized body")
	}
}

func FuzzCollectorReply(f *testing.F) {
	f.Add(replyHeader + "Content-Length: 0\r\n\r\n")
	f.Add(replyHeader + "Transfer-Encoding: chunked\r\n\r\n4\r\n\x0a\x02\x08\x01\r\n0\r\n\r\n")
	f.Fuzz(func(t *testing.T, raw string) {
		d := recording{n: 1}
		n, ok := d.readReply(strings.NewReader(raw), &http.Request{Method: http.MethodPost})
		if n < 0 || n > 2 || (!ok && n != 0) {
			t.Error("invalid rejection count")
		}
	})
}
