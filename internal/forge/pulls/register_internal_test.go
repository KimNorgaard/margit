package pulls

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

// refusalStatus returns 0 for an error that becomes a 503.
func refusalStatus(err error) int {
	if ref, ok := errors.AsType[*refusal](err); ok {
		return ref.status
	}
	return 0
}

// Each case is what the Dispatcher returns, or the answer to its check of write
// access. No answer has a body.
func TestRegisterAnswers(t *testing.T) {
	const repositoryID = "01JR0000000000000000000001"
	storageErr := func(status int, code string) error {
		return fmt.Errorf("%w: %w", ErrUnpublished, &client.Error{StatusCode: status, Code: code, RequestID: "sentinel"})
	}
	for name, tt := range map[string]struct {
		err    error // nil checks write access
		access int   // the answer to that check, and to the last check of read access
		want   int
		log    string
	}{
		"token refused":           {storageErr(http.StatusUnauthorized, ""), http.StatusOK, 0, "status 401"},
		"forge credential":        {storageErr(http.StatusForbidden, client.CodeInvalidForgeClient), http.StatusOK, 0, client.CodeInvalidForgeClient},
		"busy":                    {storageErr(http.StatusTooManyRequests, ""), http.StatusOK, 0, "status 429"},
		"no answer":               {fmt.Errorf("%w: %w", ErrUnpublished, client.ErrOutcomeUnknown), http.StatusOK, 0, "pending"},
		"other values":            {ErrMismatch, http.StatusOK, 0, "database"},
		"refused":                 {ErrNotPending, http.StatusOK, http.StatusConflict, ""},
		"refused, lost access":    {ErrNotPending, http.StatusForbidden, http.StatusForbidden, ""},
		"other login":             {ErrOtherLogin, http.StatusOK, http.StatusConflict, ""},
		"other login, no access":  {ErrOtherLogin, http.StatusForbidden, http.StatusForbidden, ""},
		"superseded":              {ErrSuperseded, http.StatusOK, http.StatusConflict, ""},
		"superseded, no access":   {ErrSuperseded, http.StatusForbidden, http.StatusForbidden, ""},
		"write access lost":       {nil, http.StatusForbidden, http.StatusForbidden, ""},
		"write access unanswered": {nil, http.StatusInternalServerError, 0, "write access"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.access)
				_, _ = w.Write([]byte(`{"id":"` + repositoryID + `","repository_id":"` + repositoryID + `","account_ids":[],"message":"sentinel","request_id":"` + repositoryID + `"}`))
			}))
			defer srv.Close()

			storage := client.New(srv.URL, nil, srv.Client())
			h, ok := NewHandler(nil, storage, strings.Repeat("s", 43), "forge:secret", [32]byte{1}, slog.New(slog.DiscardHandler)).(*handler)
			if !ok {
				t.Fatal("NewHandler returned another type")
			}
			c := call{client: storage.WithToken("mgt_xQ"), org: "acme", repo: "app"}
			pr, err := c.register(t.Context(), repositoryID, h.dispatcher(c, repositoryID), func(d Dispatcher) (PullRequest, error) {
				if d.Storage != c.client || d.Sessions != nil || d.Credential != "forge:secret" || d.Org != "acme" || d.Repo != "app" {
					t.Errorf("got the dispatcher %+v", d)
				}
				if tt.err != nil {
					return PullRequest{}, tt.err
				}
				return PullRequest{}, d.CheckWrite(context.WithoutCancel(t.Context()))
			})
			if err == nil || pr != (PullRequest{}) || refusalStatus(err) != tt.want {
				t.Fatalf("got %+v, %v, want no pull request and status %d", pr, err, tt.want)
			}
			for _, reason := range []error{ErrNotPending, ErrOtherLogin} {
				if want := errors.Is(tt.err, reason) && tt.want == http.StatusConflict; errors.Is(err, reason) != want {
					t.Errorf("%v wraps %v: %t, want %t", err, reason, !want, want)
				}
			}
			if !strings.Contains(err.Error(), tt.log) || strings.Contains(err.Error(), "sentinel") {
				t.Errorf("got the error %q, want one with %q", err, tt.log)
			}
		})
	}
}

