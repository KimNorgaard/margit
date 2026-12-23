package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const archiveSecret = "archive-secret-value"

func credentialsFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadArchiveCredentials(t *testing.T) {
	if _, err := readArchiveCredentials(t.Context(), "[default]\naws_secret_access_key="+archiveSecret); err == nil || strings.Contains(err.Error(), archiveSecret) {
		t.Error("credential contents passed as a path were accepted or disclosed")
	}
	// The environment has credentials for the live bucket, which must not be used.
	isolate(t)
	got, err := readArchiveCredentials(t.Context(), credentialsFile(t,
		"[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\naws_session_token = session\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessKeyID != "ARCHIVE" || got.SecretAccessKey != archiveSecret || got.SessionToken != "session" {
		t.Error("the credentials aren't those of the file")
	}

	for name, content := range map[string]string{
		"empty":              "",
		"other profile":      "[live]\naws_access_key_id = ARCHIVE\naws_secret_access_key = " + archiveSecret + "\n",
		"no key ID":          "[default]\naws_secret_access_key = " + archiveSecret + "\n",
		"no profile":         "aws_secret_access_key = " + archiveSecret + "\n",
		"malformed":          "[default\n" + archiveSecret + "\n",
		"credential process": "[default]\ncredential_process = echo " + archiveSecret + "\naws_access_key_id = ARCHIVE\naws_secret_access_key = " + archiveSecret + "\n",
		"role":               "[default]\nrole_arn = arn:aws:iam::123456789012:role/r\nsource_profile = default\naws_access_key_id = ARCHIVE\naws_secret_access_key = " + archiveSecret + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readArchiveCredentials(t.Context(), credentialsFile(t, content))
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), archiveSecret) {
				t.Error("the error shows the secret")
			}
		})
	}
	if _, err := readArchiveCredentials(t.Context(), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("accepted a missing file")
	}
}

func TestNewLiveStoreSeparateCredentials(t *testing.T) {
	isolate(t)
	live := storeConfig{store: storeS3, bucket: "live"}
	// isolate sets this access key for the live bucket.
	if _, err := newLiveStore(t.Context(), live, "margit"); err == nil || !strings.Contains(err.Error(), "credentials of its own") {
		t.Errorf("with the live access key: %v, want a refusal", err)
	}
	if _, err := newLiveStore(t.Context(), live, "ARCHIVE"); err != nil {
		t.Error(err)
	}

	// The AWS credentials in the environment don't matter to a GCS bucket.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, "https://127.0.0.1:1"))
	if _, err := newLiveStore(t.Context(), storeConfig{store: storeGCS, bucket: "live"}, "margit"); err != nil {
		t.Errorf("with a live GCS bucket: %v", err)
	}
}

// credentialProcess makes the shell script the only source of live credentials.
func credentialProcess(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "process.sh")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, []byte("[default]\ncredential_process = sh "+path+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_CONFIG_FILE", config)
}

// The SDK quotes what it can't parse, so account init must not pass its errors
// on.
func TestAccountInitHidesLiveSecrets(t *testing.T) {
	const secret = "live-secret-value"
	const endpoint = "http://user:" + secret + "@127.0.0.1:x"
	for name, tc := range map[string]struct {
		setup    func(t *testing.T)
		endpoint string
		want     string
	}{
		"malformed process output": {func(t *testing.T) {
			t.Helper()
			credentialProcess(t, `echo '{"Version":1,"SecretAccessKey":"`+secret+`"'`)
		}, "", "retrieve the credentials of the live bucket"},
		"malformed configuration": {func(t *testing.T) {
			t.Helper()
			t.Setenv("AWS_REQUEST_MIN_COMPRESSION_SIZE_BYTES", secret)
		}, "", "load the AWS configuration of the live bucket"},
		"malformed endpoint flag": {func(*testing.T) {}, endpoint, "check the signing keys"},
		"malformed endpoint in the environment": {func(t *testing.T) {
			t.Helper()
			t.Setenv("AWS_ENDPOINT_URL_S3", endpoint)
		}, "", "check the signing keys"},
	} {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			tc.setup(t)
			args := accountInitArgs(t, "-s3-endpoint="+tc.endpoint, "-archive-credentials-file="+credentialsFile(t,
				"[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\n"))
			var stdout, stderr strings.Builder
			err := run(t.Context(), args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run failed = %t, want an error with %q", err != nil, tc.want)
			}
			if strings.Contains(err.Error()+stdout.String()+stderr.String(), secret) {
				t.Error("the output shows the secret")
			}
		})
	}
}

type statusError int

func (e statusError) Error() string       { return "status error" }
func (e statusError) HTTPStatusCode() int { return int(e) }

