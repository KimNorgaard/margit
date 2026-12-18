package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

const testIdle = 300 * time.Millisecond

// hungServer reads each request, runs h, and then holds the response until the
// client goes away.
func hungServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h(w, r)
		<-r.Context().Done()
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv
}

func guardedClient() *http.Client {
	return &http.Client{Transport: storeTimer{next: stallGuard{http.DefaultTransport.RoundTrip, testIdle}.Do}}
}

func TestStallGuardHeaders(t *testing.T) {
	srv := hungServer(t, func(http.ResponseWriter, *http.Request) {})
	for _, body := range []string{"", "body"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL, bytes.NewReader([]byte(body)))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := guardedClient().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, errStalled) || errors.Is(err, context.Canceled) {
			t.Errorf("body %q: Do = %v, want errStalled", body, err)
		}
	}
}

func TestStallGuardBody(t *testing.T) {
	srv := hungServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "part")
		_ = http.NewResponseController(w).Flush()
	})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guardedClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if string(b) != "part" || !errors.Is(err, errStalled) {
		t.Errorf("ReadAll = %q, %v, want part and errStalled", b, err)
	}
}

// slowReader returns one byte at a time with a pause before each.
type slowReader struct {
	n     int
	pause time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.n == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.pause)
	s.n--
	p[0] = 'x'
	return 1, nil
}

// TestStallGuardProgress sends and receives bodies that each take longer than
// the idle time in all, and then pauses for longer than it between two reads.
func TestStallGuardProgress(t *testing.T) {
	const n = 8
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, err := io.ReadAll(r.Body); err != nil || len(b) != n {
			t.Errorf("request body = %q, %v", b, err)
		}
		for range n {
			time.Sleep(testIdle / 4)
			_, _ = io.WriteString(w, "y")
			_ = http.NewResponseController(w).Flush()
		}
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL, &slowReader{n: n, pause: testIdle / 4})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guardedClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * testIdle)
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != n-1 {
		t.Errorf("rest of the response = %q, %v", b, err)
	}
}

func TestStallGuardCallerCancels(t *testing.T) {
	srv := hungServer(t, func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithTimeout(t.Context(), testIdle/4)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := guardedClient().Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errStalled) {
		t.Errorf("Do = %v, want the caller's deadline", err)
	}
}

func setTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	idle, cred := storeIdle, credentialTimeout
	storeIdle, credentialTimeout = d, d
	t.Cleanup(func() { storeIdle, credentialTimeout = idle, cred })
}

// getFails expects a Get through st to fail on its own. A credential request
// ignores the context of Get, so Get runs apart from the test.
func getFails(t *testing.T, st objectstore.Getter) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		o, err := st.Get(t.Context(), "k", "")
		if err == nil {
			_ = o.Body.Close()
		}
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("Get succeeded")
		}
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("Get hung")
		return nil
	}
}

func TestNewStoreS3Stall(t *testing.T) {
	isolate(t)
	setTimeouts(t, testIdle)
	srv := hungServer(t, func(http.ResponseWriter, *http.Request) {})
	st, err := newStore(t.Context(), storeConfig{store: storeS3, bucket: "b", s3Endpoint: srv.URL, s3PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := getFails(t, st); !errors.Is(err, errStalled) {
		t.Errorf("Get = %v, want errStalled", err)
	}
}

// TestNewStoreS3CredentialStall hangs the STS call of web identity.
func TestNewStoreS3CredentialStall(t *testing.T) {
	isolate(t)
	srv := hungServer(t, func(http.ResponseWriter, *http.Request) {})
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/r")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tok)
	t.Setenv("AWS_ENDPOINT_URL_STS", srv.URL)
	setTimeouts(t, testIdle)
	st, err := newStore(t.Context(), storeConfig{store: storeS3, bucket: "b", s3Endpoint: "http://127.0.0.1:1", s3PathStyle: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = getFails(t, st)
}

// TestNewStoreGCSCredentialStall hangs the token endpoint of a service account.
func TestNewStoreGCSCredentialStall(t *testing.T) {
	isolate(t)
	srv := hungServer(t, func(http.ResponseWriter, *http.Request) {})
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "a@example.com", "token_uri": srv.URL,
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	creds := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(creds, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", creds)
	setTimeouts(t, testIdle)

	// The stall guard can't end a token request, so only the credential
	// timeout can.
	storeIdle = time.Hour
	st, err := newStore(t.Context(), storeConfig{store: storeGCS, bucket: "b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = getFails(t, st)
}

// The server hands each connection to writedeadline, or a tightened response
// falls back to 250 milliseconds per write and fails fast clients on Linux.
func TestHTTPServerConnContext(t *testing.T) {
	if newHTTPServer(http.NotFoundHandler()).ConnContext == nil {
		t.Fatal("no ConnContext")
	}
}
