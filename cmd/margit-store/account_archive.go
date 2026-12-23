package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/logging"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
)

var (
	// errObjectRetention leaves out the values in the reply, which the store
	// controls.
	errObjectRetention = fmt.Errorf("%w: the reply shows no valid retention, want COMPLIANCE until a future date (S3 shows it only with s3:GetObjectRetention)", accounts.ErrRetention)

	// errRetentionLookup proves nothing about the object, so it doesn't wrap
	// accounts.ErrRetention.
	errRetentionLookup = errors.New("cannot read the retention of the object (S3 needs s3:GetObjectRetention)")

	// errDeleteMarker must not look like objectstore.ErrNotFound. The record
	// existed, and a create-only write would succeed on top of the marker.
	errDeleteMarker = fmt.Errorf("%w: a delete marker hides the object", accounts.ErrRetention)
)

// s3Archive is the backup bucket for the account directory, on AWS S3 or the
// S3-compatible store at an explicit endpoint. The store can put the session
// token of a request in its reply, so no error quotes a reply. It is safe for
// concurrent use, except for RetainedUntil.
type s3Archive struct {
	hiddenStore
	client *awss3.Client
	bucket string

	// retainedUntil comes from the last successful Get. It is atomic because
	// every Get stores it, including concurrent ones that never read it.
	retainedUntil atomic.Pointer[time.Time]
}

// newArchive returns the archive that c names. The aws.Config is built by hand,
// because LoadDefaultConfig would take credentials and endpoints meant for the
// live bucket from the environment.
func newArchive(c archiveConfig, creds aws.Credentials, do func(*http.Request) (*http.Response, error)) *s3Archive {
	cfg := aws.Config{
		Logger:      logging.Nop{},
		Region:      c.region,
		Credentials: credentials.StaticCredentialsProvider{Value: creds},
		HTTPClient:  stallGuard{do, storeIdle},
	}

	// Both clients take the endpoint, so the default retention is read from the
	// store that gets the records.
	endpoint := func(o *awss3.Options) {
		if c.endpoint != "" {
			o.BaseEndpoint = &c.endpoint
			o.UsePathStyle = true
		}
	}
	a := &s3Archive{client: awss3.NewFromConfig(cfg, endpoint), bucket: c.bucket}
	a.hiddenStore = hiddenStore{s3.New(cfg, c.bucket, endpoint, func(o *awss3.Options) {
		o.APIOptions = append(o.APIOptions, checksumPuts, a.requireRetention)
	})}
	return a
}