// The accounts package decides by these errors whether a write landed, so
// hiding the details must neither lose nor add one.
func TestHiddenStoreKeepsClassification(t *testing.T) {
	const secret = "live-secret-value"
	kept := []error{
		objectstore.ErrNotFound, objectstore.ErrNotModified, objectstore.ErrPreconditionFailed, objectstore.ErrUnknownOutcome,
		objectstore.ErrInvalidCondition, objectstore.ErrInvalidKey, context.Canceled, context.DeadlineExceeded, errStalled,
		io.ErrUnexpectedEOF, errObjectRetention, errRetentionLookup, errDeleteMarker,
	}
	for _, cause := range append([]error{errors.New("other")}, kept...) {
		t.Run(cause.Error(), func(t *testing.T) {
			st := fake.New(nil)
			failure := fake.Fail(fmt.Errorf("%w: %s: %w", cause, secret, statusError(http.StatusForbidden)))
			st.Add(fake.Rule{Op: fake.OpGet, Fault: failure})
			st.Add(fake.Rule{Op: fake.OpPut, Fault: failure})
			s := hiddenStore{st}

			_, getErr := s.Get(t.Context(), "k", "")
			_, putErr := s.Put(t.Context(), "k", strings.NewReader("v"), 1, objectstore.CreateOnly())
			for op, err := range map[string]error{"get": getErr, "put": putErr} {
				if err == nil {
					t.Fatalf("%s succeeded", op)
				}
				for _, target := range kept {
					if got, want := errors.Is(err, target), errors.Is(cause, target); got != want {
						t.Errorf("%s: errors.Is(err, %v) = %t, want %t", op, target, got, want)
					}
				}
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: the error shows the secret", op)
				}
				if !strings.Contains(err.Error(), "HTTP status 403") {
					t.Errorf("%s: error %q lacks the HTTP status", op, err)
				}
				if got := httpStatus(err); got != http.StatusForbidden {
					t.Errorf("%s: HTTPStatusCode = %d, want 403", op, got)
				}
			}
		})
	}
}

// httpStatus returns the status that the accounts package finds in err, or 0.
func httpStatus(err error) int {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}

// The environment variable names a file, but operators also set it to the JSON
// itself.
func TestAccountInitHidesGCSCredentials(t *testing.T) {
	const secret = "gcs-private-key"
	isolate(t)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", `{"type":"service_account","private_key":"`+secret+`"}`)
	args := slices.DeleteFunc(accountInitArgs(t, "-store=gcs", "-archive-credentials-file="+credentialsFile(t,
		"[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\n")),
		func(a string) bool { return strings.HasPrefix(a, "-s3-") })

	var stdout, stderr strings.Builder
	err := run(t.Context(), args, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "load the credentials of the live bucket") {
		t.Fatalf("run failed = %t, want a credentials error", err != nil)
	}
	if strings.Contains(err.Error()+stdout.String()+stderr.String(), secret) {
		t.Error("the output shows the secret")
	}
}

func TestLiveGCSHidesReplies(t *testing.T) {
	const secret = "gcs-reflected-secret"
	isolate(t)
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, secret)
	}))
	defer srv.Close()

	// The token request comes first and fails, so nothing is sent to Google.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, srv.URL))
	st, err := newLiveStore(t.Context(), storeConfig{store: storeGCS, bucket: "live"}, "ARCHIVE")
	if err != nil {
		t.Fatal(err)
	}
	_, putErr := st.Put(t.Context(), "k", strings.NewReader("v"), 1, objectstore.CreateOnly())
	if !errors.Is(putErr, objectstore.ErrUnknownOutcome) {
		t.Error("the Put error isn't ErrUnknownOutcome")
	}
	for op, err := range map[string]error{"get": checkMissing(t.Context(), st, "k"), "put": putErr} {
		if err == nil {
			t.Errorf("%s succeeded", op)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error shows the reply", op)
		}
	}
	if asked.Load() == 0 {
		t.Error("no token request reached the server")
	}
}

