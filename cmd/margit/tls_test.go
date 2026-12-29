package main

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

// TestTLS checks the clients the CLI uses for margit and for the identity
// provider. Each must refuse a certificate no system root signed, and must
// offer nothing below TLS 1.2 and no cipher suite Go lists as insecure.
func TestTLS(t *testing.T) {
	for name, c := range map[string]*http.Client{
		"api": newHTTPClient(0), "login": hostClient(), "identity provider": (&globals{}).idpClient(),
		"forge": (&globals{}).forgeHTTPClient(),
	} {
		t.Run(name, func(t *testing.T) {
			var hello atomic.Pointer[tls.ClientHelloInfo]
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("a request got through without a trusted certificate")
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				hello.Store(h)
				return nil, nil //nolint:nilnil // Documented to keep the server's config.
			}}
			srv.StartTLS()
			defer srv.Close()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
				t.Errorf("error %v, want a certificate verification error", err)
			}
			h := hello.Load()
			if h == nil {
				t.Fatal("the client sent no handshake")
			}
			if v := slices.Min(h.SupportedVersions); v < tls.VersionTLS12 {
				t.Errorf("the client offers %s", tls.VersionName(v))
			}
			for _, s := range tls.InsecureCipherSuites() {
				if slices.Contains(h.CipherSuites, s.ID) {
					t.Errorf("the client offers %s", s.Name)
				}
			}
		})
	}
}
