package eventbridge

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSend(t *testing.T) {
	body := []byte(`{"ref":"refs/heads/main"}`)
	type request struct {
		method, path string
		header       http.Header
		body         []byte
	}
	reqs := make(chan request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		reqs <- request{r.Method, r.URL.Path, r.Header.Clone(), b}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	w := Webhook{Name: "tekton", URL: srv.URL + "/hook", secret: []byte("It's a Secret to Everybody")}
	if err := NewSender("v1.2.3").Send(t.Context(), w, "id-1", body); err != nil {
		t.Fatal(err)
	}
	got := <-reqs
	sig := signature(w.secret, body)
	for h, want := range map[string]string{
		"Content-Type":        "application/json",
		"User-Agent":          "margit-store/v1.2.3",
		"X-GitHub-Event":      "push",
		"X-GitHub-Delivery":   "id-1",
		"X-Hub-Signature-256": sig,
		"X-Signature":         sig,
	} {
		if v := got.header.Get(h); v != want {
			t.Errorf("%s = %q, want %q", h, v, want)
		}
	}
	if got.method != http.MethodPost || got.path != "/hook" || string(got.body) != string(body) {
		t.Errorf("got %s %s with %q", got.method, got.path, got.body)
	}
}

func TestSendRefused(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		case "/fail":
			http.Error(w, "the secret is s3cret", http.StatusInternalServerError)
		case "/unauthorized":
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	s := NewSender("v1")
	for _, path := range []string{"/redirect", "/fail", "/unauthorized"} {
		w := Webhook{Name: "flux", URL: srv.URL + path, secret: []byte("s3cret")}
		err := s.Send(t.Context(), w, "id", []byte(`{"body":"private"}`))
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("%s: Send = %v, want ErrRefused", path, err)
		}
		if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "private") {
			t.Fatalf("%s: the error shows the secret or body: %v", path, err)
		}
	}
	if redirected.Load() {
		t.Fatal("Send followed a redirect")
	}
}

func TestSendUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	w := Webhook{Name: "slow", URL: srv.URL, secret: []byte("s")}
	if err := NewSender("v1").Send(ctx, w, "id", nil); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("Send to a receiver that never answers = %v", err)
	}
	srv.Close()
	if err := NewSender("v1").Send(t.Context(), w, "id", nil); err == nil {
		t.Fatal("Send to a closed server succeeded")
	}
}

// A receiver URL can hold a token in its path, as Flux's /hook/<token> does.
func TestSendErrorHidesURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	for name, u := range map[string]string{
		"closed server": srv.URL + "/hook/t0ken",
		"bad escape":    srv.URL + "/hook/t0ken%ZZ",
	} {
		w := Webhook{Name: "flux", URL: u, secret: []byte("s")}
		err := NewSender("v1").Send(t.Context(), w, "id", nil)
		if err == nil || strings.Contains(err.Error(), "t0ken") {
			t.Errorf("%s: Send = %v, want an error without the URL", name, err)
		}
	}
}

// A receiver that never answers can't hold a delivery past SendTimeout.
func TestSendTimeout(t *testing.T) {
	// Spec 10 fixes the limit at GitHub's 10 seconds.
	if got := NewSender("v1").client.Timeout; got != 10*time.Second {
		t.Fatalf("client timeout = %v, want 10s", got)
	}
}

// A receiver that streams an endless answer can't hold a delivery, and Send
// reads at most maxResponse of it.
func TestSendResponseCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 32<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	s := NewSender("v1")
	var read atomic.Int64
	s.client.Transport = countingTransport{http.DefaultTransport, &read}

	// The deadline only keeps a failing test short.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := Webhook{Name: "endless", URL: srv.URL, secret: []byte("s")}
	if err := s.Send(ctx, w, "id", nil); err != nil {
		t.Fatal(err)
	}
	if got := read.Load(); got != maxResponse {
		t.Fatalf("Send read %d bytes of the answer, want %d", got, maxResponse)
	}
}

// countingTransport counts the response body bytes its caller reads.
type countingTransport struct {
	rt http.RoundTripper
	n  *atomic.Int64
}

func (c countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.rt.RoundTrip(r)
	if err == nil {
		resp.Body = countingBody{resp.Body, c.n}
	}
	return resp, err
}

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

// Delivery trusts only the system roots, so a receiver with a self-signed
// certificate gets no event.
func TestSendUntrustedCertificate(t *testing.T) {
	var reached atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()
	w := Webhook{Name: "self-signed", URL: srv.URL, secret: []byte("s")}
	err := NewSender("v1").Send(t.Context(), w, "id", []byte(`{}`))
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Fatalf("Send to an untrusted certificate = %v, want x509.UnknownAuthorityError", err)
	}
	if reached.Load() {
		t.Fatal("the receiver got the event")
	}
}

// TestSendStatusRange checks the edges of the 2xx range.
func TestSendStatusRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		w.WriteHeader(code)
	}))
	defer srv.Close()
	s := NewSender("v1")
	for code, ok := range map[int]bool{200: true, 299: true, 300: false} {
		w := Webhook{Name: "flux", URL: srv.URL + "/" + strconv.Itoa(code), secret: []byte("s3cret")}
		if err := s.Send(t.Context(), w, "id", []byte("{}")); (err == nil) != ok {
			t.Errorf("%d: Send = %v, want success %v", code, err, ok)
		}
	}
}