// Only a browser session refuses to go on without registration.
func TestCheckMarker(t *testing.T) {
	token, session := Dispatcher{}, Dispatcher{Sessions: &client.Sessions{}}
	for _, err := range []error{token.checkMarker(""), token.checkMarker("initial"), session.checkMarker("initial")} {
		if err != nil {
			t.Errorf("got %v, want no error", err)
		}
	}
	if err := session.checkMarker(""); !errors.Is(err, ErrUnregistrable) || refusalStatus(err) != http.StatusUnprocessableEntity {
		t.Errorf("got %v, want ErrUnregistrable with status 422", err)
	}
}

// Only a browser session refuses to record the same two commits again.
func TestCheckMoved(t *testing.T) {
	token, session := Dispatcher{}, Dispatcher{Sessions: &client.Sessions{}}
	v := Version{SourceOID: "1", TargetOID: "2", MergeBaseOID: "3"}
	same := OpenRequest{SourceOID: "1", TargetOID: "2", MergeBaseOID: "3"}
	for _, err := range []error{
		token.checkMoved(v, same),
		session.checkMoved(v, OpenRequest{SourceOID: "4", TargetOID: "2", MergeBaseOID: "3"}),
		session.checkMoved(v, OpenRequest{SourceOID: "1", TargetOID: "4", MergeBaseOID: "3"}),
	} {
		if err != nil {
			t.Errorf("got %v, want no error", err)
		}
	}
	if err := session.checkMoved(v, same); !errors.Is(err, ErrUnchanged) || refusalStatus(err) != http.StatusUnprocessableEntity {
		t.Errorf("got %v, want ErrUnchanged with status 422", err)
	}
}

// Only an explicit null means that storage can't register. Without register the
// marker isn't asked for.
func TestCompareForRegistration(t *testing.T) {
	const marker = "initial-01JM0000000000000000000000"
	oid := strings.Repeat("1", 40)
	for name, tt := range map[string]struct {
		register bool
		status   int
		review   string // the end of the comparison
		marker   string
		want     int // 0 is an error without a refusal
		ok       bool
	}{
		"marker":               {true, http.StatusOK, `,"review":{"marker":"` + marker + `"}`, marker, 0, true},
		"null":                 {true, http.StatusOK, `,"review":{"marker":null}`, "", 0, true},
		"older storage":        {true, http.StatusOK, ``, "", 0, false},
		"no marker":            {true, http.StatusOK, `,"review":{}`, "", 0, false},
		"null review":          {true, http.StatusOK, `,"review":null`, "", 0, false},
		"malformed marker":     {true, http.StatusOK, `,"review":{"marker":"x"}`, "", 0, false},
		"marker after restore": {true, http.StatusOK, `,"review":{"marker":"restored-01JM0000000000000000000000"}`, "", 0, false},
		"branch gone":          {true, http.StatusNotFound, ``, "", http.StatusUnprocessableEntity, false},
		"too large":            {true, http.StatusOK, strings.Repeat(" ", 16<<20), "", http.StatusUnprocessableEntity, false},
		"busy":                 {true, http.StatusTooManyRequests, ``, "", http.StatusTooManyRequests, false},
		"fails":                {true, http.StatusInternalServerError, ``, "", 0, false},
		"not registering":      {false, http.StatusOK, ``, "", 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("review") == "true"; got != tt.register {
					t.Errorf("asked for the review: %t, want %t", got, tt.register)
				}
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprintf(w, `{"base_oid":%q,"head_oid":%q,"merge_base":%q,"ahead_by":0,"behind_by":0,"commits":[],"files":[],"truncated":false%s}`, oid, oid, oid, tt.review)
			}))
			defer srv.Close()

			c := call{client: client.New(srv.URL, nil, srv.Client()), org: "acme", repo: "app"}
			req := OpenRequest{SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main"}
			got, err := c.compare(t.Context(), &req, tt.register)
			if got != tt.marker || (err == nil) != tt.ok || refusalStatus(err) != tt.want {
				t.Errorf("got %q, %v, want %q and status %d", got, err, tt.marker, tt.want)
			}
			if (req.SourceOID == oid) != tt.ok {
				t.Errorf("got the source %q", req.SourceOID)
			}
		})
	}
}
