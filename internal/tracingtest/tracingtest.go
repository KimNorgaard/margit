// Package tracingtest collects local traces from storage tests.
package tracingtest

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/tracing"
)

// Collector returns a recorder that samples every request and a function
// that waits for the next exported OTLP message.
func Collector(t *testing.T) (*tracing.Recorder, func() []byte) {
	t.Helper()
	got := make(chan []byte, 8)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		select {
		case got <- b:
		default:
			t.Error("unexpected extra trace")
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// Reuse httptest's identity for both sides of the test connection.
	key, err := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: name, Bytes: data}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cert := write("CERTIFICATE", srv.Certificate().Raw)
	r, err := tracing.New(tracing.Config{
		Collector: srv.URL, CAFile: cert, CertFile: cert, KeyFile: write("PRIVATE KEY", key), Percent: 100,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Stop(); err != nil {
			t.Error(err)
		}
	})
	return r, func() []byte {
		t.Helper()
		select {
		case b := <-got:
			return b
		case <-time.After(5 * time.Second):
			t.Fatal("collector received no trace")
			return nil
		}
	}
}
