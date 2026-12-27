package webui

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

func TestImageSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &handler{images: make(chan struct{}, 1), log: slog.New(slog.DiscardHandler)}
		h.images <- struct{}{}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app/image/a.png", nil)
		r.SetPathValue("org", "acme")
		w := httptest.NewRecorder()
		began := time.Now()
		h.image(w, r)
		if waited := time.Since(began); w.Code != http.StatusServiceUnavailable || waited != imageWait {
			t.Errorf("status %d after %v, want 503 after %v", w.Code, waited, imageWait)
		}
	})
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestImageStorageHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := client.New("https://storage.example", nil, &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})})
		h := New(c, nil, nil, "", slog.New(slog.DiscardHandler))
		w := httptest.NewRecorder()
		began := time.Now()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/acme/app/image/a.png", nil))
		if waited := time.Since(began); w.Code != http.StatusServiceUnavailable || waited >= imageTimeout {
			t.Errorf("status %d after %v, want 503 before the write deadline", w.Code, waited)
		}
	})
}