// The store at the endpoint sees the session token of every request, and can
// repeat it anywhere in its reply.
func TestArchiveHidesReflectedToken(t *testing.T) {
	const token = "archive-session-token"
	archive := func(reply func(r *http.Request, token string) *http.Response) *s3Archive {
		return newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
			aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret, SessionToken: token},
			func(r *http.Request) (*http.Response, error) {
				got := r.Header.Get("X-Amz-Security-Token")
				if got != token {
					t.Error("the request has no session token to repeat")
				}
				return reply(r, got), nil
			})
	}
	hidden := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("succeeded")
		}
		if strings.Contains(err.Error(), token) {
			t.Error("the error shows the session token")
		}
	}
	get := func(a *s3Archive) error { return checkMissing(t.Context(), a, "accounts/k") }
	put := func(a *s3Archive) error {
		_, err := a.Put(t.Context(), "accounts/k", strings.NewReader("record"), 6, objectstore.CreateOnly())
		return err
	}
	retention := func(a *s3Archive) error { return a.CheckDefaultRetention(t.Context()) }

	for name, tc := range map[string]struct {
		call   func(*s3Archive) error
		status int
		want   error
	}{
		"get":               {get, http.StatusForbidden, nil},
		"put denied":        {put, http.StatusForbidden, objectstore.ErrUnknownOutcome},
		"put racing":        {put, http.StatusConflict, objectstore.ErrPreconditionFailed},
		"put exists":        {put, http.StatusPreconditionFailed, objectstore.ErrPreconditionFailed},
		"default retention": {retention, http.StatusForbidden, nil},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.call(archive(func(r *http.Request, token string) *http.Response {
				return archiveReply(r, tc.status, http.Header{"X-Amz-Request-Id": {token}},
					"<Error><Code>"+token+"</Code><Message>"+token+"</Message></Error>")
			}))
			hidden(t, err)
			if got := httpStatus(err); got != tc.status {
				t.Errorf("HTTPStatusCode = %d, want %d", got, tc.status)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("the error isn't %v", tc.want)
			}
		})
	}

	t.Run("object mode", func(t *testing.T) {
		err := get(archive(func(r *http.Request, token string) *http.Response {
			return archiveReply(r, http.StatusOK, lockHeader(token, "2099-01-02T03:04:05Z"), "record")
		}))
		hidden(t, err)
		if !errors.Is(err, errObjectRetention) {
			t.Error("the error isn't errObjectRetention")
		}
	})
	t.Run("default mode", func(t *testing.T) {
		err := retention(archive(func(r *http.Request, token string) *http.Response {
			return archiveReply(r, http.StatusOK, nil, lockConfig(token))
		}))
		hidden(t, err)
		if !strings.Contains(err.Error(), "want COMPLIANCE") {
			t.Error("the error doesn't name the retention")
		}
	})
	t.Run("body", func(t *testing.T) {
		o, err := archive(func(r *http.Request, token string) *http.Response {
			resp := archiveReply(r, http.StatusOK, lockHeader("COMPLIANCE", "2099-01-02T03:04:05Z"), "record")
			resp.Body = io.NopCloser(iotest.ErrReader(errors.New("malformed trailer: " + token)))
			return resp
		}).Get(t.Context(), "accounts/k", "")
		if err != nil {
			t.Fatal("Get failed before the body was read")
		}
		defer func() { _ = o.Body.Close() }()
		_, err = io.ReadAll(o.Body)
		hidden(t, err)
	})
}

// A credential process that rotates to the archive's key must not get it past
// the comparison. Its credentials have expired, so an SDK cache would run it
// again for each request.
func TestNewLiveStoreFixesCredentials(t *testing.T) {
	isolate(t)
	runs := filepath.Join(t.TempDir(), "runs")
	credentialProcess(t, `echo run >> '`+runs+`'
id=ARCHIVE
[ "$(grep -c run '`+runs+`')" -eq 1 ] && id=LIVE
echo '{"Version":1,"AccessKeyId":"'$id'","SecretAccessKey":"s","SessionToken":"token-'$id'","Expiration":"2000-01-01T00:00:00Z"}'
`)

	const requests = 2
	signed := make(chan http.Header, requests)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signed <- r.Header.Clone()
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
	}))
	defer srv.Close()

	st, err := newLiveStore(t.Context(), storeConfig{store: storeS3, bucket: "live", s3Endpoint: srv.URL, s3PathStyle: true}, "ARCHIVE")
	if err != nil {
		t.Fatal(err)
	}
	for range requests {
		if err := checkMissing(t.Context(), st, "k"); err != nil {
			t.Fatal(err)
		}
		h := <-signed
		if !strings.Contains(h.Get("Authorization"), "Credential=LIVE/") || h.Get("X-Amz-Security-Token") != "token-LIVE" {
			t.Error("a request isn't signed with the credentials that were compared")
		}
	}
	b, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "run"); n != 1 {
		t.Errorf("the credential process ran %d times, want 1", n)
	}
}

// archiveEndpoints are the values of -archive-endpoint that the tests cover,
// AWS and an S3-compatible store.
var archiveEndpoints = map[string]string{"aws": "", "endpoint": "https://s3.airgap.example:9000"}

// lockConfig returns the reply to GetObjectLockConfiguration for a default
// retention of 365 days.
func lockConfig(mode string) string {
	return "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>" + mode +
		"</Mode><Days>365</Days></DefaultRetention></Rule></ObjectLockConfiguration>"
}

// lockHeader returns the headers that show the retention of an object. An empty
// until leaves out the date.
func lockHeader(mode, until string) http.Header {
	h := http.Header{"X-Amz-Object-Lock-Mode": {mode}}
	if until != "" {
		h.Set("X-Amz-Object-Lock-Retain-Until-Date", until)
	}
	return h
}

// archiveReply returns the archive's reply to r, with the headers in extra.
func archiveReply(r *http.Request, status int, extra http.Header, body string) *http.Response {
	h := http.Header{"Etag": {`"v1"`}, "Content-Length": {strconv.Itoa(len(body))}}
	maps.Copy(h, extra)
	return &http.Response{
		StatusCode: status, Header: h, Request: r,
		ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body)),
	}
}

