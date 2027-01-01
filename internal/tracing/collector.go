package tracing

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const protobufType = "application/x-protobuf"

// ErrRead matches errors from New and Validate when a PEM file can't be read.
// Invalid settings, including malformed PEM data, don't match it.
var ErrRead = errors.New("tracing: cannot read collector file")

// readError matches ErrRead without wrapping the os error, which holds the path.
type readError string

func (e readError) Error() string { return string(e) }

func (readError) Is(target error) bool { return target == ErrRead }

type collectorTransport struct {
	endpoint string
	address  string
	config   *tls.Config
}

// newCollector only checks local settings. File names, URL contents and
// diagnostics from the TLS library must not reach logs.
func newCollector(origin, caFile, certFile, keyFile string) (*collectorTransport, error) {
	if origin == "" && caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || origin != "https://"+u.Host || !validHost(u.Hostname(), strings.HasPrefix(u.Host, "[")) || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("tracing: collector must be an HTTPS origin")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, errors.New("tracing: invalid collector port")
	}
	if caFile == "" || certFile == "" || keyFile == "" {
		return nil, errors.New("tracing: collector requires CA, client certificate and key files")
	}
	roots := x509.NewCertPool()
	cas, err := os.ReadFile(caFile) // #nosec G304 -- Only the operator supplies this path at startup.
	if err != nil {
		return nil, readError("tracing: invalid collector CA file")
	}
	if !certificates(cas, roots) {
		return nil, errors.New("tracing: invalid collector CA file")
	}
	chain, err := os.ReadFile(certFile) // #nosec G304 -- Only the operator supplies this path at startup.
	if err != nil {
		return nil, readError("tracing: invalid collector client certificate file")
	}
	if !certificates(chain, nil) {
		return nil, errors.New("tracing: invalid collector client certificate file")
	}
	key, err := os.ReadFile(keyFile) // #nosec G304 -- Only the operator supplies this path at startup.
	if err != nil {
		return nil, readError("tracing: invalid collector client key file")
	}
	block, rest := decodeBlock(bytes.TrimSpace(key))
	if block == nil || len(rest) != 0 || (block.Type != "PRIVATE KEY" && block.Type != "RSA PRIVATE KEY" && block.Type != "EC PRIVATE KEY") {
		return nil, errors.New("tracing: invalid collector client key file")
	}
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		return nil, errors.New("tracing: invalid collector client certificate and key pair")
	}
	return &collectorTransport{
		endpoint: origin + "/v1/traces",
		address:  net.JoinHostPort(u.Hostname(), port),
		config:   &tls.Config{ServerName: u.Hostname(), RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12},
	}, nil
}

func validHost(host string, brackets bool) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Is6() == brackets && ip.Zone() == ""
	}
	host = strings.TrimSuffix(host, ".")
	if brackets || len(host) > 253 || strings.Trim(host, ".0123456789") == "" {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.Trim(label, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != "" {
			return false
		}
	}
	return true
}

// pem.Decode skips garbage and malformed blocks before a valid one.
func decodeBlock(data []byte) (*pem.Block, []byte) {
	b, rest := pem.Decode(data)
	const start = "-----BEGIN "
	if b == nil || len(b.Headers) != 0 || !bytes.HasPrefix(data, []byte(start)) || bytes.Count(data[:len(data)-len(rest)], []byte(start)) != 1 {
		return nil, nil
	}
	return b, bytes.TrimSpace(rest)
}

// Parse every certificate, including intermediates that X509KeyPair leaves
// unchecked. Certificate lifetime is checked only in the handshake.
func certificates(data []byte, roots *x509.CertPool) bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return false
	}
	for len(data) != 0 {
		b, rest := decodeBlock(data)
		if b == nil || b.Type != "CERTIFICATE" {
			return false
		}
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return false
		}
		if roots != nil {
			if !cert.IsCA {
				return false
			}
			roots.AddCert(cert)
		}
		data = rest
	}
	return true
}

// send uses a fresh connection for one HTTP/1.1 exchange. No redirects,
// automatic retries, compression or proxy settings enter this path.
func (c *collectorTransport) send(ctx context.Context, d *recording) (rejected int64, confirmed bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body, ok := d.marshalOTLP()
	if !ok {
		return 0, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, false
	}
	req.Close = true
	req.Header.Set("Content-Type", protobufType)
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.address)
	if err != nil {
		return 0, false
	}
	defer func() { _ = raw.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		return 0, false
	}

	// A server can complete ordinary TLS without asking for the client
	// certificate. Send it no trace in that case.
	config := c.config.Clone()
	requested := false
	config.GetClientCertificate = func(info *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		cert := &config.Certificates[0]
		requested = true
		return cert, info.SupportsCertificate(cert)
	}
	conn := tls.Client(raw, config)
	if conn.HandshakeContext(ctx) != nil || !requested || req.Write(conn) != nil {
		return 0, false
	}
	return d.readReply(conn, req)
}

func (d *recording) readReply(conn io.Reader, req *http.Request) (rejected int64, confirmed bool) {
	header := &io.LimitedReader{R: conn, N: maxResponse}
	reader := bufio.NewReader(header)
	resp, err := http.ReadResponse(reader, req)
	// Informational and final headers share one budget.
	for err == nil && resp.StatusCode/100 == 1 && resp.StatusCode != http.StatusSwitchingProtocols {
		_ = resp.Body.Close()
		resp, err = http.ReadResponse(reader, req)
	}
	if err != nil {
		return 0, false
	}
	defer func() {
		// Never drain a rejected or oversized response from the network.
		header.N = 0
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Encoding")) != 0 || resp.ContentLength > maxResponse {
		return 0, false
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != protobufType {
		return 0, false
	}
	// The buffered reader may already hold part of the body. Apply
	// the body limit to the decoded payload including those bytes.
	header.N = math.MaxInt64
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	// Trailers would allow fields outside the initial header budget.
	if err != nil || len(resp.Trailer) != 0 {
		return 0, false
	}
	return d.rejectedSpans(body)
}