// archiveHTTPClient follows no redirect, so a request can't leave TLS.
func archiveHTTPClient() *http.Client {
	return &http.Client{
		Transport:     awshttp.NewBuildableClient().GetTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// checksumPuts adds a checksum to every PUT. S3 refuses one without it in a
// bucket with a default retention, and s3.New turns the SDK's own default off.
// Given only the algorithm, the SDK would send an aws-chunked body with a
// trailer, which some S3-compatible stores mishandle (see docs/prior-art.md).
func checksumPuts(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("margitArchiveChecksum",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (out middleware.InitializeOutput, md middleware.Metadata, err error) {
			if p, ok := in.Parameters.(*awss3.PutObjectInput); ok {
				sum, err := bodySHA256(p.Body)
				if err != nil {
					return out, md, fmt.Errorf("checksum the body: %w", err)
				}
				p.ChecksumAlgorithm = types.ChecksumAlgorithmSha256
				p.ChecksumSHA256 = &sum
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
}

// bodySHA256 returns the base64 SHA-256 of what is left in body, and rewinds
// body to where it was.
func bodySHA256(body io.Reader) (string, error) {
	s, ok := body.(io.ReadSeeker)
	if !ok {
		return "", errors.New("the body can't seek")
	}
	start, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(h, s); err != nil {
		return "", err
	}
	if _, err := s.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(h.Sum(nil)), nil
}

// CheckDefaultRetention implements archiveStore.
func (a *s3Archive) CheckDefaultRetention(ctx context.Context) error {
	out, err := a.client.GetObjectLockConfiguration(ctx, &awss3.GetObjectLockConfigurationInput{Bucket: &a.bucket})
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "ObjectLockConfigurationNotFoundError" {
		return checkDefaultRetention(nil)
	}
	if err != nil {
		return fmt.Errorf("read the Object Lock configuration: %w", hideError(err))
	}
	return checkDefaultRetention(out.ObjectLockConfiguration)
}

func checkDefaultRetention(c *types.ObjectLockConfiguration) error {
	if c == nil || c.ObjectLockEnabled != types.ObjectLockEnabledEnabled || c.Rule == nil || c.Rule.DefaultRetention == nil {
		return errors.New("the bucket has no Object Lock with a default retention")
	}
	r := c.Rule.DefaultRetention

	// GOVERNANCE lets a principal with the bypass permission delete a record.
	if r.Mode != types.ObjectLockRetentionModeCompliance {
		return errors.New("the default retention has another mode, want COMPLIANCE")
	}
	if aws.ToInt32(r.Days) <= 0 && aws.ToInt32(r.Years) <= 0 {
		return errors.New("the default retention has no period")
	}
	return nil
}

// RetainedUntil implements archiveStore. The caller must exclude every other Get
// from its own Get until this returns, as a fenced replay does. Otherwise the
// time can belong to another object, which the atomic field doesn't prevent.
func (a *s3Archive) RetainedUntil() time.Time { return aws.ToTime(a.retainedUntil.Load()) }

// requireRetention fails every GetObject of an object without a COMPLIANCE
// retention that hasn't ended, or that a delete marker hides. RustFS leaves the
// retention out of its GetObject replies, so a reply with neither header leads
// to a second request, for the version whose bytes were read. That request can
// hang or fail, so accounts.RecordFound comes before it.
func (a *s3Archive) requireRetention(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("margitArchiveRetention",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			out, md, err := next.HandleInitialize(ctx, in)
			get, ok := in.Parameters.(*awss3.GetObjectInput)
			if !ok {
				return out, md, err
			}
			if err != nil {
				if deleteMarker(err) {
					return out, md, errDeleteMarker
				}

				// The SDK can fail to decode the headers of a successful reply.
				var re *smithyhttp.ResponseError
				if errors.As(err, &re) && re.HTTPStatusCode() == http.StatusOK {
					accounts.RecordFound(ctx)
				}
				return out, md, err
			}
			accounts.RecordFound(ctx)
			o, ok := out.Result.(*awss3.GetObjectOutput)
			if !ok {
				return out, md, err
			}
			mode, until := o.ObjectLockMode, aws.ToTime(o.ObjectLockRetainUntilDate)
			if versionOnly(md) {
				mode, until, err = a.versionRetention(ctx, get.Key, o.VersionId)
			}
			if err == nil && (mode != types.ObjectLockModeCompliance || !until.After(time.Now())) {
				err = errObjectRetention
			}
			if err != nil {
				_ = o.Body.Close()
				return out, md, err
			}
			a.retainedUntil.Store(&until)
			return out, md, nil
		}), middleware.Before)
}

// deleteMarker reports whether err is a reply that says the current version of
// the object is a delete marker. S3 sends it with NoSuchKey.
func deleteMarker(err error) bool {
	var re *smithyhttp.ResponseError
	if !errors.As(err, &re) || re.Response == nil {
		return false
	}
	// Ambiguous evidence cannot prove absence.
	values := re.Response.Header.Values("X-Amz-Delete-Marker")
	if len(values) != 1 {
		return len(values) != 0
	}
	marked, parseErr := strconv.ParseBool(values[0])
	return parseErr != nil || marked
}

// versionOnly requires a single version ID and no retention headers. It reads
// the raw reply, because the SDK's output doesn't tell an empty mode from a
// missing one.
func versionOnly(md middleware.Metadata) bool {
	resp, ok := awsmiddleware.GetRawResponse(md).(*smithyhttp.Response)
	return ok && len(resp.Header.Values("X-Amz-Version-Id")) == 1 &&
		len(resp.Header.Values("X-Amz-Object-Lock-Mode")) == 0 &&
		len(resp.Header.Values("X-Amz-Object-Lock-Retain-Until-Date")) == 0
}

// versionRetention reads the retention of one version of key. Without a version
// ID the store could answer for another version, and the version "null" can be
// overwritten.
func (a *s3Archive) versionRetention(ctx context.Context, key, version *string) (types.ObjectLockMode, time.Time, error) {
	if v := aws.ToString(version); v == "" || v == "null" {
		return "", time.Time{}, errObjectRetention
	}
	out, err := a.client.GetObjectRetention(ctx, &awss3.GetObjectRetentionInput{Bucket: &a.bucket, Key: key, VersionId: version})
	if err != nil {
		reason := errRetentionLookup

		// S3 answers with this code for a version that has no retention.
		var ae smithy.APIError
		if errors.As(err, &ae) && ae.ErrorCode() == "NoSuchObjectLockConfiguration" {
			reason = errObjectRetention
		}

		// hideError also drops the error code. With a NoSuchKey in it, Get would
		// report an object that exists as missing.
		return "", time.Time{}, fmt.Errorf("%w: %w", reason, hideError(err))
	}
	if out.Retention == nil {
		return "", time.Time{}, errObjectRetention
	}
	return types.ObjectLockMode(out.Retention.Mode), aws.ToTime(out.Retention.RetainUntilDate), nil
}

// readArchiveCredentials reads the static keys in the default profile of the
// AWS shared credentials file at path, and nothing from the environment. Its
// errors leave out the SDK's, which can quote the file.
func readArchiveCredentials(ctx context.Context, path string) (aws.Credentials, error) {
	// The SDK takes an unreadable file for an empty one.
	if _, err := os.ReadFile(path); err != nil { //nolint:gosec // G304: The path comes only from the operator's -archive-credentials-file flag.
		return aws.Credentials{}, errors.New("cannot read -archive-credentials-file")
	}
	sc, err := awsconfig.LoadSharedConfigProfile(ctx, "default", func(o *awsconfig.LoadSharedConfigOptions) {
		o.CredentialsFiles = []string{path}

		// nil would mean ~/.aws/config.
		o.ConfigFiles = []string{}
	})
	if err != nil || !sc.Credentials.HasKeys() || sc.RoleARN != "" || sc.CredentialProcess != "" {
		return aws.Credentials{}, errors.New("-archive-credentials-file needs a default profile with aws_access_key_id and aws_secret_access_key, and no role or credential process")
	}
	return sc.Credentials, nil
}

// newLiveStore returns the live store of an account command, and refuses the
// access key of the live bucket for the archive. It can't tell that two different
// keys belong to one principal. Its errors, and those of the store, leave out the
// SDK's.
//
// A provider that rotates could later return the access key of the archive, so
// the store keeps the credentials that were compared.
func newLiveStore(ctx context.Context, live storeConfig, archiveKeyID string) (liveStore, error) {
	return openLiveStore(ctx, live, archiveKeyID, func(_ aws.CredentialsProvider, compared aws.Credentials) aws.CredentialsProvider {
		return credentials.StaticCredentialsProvider{Value: compared}
	})
}

// newServingStore is newLiveStore for a process that outlives its credentials.
// The store renews them, and compares the access key for every request.
func newServingStore(ctx context.Context, live storeConfig, archiveKeyID string) (liveStore, error) {
	return openLiveStore(ctx, live, archiveKeyID, func(p aws.CredentialsProvider, _ aws.Credentials) aws.CredentialsProvider {
		return separateCredentials{p, archiveKeyID}
	})
}

var errSharedCredentials = errors.New("-archive-credentials-file holds the access key of the live bucket, and the archive needs credentials of its own")

// separateCredentials refuses the access key of the archive.
type separateCredentials struct {
	next         aws.CredentialsProvider
	archiveKeyID string
}

// Retrieve implements aws.CredentialsProvider. next caches the credentials.
func (p separateCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	creds, err := p.next.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	if creds.AccessKeyID == p.archiveKeyID {
		return aws.Credentials{}, errSharedCredentials
	}
	return creds, nil
}

// openLiveStore opens the live store. For S3, provide returns the provider that
// the store uses, from the configured one and the credentials that were compared.
func openLiveStore(ctx context.Context, live storeConfig, archiveKeyID string, provide func(aws.CredentialsProvider, aws.Credentials) aws.CredentialsProvider) (liveStore, error) {
	if live.store != storeS3 {
		// The error quotes GOOGLE_APPLICATION_CREDENTIALS, which holds the key
		// itself if an operator sets it to the JSON instead of a path.
		st, err := newStore(ctx, live, nil)
		if err != nil {
			return nil, fmt.Errorf("load the credentials of the live bucket: %w", hideError(err))
		}
		return hiddenStore{st}, nil
	}
	// SDK diagnostics can quote a credential reflected in a response header
	// before the store has a chance to sanitize the error.
	cfg, err := loadS3Config(ctx, awsconfig.WithLogger(logging.Nop{}))
	if err != nil {
		return nil, fmt.Errorf("load the AWS configuration of the live bucket: %w", hideError(err))
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("retrieve the credentials of the live bucket: %w", hideError(err))
	}
	if creds.AccessKeyID == archiveKeyID {
		return nil, errSharedCredentials
	}
	cfg.Credentials = provide(cfg.Credentials, creds)
	return hiddenStore{newS3Store(cfg, live, nil)}, nil
}

// hiddenStore passes the errors of next, and of the bodies it returns, through
// hideError.
type hiddenStore struct{ next liveStore }

func (s hiddenStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	o, err := s.next.Get(ctx, key, ifNoneMatch)
	if err != nil {
		return nil, hideError(err)
	}
	o.Body = hiddenBody{o.Body}
	return o, nil
}

// hiddenBody hides read errors, because net/http quotes a malformed trailer.
type hiddenBody struct{ io.ReadCloser }

func (b hiddenBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	return n, hideError(err)
}

func (s hiddenStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.next.Put(ctx, key, body, size, cond)
	return v, hideError(err)
}

// httpStatusError keeps the status of a hidden error. The accounts package
// tells a 409 from a 412 by it.
type httpStatusError int

func (e httpStatusError) Error() string       { return fmt.Sprintf("HTTP status %d", int(e)) }
func (e httpStatusError) HTTPStatusCode() int { return int(e) }

// hideError replaces an error that can hold an SDK's. The SDK can quote an
// endpoint with a password, the environment, a configuration file, the output
// of a credential_process or a reply that repeats the request's session token.
// What is left is the HTTP status and the errors that callers check for.
func hideError(err error) error {
	if err == nil {
		return nil
	}
	hidden := errors.New("the details are left out because they can hold secrets")
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) && response.HTTPStatusCode() != 0 {
		hidden = fmt.Errorf("%w: %w", httpStatusError(response.HTTPStatusCode()), hidden)
	}
	for _, target := range []error{
		objectstore.ErrNotFound, objectstore.ErrNotModified, objectstore.ErrPreconditionFailed, objectstore.ErrUnknownOutcome,
		objectstore.ErrInvalidCondition, objectstore.ErrInvalidKey, context.Canceled, context.DeadlineExceeded, errStalled,
		io.ErrUnexpectedEOF, errObjectRetention, errRetentionLookup, errDeleteMarker,
	} {
		if errors.Is(err, target) {
			hidden = fmt.Errorf("%w: %w", target, hidden)
		}
	}
	return hidden
}