// The archive goes to AWS or the explicit endpoint, over TLS and with its own
// region and credentials, whatever the environment says. Its writes carry the
// checksum Object Lock needs.
func TestArchiveRequests(t *testing.T) {
	isolate(t)
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")

	want := map[string]struct{ host, bucketPath string }{
		"aws":      {"backup.s3.eu-north-1.amazonaws.com", ""},
		"endpoint": {"s3.airgap.example:9000", "/backup"},
	}
	for name, endpoint := range archiveEndpoints {
		t.Run(name, func(t *testing.T) {
			var last *http.Request
			var sent []byte
			a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: endpoint},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					last = r
					if r.Method != http.MethodGet {
						var err error
						sent, err = io.ReadAll(r.Body)
						return archiveReply(r, http.StatusOK, nil, ""), err
					}
					return archiveReply(r, http.StatusOK, lockHeader("COMPLIANCE", "2099-01-02T03:04:05Z"), lockConfig("COMPLIANCE")), nil
				})
			check := func(step, path string) {
				t.Helper()
				if last == nil {
					t.Fatalf("%s: no request", step)
				}
				if last.URL.Scheme != "https" || last.URL.Host != want[name].host {
					t.Errorf("%s: sent to %s://%s", step, last.URL.Scheme, last.URL.Host)
				}
				if got := strings.TrimSuffix(last.URL.Path, "/"); got != want[name].bucketPath+path {
					t.Errorf("%s: path %q, want %q", step, got, want[name].bucketPath+path)
				}
				auth := last.Header.Get("Authorization")
				if !strings.Contains(auth, "Credential=ARCHIVE/") || !strings.Contains(auth, "/eu-north-1/s3/aws4_request") {
					t.Errorf("%s: not signed with the archive credentials and region", step)
				}
				last = nil
			}

			if v, err := a.Put(t.Context(), "accounts/k", strings.NewReader("record"), 6, objectstore.CreateOnly()); err != nil || v != `"v1"` {
				t.Fatalf("Put = %q, %v", v, err)
			}
			h := last.Header
			check("put", "/accounts/k")
			if got := h.Get("If-None-Match"); got != "*" {
				t.Errorf("If-None-Match %q, want *", got)
			}
			sum := sha256.Sum256([]byte("record"))
			if got, want := h.Get("X-Amz-Checksum-Sha256"), base64.StdEncoding.EncodeToString(sum[:]); got != want {
				t.Errorf("checksum %q, want %q", got, want)
			}
			if string(sent) != "record" {
				t.Errorf("sent body %q, want the bare record", sent)
			}

			o, err := a.Get(t.Context(), "accounts/k", "")
			if err != nil {
				t.Fatal(err)
			}
			_ = o.Body.Close()
			check("get", "/accounts/k")
			if got := a.RetainedUntil(); !got.Equal(testRetainedUntil) {
				t.Errorf("RetainedUntil = %v, want %v", got, testRetainedUntil)
			}

			if err := a.CheckDefaultRetention(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !last.URL.Query().Has("object-lock") {
				t.Errorf("default retention: query %q", last.URL.RawQuery)
			}
			check("default retention", "")
		})
	}
}

func TestArchiveRetentionRefused(t *testing.T) {
	bucket := func(t *testing.T, a *s3Archive) error {
		t.Helper()
		return a.CheckDefaultRetention(t.Context())
	}
	object := func(t *testing.T, a *s3Archive) error {
		t.Helper()
		_, err := a.Get(t.Context(), "accounts/k", "")
		return err
	}
	for name, tc := range map[string]struct {
		call       func(*testing.T, *s3Archive) error
		status     int
		header     http.Header
		body, want string
	}{
		"bucket unreadable": {bucket, http.StatusNotFound, nil, "<Error><Code>ObjectLockConfigurationNotFoundError</Code><Message>none</Message></Error>", "no Object Lock"},
		"bucket governance": {bucket, http.StatusOK, nil, lockConfig("GOVERNANCE"), "want COMPLIANCE"},
		"object denied":     {object, http.StatusForbidden, nil, "<Error><Code>AccessDenied</Code><Message>no</Message></Error>", "HTTP status 403"},
		"object without":    {object, http.StatusOK, nil, "record", "want COMPLIANCE"},
		"object governance": {object, http.StatusOK, lockHeader("GOVERNANCE", "2099-01-02T03:04:05Z"), "record", "want COMPLIANCE"},
		"object expired":    {object, http.StatusOK, lockHeader("COMPLIANCE", "2001-01-02T03:04:05Z"), "record", "until a future date"},
		"object no date":    {object, http.StatusOK, lockHeader("COMPLIANCE", ""), "record", "until a future date"},
	} {
		for store, endpoint := range archiveEndpoints {
			t.Run(name+"/"+store, func(t *testing.T) {
				a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: endpoint},
					aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
					func(r *http.Request) (*http.Response, error) {
						return archiveReply(r, tc.status, tc.header, tc.body), nil
					})
				err := tc.call(t, a)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %v, want %q", err, tc.want)
				}
				if strings.Contains(err.Error(), archiveSecret) {
					t.Error("the error shows the secret")
				}
			})
		}
	}
}

