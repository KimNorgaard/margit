package pulls

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// testRegistration returns the registration of a later version, with id for every ID
// but that of the first version.
func testRegistration(id string) storageapiv1.Registration {
	oid := strings.Repeat("1", 40)
	subject := "oidc-0123456789abcdef0123456789abcdef:alice"
	return storageapiv1.Registration{
		RepositoryId: id, Marker: "initial-" + id, PullRequestId: id, VersionId: id, FirstVersionId: "01JR0000000000000000000002",
		OpenerAccountId: id, OpenerSubject: subject, AuthorAccountId: id, AuthorSubject: subject,
		SourceRefRaw: []byte("refs/heads/topic"), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: oid, TargetOid: oid, MergeBase: oid,
	}
}

// Only the whole recorded registration confirms it. Everything else is an error, and
// only what storage says about the caller becomes a refusal.
func TestConfirmRegistration(t *testing.T) {
	const (
		id    = "01JR0000000000000000000001"
		after = `","request_id":"` + id + `","code":"`
	)
	want := testRegistration(id)
	other := want
	other.AuthorSubject += "-2"
	automatic := want
	automatic.Automatic, automatic.AuthorAccountId, automatic.AuthorSubject = true, "", ""
	authored := want
	authored.Automatic = true
	restored := want
	restored.Marker = "restored-" + id
	refused := func(code string) string { return `{"message":"sentinel` + after + code + `"}` }

	for name, tt := range map[string]struct {
		status int
		body   any    // a string, or a registration
		log    string // "" for no error
		want   int    // the status of a refusal
	}{
		"registered":       {http.StatusOK, want, "", 0},
		"other values":     {http.StatusOK, other, "confirm", 0},
		"automatic":        {http.StatusOK, automatic, "confirm", 0},
		"automatic author": {http.StatusOK, authored, "no valid answer", 0},
		"other marker":     {http.StatusOK, restored, "no valid answer", 0},
		"malformed":        {http.StatusOK, "{}", "no valid answer", 0},
		"restored":         {http.StatusConflict, `{"message":"sentinel","request_id":"` + id + `"}`, "confirm", 0},
		"not registered":   {http.StatusNotFound, refused(client.CodeNotRegistered), "confirm", 0},
		"404 without code": {http.StatusNotFound, "sentinel", "status 404", 0},
		"forge credential": {http.StatusForbidden, refused(client.CodeInvalidForgeClient), "forge credential", 0},
		"no read access":   {http.StatusForbidden, "sentinel", "forbidden", http.StatusForbidden},
		"token refused":    {http.StatusUnauthorized, "sentinel", "token", http.StatusUnauthorized},
		"busy":             {http.StatusTooManyRequests, "sentinel", "busy", http.StatusTooManyRequests},
		"index unreadable": {http.StatusInternalServerError, "sentinel", "status 500", 0},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("marker"); r.Method != http.MethodGet || got != want.Marker {
					t.Errorf("%s with the marker %q, want a GET with %q", r.Method, got, want.Marker)
				}
				w.WriteHeader(tt.status)
				b, ok := tt.body.(string)
				if !ok {
					raw, err := json.Marshal(tt.body)
					if err != nil {
						t.Error(err)
					}
					b = string(raw)
				}
				_, _ = w.Write([]byte(b))
			}))
			defer srv.Close()

			c := call{client: client.New(srv.URL, nil, srv.Client()).WithToken("mgt_xQ"), org: "acme", repo: "app"}
			err := c.confirmRegistration(t.Context(), "forge:"+strings.Repeat("s", 43), want)
			if (err == nil) != (tt.log == "") || refusalStatus(err) != tt.want {
				t.Fatalf("got %v, want an error with %q and status %d", err, tt.log, tt.want)
			}
			if errors.Is(err, ErrRegistrationUnconfirmed) != (tt.log == "confirm") {
				t.Errorf("got %v, want ErrRegistrationUnconfirmed: %t", err, tt.log == "confirm")
			}
			if err != nil && (!strings.Contains(err.Error(), tt.log) || strings.Contains(err.Error(), "sentinel")) {
				t.Errorf("got the error %q, want one with %q", err, tt.log)
			}
		})
	}

	t.Run("no forge credential", func(t *testing.T) {
		c := call{client: client.New("https://storage.invalid", nil, http.DefaultClient).WithToken("mgt_xQ"), org: "acme", repo: "app"}
		if err := c.confirmRegistration(t.Context(), "", want); err == nil {
			t.Error("got no error")
		}
	})
}

// A person's registration under the ID of an automatic version doesn't confirm it.
func TestConfirmAutomaticRegistration(t *testing.T) {
	const id = "01JR0000000000000000000001"
	person := testRegistration(id)
	want := person
	want.Automatic, want.AuthorAccountId, want.AuthorSubject = true, "", ""
	otherOpener := want
	otherOpener.OpenerSubject += "-2"
	otherFirst := want
	otherFirst.FirstVersionId = "01JR0000000000000000000003"

	for name, tt := range map[string]struct {
		answer storageapiv1.Registration
		want   error
	}{
		"automatic":           {want, nil},
		"person":              {person, ErrRegistrationUnconfirmed},
		"other opener":        {otherOpener, ErrRegistrationUnconfirmed},
		"other first version": {otherFirst, ErrRegistrationUnconfirmed},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.MarshalWrite(w, tt.answer); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			c := call{client: client.New(srv.URL, nil, srv.Client()).WithToken("mgt_xQ"), org: "acme", repo: "app"}
			if err := c.confirmRegistration(t.Context(), "forge:"+strings.Repeat("s", 43), want); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}
