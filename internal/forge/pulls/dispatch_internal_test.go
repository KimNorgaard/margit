package pulls

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// The errors come from the real client, so a change of its contract shows here.
func TestSendRefused(t *testing.T) {
	type proof struct{ refused, final bool }
	unknown, retry, end := proof{}, proof{true, false}, proof{true, true}
	const id = "01JF0000000000000000000000"

	for name, tt := range map[string]struct {
		status       int
		code         string
		credential   string
		first, later proof
	}{
		"tips, marker or limits": {status: http.StatusConflict, code: client.CodeRegistrationRefused, first: end, later: end},
		"manifest too large":     {status: http.StatusConflict, code: client.CodeManifestTooLarge, first: end, later: end},
		"conflict":               {status: http.StatusConflict, code: client.CodeRegistrationConflict, first: retry, later: retry},
		"other values":           {status: http.StatusConflict, code: client.CodeRegistrationMismatch, first: retry, later: retry},
		"not registered":         {status: http.StatusNotFound, code: client.CodeNotRegistered, first: unknown, later: retry},
		"unknown outcome":        {status: http.StatusServiceUnavailable, code: client.CodeOutcomeUnknown},
		"forge credential":       {status: http.StatusForbidden, code: client.CodeInvalidForgeClient},
		"new code":               {status: http.StatusConflict, code: "later"},
		"code of another status": {status: http.StatusBadGateway, code: client.CodeManifestTooLarge},
		"409 without a code":     {status: http.StatusConflict},
		"token refused":          {status: http.StatusUnauthorized},
		"access lost":            {status: http.StatusForbidden},
		"session's access lost":  {status: http.StatusForbidden, code: client.CodeWriteDenied},
		"busy":                   {status: http.StatusTooManyRequests},
		"other answer":           {status: http.StatusOK},
		"no answer":              {},
		"nothing sent":           {credential: "malformed", first: retry, later: retry},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"code":"` + tt.code + `","message":"m","request_id":"` + id + `"}`))
			}))
			defer srv.Close()
			d := Dispatcher{
				Storage: client.New(srv.URL, nil, srv.Client()).WithToken("mgt_xQ"),
				Org:     "acme", Repo: "app", Credential: "forge:" + strings.Repeat("s", 43),
			}
			if tt.credential != "" {
				d.Credential = tt.credential
			}
			subject := "oidc-0123456789abcdef0123456789abcdef:alice"
			want := storageapiv1.Registration{
				RepositoryId: id, Marker: "initial-" + id, PullRequestId: id, VersionId: id, FirstVersionId: id,
				OpenerAccountId: id, OpenerSubject: subject, AuthorAccountId: id, AuthorSubject: subject,
				SourceRefRaw: []byte("refs/heads/topic"), TargetRefRaw: []byte("refs/heads/main"),
				SourceOid: strings.Repeat("1", 40), TargetOid: strings.Repeat("2", 40), MergeBase: strings.Repeat("3", 40),
			}
			session := d
			session.Storage = nil // It only reads.
			session.Sessions = client.NewSessions(srv.URL, strings.Repeat("s", 43), srv.Client())
			session.SessionID, session.SessionDigest = id, strings.Repeat("A", 43)
			later := want
			later.VersionId = "01JF0000000000000000000001"

			for _, send := range []struct {
				reg    Registration
				values storageapiv1.Registration
				want   proof
			}{
				{Registration{}, want, tt.first},
				{Registration{ExpectedVersionID: id}, later, tt.later},
			} {
				for _, d := range []Dispatcher{d, session} {
					err := d.send(t.Context(), send.reg, send.values)
					if err == nil {
						t.Fatal("no error")
					}
					refused, final := sendRefused(err)
					if got := (proof{refused, final}); got != send.want {
						t.Errorf("later version %t, session %t: got %+v for %v, want %+v", send.reg.ExpectedVersionID != "", d.Sessions != nil, got, err, send.want)
					}
				}
			}
		})
	}

	// The client documents no such error, so it proves nothing.
	if refused, _ := sendRefused(&client.Error{StatusCode: http.StatusConflict}); refused {
		t.Error("an error without a code proves a refusal")
	}
	if refused, _ := sendRefused(errors.Join(&client.Error{Code: client.CodeManifestTooLarge}, client.ErrOutcomeUnknown)); refused {
		t.Error("an unknown outcome proves a refusal")
	}
}