// RustFS leaves the retention out of its GetObject replies, so Get asks for that
// of the version it read. Nothing else may lead to a second request.
func TestArchiveVersionRetention(t *testing.T) {
	const token = "archive-session-token"
	const version = "3/L4+kq&x=1"
	const future = "2099-01-02T03:04:05Z"
	retention := func(mode, until string) string {
		return "<Retention><Mode>" + mode + "</Mode><RetainUntilDate>" + until + "</RetainUntilDate></Retention>"
	}
	failure := func(code string) string {
		return "<Error><Code>" + code + "</Code><Message>" + token + "</Message></Error>"
	}
	versioned := http.Header{"X-Amz-Version-Id": {version}}
	with := func(h http.Header) http.Header {
		h = h.Clone()
		maps.Copy(h, versioned)
		return h
	}
	good := retention("COMPLIANCE", future)

	for name, tc := range map[string]struct {
		header  http.Header
		status  int
		body    string
		lookups int
		ok      bool
	}{
		"compliance":         {versioned, http.StatusOK, good, 1, true},
		"headers":            {with(lockHeader("COMPLIANCE", future)), http.StatusOK, good, 0, true},
		"governance":         {versioned, http.StatusOK, retention("GOVERNANCE", future), 1, false},
		"expired":            {versioned, http.StatusOK, retention("COMPLIANCE", "2001-01-02T03:04:05Z"), 1, false},
		"malformed date":     {versioned, http.StatusOK, retention("COMPLIANCE", token), 1, false},
		"malformed reply":    {versioned, http.StatusOK, "<Retention><" + token, 1, false},
		"no date":            {versioned, http.StatusOK, "<Retention><Mode>COMPLIANCE</Mode></Retention>", 1, false},
		"no mode":            {versioned, http.StatusOK, "<Retention><RetainUntilDate>" + future + "</RetainUntilDate></Retention>", 1, false},
		"empty reply":        {versioned, http.StatusOK, "", 1, false},
		"denied":             {versioned, http.StatusForbidden, failure("AccessDenied"), 1, false},
		"no such key":        {versioned, http.StatusNotFound, failure("NoSuchKey"), 1, false},
		"no such version":    {versioned, http.StatusNotFound, failure("NoSuchVersion"), 1, false},
		"no version":         {nil, http.StatusOK, good, 0, false},
		"ambiguous version":  {http.Header{"X-Amz-Version-Id": {version, "other"}}, http.StatusOK, good, 0, false},
		"empty version":      {http.Header{"X-Amz-Version-Id": {""}}, http.StatusOK, good, 0, false},
		"null version":       {http.Header{"X-Amz-Version-Id": {"null"}}, http.StatusOK, good, 0, false},
		"header mode only":   {with(lockHeader("COMPLIANCE", "")), http.StatusOK, good, 0, false},
		"header empty mode":  {with(lockHeader("", "")), http.StatusOK, good, 0, false},
		"header date only":   {with(http.Header{"X-Amz-Object-Lock-Retain-Until-Date": {future}}), http.StatusOK, good, 0, false},
		"header governance":  {with(lockHeader("GOVERNANCE", future)), http.StatusOK, good, 0, false},
		"header expired":     {with(lockHeader("COMPLIANCE", "2001-01-02T03:04:05Z")), http.StatusOK, good, 0, false},
		"header date broken": {with(lockHeader("COMPLIANCE", token)), http.StatusOK, good, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			lookups := 0
			a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret, SessionToken: token},
				func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != "/backup/accounts/k" {
						t.Errorf("path %q", r.URL.Path)
					}
					q := r.URL.Query()
					if !q.Has("retention") {
						return archiveReply(r, http.StatusOK, tc.header, "record"), nil
					}
					lookups++
					if got := q.Get("versionId"); got != version {
						t.Errorf("asked for the retention of version %q, want %q", got, version)
					}
					return archiveReply(r, tc.status, nil, tc.body), nil
				})

			o, err := a.Get(t.Context(), "accounts/k", "")
			if lookups != tc.lookups {
				t.Errorf("%d retention requests, want %d", lookups, tc.lookups)
			}
			if tc.ok {
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = o.Body.Close() }()
				if b, err := io.ReadAll(o.Body); err != nil || string(b) != "record" {
					t.Errorf("body = %q, %v", b, err)
				}
				if got := a.RetainedUntil(); !got.Equal(testRetainedUntil) {
					t.Errorf("RetainedUntil = %v, want %v", got, testRetainedUntil)
				}
				return
			}
			if err == nil {
				_ = o.Body.Close()
				t.Fatal("accepted")
			}
			if errors.Is(err, objectstore.ErrNotFound) {
				t.Error("an object that exists is reported as missing")
			}
			if tc.lookups > 0 {
				want, other := errObjectRetention, errRetentionLookup
				if slices.Contains([]string{"malformed date", "malformed reply", "denied", "no such key", "no such version"}, name) {
					want, other = other, want
				}
				if !errors.Is(err, want) || errors.Is(err, other) {
					t.Errorf("got %v, want only %v", err, want)
				}
			}
			if tc.status != http.StatusOK && httpStatus(err) != tc.status {
				t.Errorf("HTTPStatusCode = %d, want %d", httpStatus(err), tc.status)
			}
			if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), archiveSecret) {
				t.Error("the error shows a secret")
			}
			if !a.RetainedUntil().IsZero() {
				t.Error("a refused object set RetainedUntil")
			}
		})
	}
}

