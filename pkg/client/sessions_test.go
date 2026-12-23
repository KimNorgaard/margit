package client

import (
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSessionCalls(t *testing.T) {
	const id = "01J0123456789ABCDEFGHJKMNP"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer forge" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("wrong credentials or method")
		}
		var in map[string]string
		if json.UnmarshalRead(r.Body, &in) != nil || in["digest"] != "digest" {
			t.Error("bad digest")
		}
		if r.URL.Path != "/-/sessions" && in["id"] != id {
			t.Error("wrong session")
		}
		switch r.URL.Path {
		case "/-/sessions":
			if in["id_token"] != "identity" || in["nonce"] != "nonce" {
				t.Error("bad grant")
			}
			_, _ = io.WriteString(w, `{"id":"`+id+`","expires_at":"2030-01-01T00:00:00Z"}`)
		case "/-/sessions/token":
			_, _ = io.WriteString(w, `{"token":"mgt_token"}`)
		case "/-/sessions/end":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("wrong path")
		}
	}))
	defer srv.Close()
	s := NewSessions(srv.URL, "forge", srv.Client())
	ctx := t.Context()
	got, exp, err := s.Create(ctx, "identity", "nonce", "digest")
	if err != nil || got != id || exp.Year() != 2030 {
		t.Fatal(got, exp, err)
	}
	if tok, err := s.Token(ctx, id, "digest"); err != nil || tok != "mgt_token" {
		t.Fatal("exchange failed", err)
	}
	if err := s.End(ctx, id, "digest"); err != nil {
		t.Fatal(err)
	}
}

func TestSessionFailure(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{401, `{"message":"secret"}`}, {302, ""}, {200, `{"token":""}`}, {200, `{"token":"mgt_a","token":"mgt_b"}`}, {200, strings.Repeat(" ", 8192) + `{"token":"mgt_a"}`}, {202, ""},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect" {
				t.Error("followed redirect")
			}
			w.Header().Set("Location", "/redirect")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		}))
		s := NewSessions(srv.URL, "forge", srv.Client())
		ctx := t.Context()
		if _, exp, err := s.Create(ctx, "secret", "nonce", "digest"); err == nil || !exp.Equal(time.Time{}) {
			t.Error("accepted bad session")
		}
		if _, err := s.Token(ctx, "id", "digest"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("bad token response")
		}
		err := s.End(ctx, "id", "digest")
		var e *Error
		if err == nil || tc.code == 401 && (!errors.As(err, &e) || e.StatusCode != 401) {
			t.Error("unconfirmed logout")
		}
		srv.Close()
	}
	if NewSessions("http://example.org", "forge", nil).End(t.Context(), "id", "digest") == nil {
		t.Fatal("accepted HTTP")
	}
}

// Only the exact answer to a refused person is ErrSignInRefused, and no error
// has text from the response.
func TestSessionSignInRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		body string
		want bool
	}{
		"refused person":     {403, `{"message":"sign-in refused","request_id":"leak"}`, true},
		"wrong forge secret": {403, `{"message":"invalid client credentials","request_id":"leak"}`, false},
		"longer message":     {403, `{"message":"sign-in refused: leak"}`, false},
		"no message":         {403, `{"request_id":"leak"}`, false},
		"not JSON":           {403, `sign-in refused leak`, false},
		"other status":       {401, `{"message":"sign-in refused","request_id":"leak"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			s := NewSessions(srv.URL, "forge", srv.Client())
			_, _, createErr := s.Create(t.Context(), "identity", "nonce", "digest")
			_, tokenErr := s.Token(t.Context(), "id", "digest")
			endErr := s.End(t.Context(), "id", "digest")
			for call, err := range map[string]error{"create": createErr, "token": tokenErr, "end": endErr} {
				var e *Error
				if !errors.As(err, &e) || e.StatusCode != tc.code || strings.Contains(err.Error(), "leak") {
					t.Errorf("%s: %v, want status %d without the response's text", call, err, tc.code)
				}
				if want := tc.want && call == "create"; errors.Is(err, ErrSignInRefused) != want {
					t.Errorf("%s: %v, want ErrSignInRefused %v", call, err, want)
				}
			}
		})
	}
}

func TestWithToken(t *testing.T) {
	c := New("https://example.org", nil, nil)
	for _, tok := range []string{"a", "b", ""} {
		v, err := c.WithToken(tok).token(t.Context())
		if v != tok || (err != nil) != (tok == "") {
			t.Fatal("wrong token")
		}
		if v, _ := c.token(t.Context()); v != "" {
			t.Fatal("shared client changed")
		}
	}
}
