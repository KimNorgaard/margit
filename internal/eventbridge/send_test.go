package eventbridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