// Pods confirm records with concurrent Gets on one archive. The race detector
// makes this test fail if they share unsynchronized state.
func TestArchiveConcurrentGet(t *testing.T) {
	const future = "2099-01-02T03:04:05Z"
	for name, header := range map[string]http.Header{
		"headers": lockHeader("COMPLIANCE", future),
		"lookup":  {"X-Amz-Version-Id": {"v1"}},
	} {
		t.Run(name, func(t *testing.T) {
			const gets = 16

			// No Get finishes before all of them have sent their request.
			var sent sync.WaitGroup
			sent.Add(gets)
			a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					if r.URL.Query().Has("retention") {
						return archiveReply(r, http.StatusOK, nil, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+future+"</RetainUntilDate></Retention>"), nil
					}
					sent.Done()
					sent.Wait()
					return archiveReply(r, http.StatusOK, header.Clone(), r.URL.Path), nil
				})

			var wg sync.WaitGroup
			for i := range gets {
				wg.Go(func() {
					key := "accounts/" + strconv.Itoa(i)
					o, err := a.Get(t.Context(), key, "")
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = o.Body.Close() }()
					if b, err := io.ReadAll(o.Body); err != nil || string(b) != "/backup/"+key {
						t.Errorf("Get(%s) = %q, %v", key, b, err)
					}
				})
			}
			wg.Wait()

			// No Get is running now, so RetainedUntil may be called.
			if got := a.RetainedUntil(); !got.Equal(testRetainedUntil) {
				t.Errorf("RetainedUntil = %v, want %v", got, testRetainedUntil)
			}
		})
	}
}

// A record without a valid retention is evidence of a problem, and a store that
// can't answer is an outage. The replay refuses both, with different errors.
func TestArchiveReplayRetention(t *testing.T) {
	const future = "2099-01-02T03:04:05Z"
	versioned := http.Header{"X-Amz-Version-Id": {"v1"}}
	failure := func(code string) string { return "<Error><Code>" + code + "</Code></Error>" }
	for name, tc := range map[string]struct {
		getStatus    int
		header       http.Header
		lookupStatus int
		lookup       string
		refused      bool
	}{
		"governance":           {http.StatusOK, lockHeader("GOVERNANCE", future), 0, "", true},
		"expired":              {http.StatusOK, lockHeader("COMPLIANCE", "2001-01-02T03:04:05Z"), 0, "", true},
		"no retention":         {http.StatusOK, nil, 0, "", true},
		"lookup, expired":      {http.StatusOK, versioned, http.StatusOK, "<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>2001-01-02T03:04:05Z</RetainUntilDate></Retention>", true},
		"lookup, no retention": {http.StatusOK, versioned, http.StatusNotFound, failure("NoSuchObjectLockConfiguration"), true},
		"lookup, denied":       {http.StatusOK, versioned, http.StatusForbidden, failure("AccessDenied"), false},

		// The SDK would retry a 503 with a backoff.
		"lookup, server error": {http.StatusOK, versioned, http.StatusNotImplemented, failure("NotImplemented"), false},
		"get, denied":          {http.StatusForbidden, nil, 0, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := newBootstrap(t, fake.New(nil))
			st := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					if r.URL.Query().Has("retention") {
						return archiveReply(r, tc.lookupStatus, nil, tc.lookup), nil
					}
					return archiveReply(r, tc.getStatus, tc.header, "record"), nil
				})
			a, err := accounts.NewArchiveStore(accounts.ArchiveOptions{Store: st, Verifier: b.verifier, Config: b.config})
			if err != nil {
				t.Fatal(err)
			}
			g, err := a.ReplayFenced(t.Context())
			if err == nil || g.Directory != nil {
				t.Fatalf("ReplayFenced = %v, %v, want only an error", g.Directory, err)
			}
			if got := errors.Is(err, accounts.ErrRetention); got != tc.refused {
				t.Errorf("errors.Is(%v, ErrRetention) = %t, want %t", err, got, tc.refused)
			}
			if got := errors.Is(err, accounts.ErrArchiveUnavailable); got == tc.refused {
				t.Errorf("errors.Is(%v, ErrArchiveUnavailable) = %t, want %t", err, got, !tc.refused)
			}
		})
	}
}

