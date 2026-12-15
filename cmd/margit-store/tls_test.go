package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/eventbridge"
)

// TestOutboundTLS checks the outbound clients of margit-store against a
// server whose certificate no system root signed. The client must refuse it,
// and its handshake must offer nothing below TLS 1.2 and no cipher suite Go
// lists as insecure.
func TestOutboundTLS(t *testing.T) {
	isolate(t)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")

	for name, call := range map[string]func(t *testing.T, url string) error{
		"s3": func(t *testing.T, url string) error {
			t.Helper()
			return storeGet(t, storeConfig{store: storeS3, bucket: "b", s3Endpoint: url, s3PathStyle: true})
		},
		// Only the token request is tested. It comes first and fails, so the
		// request to Google, whose address is fixed, is never sent.
		"gcs": func(t *testing.T, url string) error {
			t.Helper()
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, url))
			return storeGet(t, storeConfig{store: storeGCS, bucket: "b"})
		},
		"identity provider": func(t *testing.T, url string) error {
			t.Helper()
			return get(t, oidc.NewHTTPClient(), url)
		},
		"webhook": func(t *testing.T, url string) error {
			t.Helper()
			return eventbridge.NewSender("test").Send(t.Context(), eventbridge.Webhook{Name: "w", URL: url}, "id", nil)
		},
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

			err := call(t, srv.URL)
			// oauth2 doesn't wrap the error of a token request, so only the text
			// is left for GCS.
			if err == nil || !strings.Contains(err.Error(), "tls: failed to verify certificate") {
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

func storeGet(t *testing.T, c storeConfig) error {
	t.Helper()
	st, err := newStore(t.Context(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	o, err := st.Get(ctx, "k", "")
	if err == nil {
		_ = o.Body.Close()
	}
	return err
}

func get(t *testing.T, c *http.Client, url string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

// serviceAccount writes Google credentials whose token endpoint is url.
func serviceAccount(t *testing.T, url string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "t@example.com", "private_key_id": "1", "token_uri": url,
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