// A pod that got the next record from RustFS, but failed right after that, still
// knows that the live directory is old. It knows that before the lookup of the
// retention ends, because the lookup can hang. The failure confirms nothing.
func TestArchiveFoundBeforeFailure(t *testing.T) {
	const future = "2099-01-02T03:04:05Z"
	versioned := http.Header{"X-Amz-Version-Id": {"v1"}}
	noETag := lockHeader("COMPLIANCE", future)
	noETag["Etag"] = []string{""}
	for name, tc := range map[string]struct {
		header http.Header
		lookup int
	}{
		"lookup denied": {versioned, http.StatusForbidden},

		// The SDK would retry a 503 with a backoff.
		"lookup, server error": {versioned, http.StatusNotImplemented},
		"malformed date":       {lockHeader("COMPLIANCE", "tomorrow"), http.StatusOK},
		"no ETag":              {noETag, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			live := fake.New(nil)
			b, _ := newBootstrap(t, live)
			records, failing, lookups := map[string]string{}, false, 0
			var cold *accounts.Repository
			st := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					header, lookup := versioned, http.StatusOK
					if failing {
						header, lookup = tc.header, tc.lookup
					}
					record, found := records[r.URL.Path]
					switch {
					case r.Method == http.MethodPut && found:
						return archiveReply(r, http.StatusPreconditionFailed, nil, "<Error><Code>PreconditionFailed</Code></Error>"), nil
					case r.Method == http.MethodPut:
						body, err := io.ReadAll(r.Body)
						records[r.URL.Path] = string(body)
						return archiveReply(r, http.StatusOK, nil, ""), err
					case !found:
						return archiveReply(r, http.StatusNotFound, nil, "<Error><Code>NoSuchKey</Code></Error>"), nil
					case !r.URL.Query().Has("retention"):
						return archiveReply(r, http.StatusOK, header, record), nil
					case lookup != http.StatusOK:
						// The lookup is still unanswered here.
						lookups++
						if _, err := cold.Load(t.Context()); !errors.Is(err, accounts.ErrRollback) {
							t.Errorf("during the lookup: Load = %v, want ErrRollback", err)
						}
						return archiveReply(r, lookup, nil, "<Error><Code>Failed</Code></Error>"), nil
					}
					return archiveReply(r, http.StatusOK, nil,
						"<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>"+future+"</RetainUntilDate></Retention>"), nil
				})
			pod := func() *accounts.Repository {
				a, err := accounts.NewArchiveStoreV2(accounts.ArchiveOptions{Store: st, Verifier: b.verifier, Config: b.config})
				if err != nil {
					t.Fatal(err)
				}
				r, err := accounts.NewV2(accounts.Options{
					Store: live, Signer: b.signer, Verifier: b.verifier, Archive: a, Config: b.config, Now: time.Now,
				})
				if err != nil {
					t.Fatal(err)
				}
				return r
			}

			w, actor := pod(), wal.Actor{Subject: operator}
			s, err := w.Initialize(t.Context(), actor)
			if err != nil {
				t.Fatal(err)
			}
			first := stored(t, live, accounts.Key)
			bind := accounts.Change{Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_BIND, Subject: "alice"}
			if _, err := w.Replace(t.Context(), actor, s, bind); err != nil {
				t.Fatal(err)
			}
			if err := live.Delete(t.Context(), accounts.Key); err != nil {
				t.Fatal(err)
			}
			if _, err := live.Put(t.Context(), accounts.Key, bytes.NewReader(first), int64(len(first)), objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}

			cold = pod()
			failing = true
			s, err = cold.Load(t.Context())
			if want := tc.lookup != http.StatusOK; (lookups > 0) != want {
				t.Errorf("%d lookups, want any: %t", lookups, want)
			}
			if !errors.Is(err, accounts.ErrArchiveUnavailable) || errors.Is(err, accounts.ErrRetention) || s.Directory() != nil {
				t.Errorf("failing archive: Load = %v, %v, want only ErrArchiveUnavailable", s.Directory(), err)
			}
			failing = false

			// The archive went back too, so only the memory of the pod is left.
			second := "/backup/" + strings.TrimSuffix(recordKey(b.config), "1") + "2"
			if _, ok := records[second]; !ok {
				t.Fatalf("no record at %s", second)
			}
			delete(records, second)
			if s, err := cold.Load(t.Context()); !errors.Is(err, accounts.ErrRollback) || s.Directory() != nil {
				t.Errorf("after the failure: Load = %v, %v, want ErrRollback", s.Directory(), err)
			}
			if _, err := pod().Load(t.Context()); err != nil {
				t.Errorf("pod that never found the record: %v", err)
			}
		})
	}
}

// A record behind a delete marker existed, so it must not count as absent.
func TestArchiveDeleteMarker(t *testing.T) {
	for name, tc := range map[string]struct {
		header      http.Header
		want, other error
	}{
		"mixed":       {http.Header{"X-Amz-Delete-Marker": {"True"}}, accounts.ErrRetention, objectstore.ErrNotFound},
		"conflicting": {http.Header{"X-Amz-Delete-Marker": {"false", "true"}}, accounts.ErrRetention, objectstore.ErrNotFound},
		"invalid":     {http.Header{"X-Amz-Delete-Marker": {"unknown"}}, accounts.ErrRetention, objectstore.ErrNotFound},
		"false":       {http.Header{"X-Amz-Delete-Marker": {"false"}}, objectstore.ErrNotFound, accounts.ErrRetention},
		"marker":      {http.Header{"X-Amz-Delete-Marker": {"true"}, "X-Amz-Version-Id": {"v2"}}, accounts.ErrRetention, objectstore.ErrNotFound},
		"absent":      {nil, objectstore.ErrNotFound, accounts.ErrRetention},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := newBootstrap(t, fake.New(nil))
			st := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
				aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
				func(r *http.Request) (*http.Response, error) {
					return archiveReply(r, http.StatusNotFound, tc.header, "<Error><Code>NoSuchKey</Code></Error>"), nil
				})
			a, err := accounts.NewArchiveStore(accounts.ArchiveOptions{Store: st, Verifier: b.verifier, Config: b.config})
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.ReplayFenced(t.Context())
			if !errors.Is(err, tc.want) || errors.Is(err, tc.other) || errors.Is(err, accounts.ErrArchiveUnavailable) {
				t.Errorf("got %v, want a definite %v", err, tc.want)
			}
		})
	}
}

func TestArchiveVersionRetentionCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: "https://s3.airgap.example"},
		aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret},
		func(r *http.Request) (*http.Response, error) {
			if !r.URL.Query().Has("retention") {
				return archiveReply(r, http.StatusOK, http.Header{"X-Amz-Version-Id": {"v1"}}, "record"), nil
			}
			cancel()
			return nil, r.Context().Err()
		})
	if err := checkMissing(ctx, a, "accounts/k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get = %v, want context.Canceled", err)
	}
}

// Neither client follows a redirect away from the endpoint.
func TestArchiveEndpointRedirect(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer target.Close()
	var asked atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	// All httptest servers share one certificate, so this transport trusts both.
	hc := archiveHTTPClient()
	hc.Transport = srv.Client().Transport
	a := newArchive(archiveConfig{bucket: "backup", region: "eu-north-1", endpoint: srv.URL},
		aws.Credentials{AccessKeyID: "ARCHIVE", SecretAccessKey: archiveSecret}, hc.Do)

	for name, call := range map[string]func() error{
		"put": func() error {
			_, err := a.Put(t.Context(), "accounts/k", strings.NewReader("record"), 6, objectstore.CreateOnly())
			return err
		},
		"get":               func() error { return checkMissing(t.Context(), a, "accounts/k") },
		"default retention": func() error { return a.CheckDefaultRetention(t.Context()) },
	} {
		asked.Store(0)
		err := call()
		if err == nil {
			t.Errorf("%s: accepted a redirect", name)
		} else if strings.Contains(err.Error(), archiveSecret) {
			t.Errorf("%s: the error shows the secret", name)
		}
		if asked.Load() == 0 {
			t.Errorf("%s: never reached the endpoint: %v", name, err)
		}
	}
	if n := followed.Load(); n != 0 {
		t.Errorf("%d requests followed a redirect", n)
	}
}

func TestCheckDefaultRetention(t *testing.T) {
	config := func(r *types.DefaultRetention) *types.ObjectLockConfiguration {
		return &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled, Rule: &types.ObjectLockRule{DefaultRetention: r}}
	}
	disabled := config(&types.DefaultRetention{Mode: types.ObjectLockRetentionModeCompliance, Days: aws.Int32(30)})
	disabled.ObjectLockEnabled = ""
	for name, tc := range map[string]struct {
		c  *types.ObjectLockConfiguration
		ok bool
	}{
		"days":         {config(&types.DefaultRetention{Mode: types.ObjectLockRetentionModeCompliance, Days: aws.Int32(30)}), true},
		"years":        {config(&types.DefaultRetention{Mode: types.ObjectLockRetentionModeCompliance, Years: aws.Int32(7)}), true},
		"none":         {nil, false},
		"disabled":     {disabled, false},
		"no rule":      {&types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled}, false},
		"no retention": {config(nil), false},
		"governance":   {config(&types.DefaultRetention{Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(30)}), false},
		"no period":    {config(&types.DefaultRetention{Mode: types.ObjectLockRetentionModeCompliance}), false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkDefaultRetention(tc.c); (err == nil) != tc.ok {
				t.Errorf("checkDefaultRetention = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestArchiveHTTPClientRedirect(t *testing.T) {
	if err := archiveHTTPClient().CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Errorf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}
