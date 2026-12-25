// Package s3 implements the object store seam on S3 and S3-compatible stores.
// See docs/adr/0004-object-store.md.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

// Store is an object store backed by one S3 bucket.
type Store struct {
	client *s3.Client
	bucket string
}

// New returns a store for bucket. optFns adjust the S3 client, for example to
// set an endpoint or path-style addressing. Checksums are always
// when_required, because aws-chunked uploads with trailing checksums break
// some S3-compatible stores (see docs/prior-art.md).
func New(cfg aws.Config, bucket string, optFns ...func(*s3.Options)) *Store {
	opts := slices.Concat(optFns, []func(*s3.Options){func(o *s3.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}})
	return &Store{client: s3.NewFromConfig(cfg, opts...), bucket: bucket}
}

// status returns the HTTP status of a failed S3 call, or 0 when the request got
// no response.
func status(err error) int {
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) {
		return re.HTTPStatusCode()
	}
	return 0
}

// noSuchKey reports whether S3 said the key doesn't exist. A bare 404 isn't
// enough, because a missing bucket or a misrouted proxy also answers 404.
func noSuchKey(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && ae.ErrorCode() == "NoSuchKey"
}

// Get implements objectstore.Getter.
func (s *Store) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if err := objectstore.ValidateKey(key); err != nil {
		return nil, err
	}
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if ifNoneMatch != "" {
		in.IfNoneMatch = aws.String(string(ifNoneMatch))
	}
	out, err := s.client.GetObject(ctx, in)
	switch {
	case err == nil:
	case noSuchKey(err):
		return nil, fmt.Errorf("%w: %s: %w", objectstore.ErrNotFound, key, err)
	// A 304 without a condition answers nothing, and the caller would take it
	// to mean that its copy is current.
	case ifNoneMatch != "" && status(err) == http.StatusNotModified:
		return nil, objectstore.ErrNotModified
	default:
		return nil, fmt.Errorf("objectstore/s3: get %s: %w", key, err)
	}
	if aws.ToString(out.ETag) == "" || out.ContentLength == nil {
		_ = out.Body.Close()
		return nil, fmt.Errorf("objectstore/s3: get %s: the reply has no ETag or no Content-Length", key)
	}
	return &objectstore.Object{
		Body:    objectstore.SizedBody(out.Body, *out.ContentLength),
		Size:    *out.ContentLength,
		Version: objectstore.Version(*out.ETag),
	}, nil
}

// Put implements objectstore.Putter. SDK retries are off, because a retried
// conditional write that already succeeded comes back as a 412 (see
// docs/prior-art.md).
func (s *Store) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if err := objectstore.ValidateKey(key); err != nil {
		return "", err
	}
	if err := cond.Validate(); err != nil {
		return "", err
	}
	if err := checkSize(body, size); err != nil {
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
	}
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: body, ContentLength: aws.Int64(size)}
	if cond.IsCreateOnly() {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(string(cond.MatchVersion()))
	}
	out, err := s.client.PutObject(ctx, in, func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
	switch {
	case err == nil:
		// The write landed, but the caller can't replace or renew an object
		// without its version.
		var v objectstore.Version

		// out.ETag can't be used, because the SDK overwrites the header's value
		// with that of an ETag element in the body.
		if resp, ok := awsmiddleware.GetRawResponse(out.ResultMetadata).(*smithyhttp.Response); ok {
			v = objectstore.Version(resp.Header.Get("ETag"))
		}
		if v == "" {
			return "", fmt.Errorf("%w: %s: the reply has no ETag", objectstore.ErrUnknownOutcome, key)
		}
		return v, nil
	// 409 is S3's answer to concurrent conditional writes, and NoSuchKey its
	// answer to If-Match on a missing key. Neither write happened.
	case status(err) == http.StatusPreconditionFailed, status(err) == http.StatusConflict,
		!cond.IsCreateOnly() && noSuchKey(err):
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrPreconditionFailed, key, err)
	}
	return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
}

// checkSize compares the bytes left in body with size, so a wrong size fails
// before a request is sent.
func checkSize(body io.ReadSeeker, size int64) error {
	cur, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("seek body: %w", err)
	}
	end, err := body.Seek(0, io.SeekEnd)
	if err != nil {
		return fmt.Errorf("seek body: %w", err)
	}
	if _, err := body.Seek(cur, io.SeekStart); err != nil {
		return fmt.Errorf("seek body: %w", err)
	}
	if end-cur != size {
		return fmt.Errorf("body has %d bytes, size is %d", end-cur, size)
	}
	return nil
}

// List implements objectstore.Lister.
func (s *Store) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	return s.listFrom(ctx, prefix, delimiter, "")
}

// ListAfter implements objectstore.Lister.
func (s *Store) ListAfter(ctx context.Context, prefix, after string) iter.Seq2[objectstore.Entry, error] {
	return s.listFrom(ctx, prefix, "", after)
}

func (s *Store) listFrom(ctx context.Context, prefix, delimiter, after string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		in := &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix}
		if delimiter != "" {
			in.Delimiter = &delimiter
		}
		if after != "" {
			in.StartAfter = &after
		}
		pages := s3.NewListObjectsV2Paginator(s.client, in)
		token := ""
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				yield(objectstore.Entry{}, fmt.Errorf("objectstore/s3: list %s: %w", prefix, err))
				return
			}
			entries, err := merge(page.Contents, page.CommonPrefixes)
			// The paginator takes both of these for the last page. The SDK
			// decodes an empty or HTML body as a page without IsTruncated.
			switch {
			case err != nil:
			case page.IsTruncated == nil:
				err = errors.New("reply without IsTruncated")
			case *page.IsTruncated && aws.ToString(page.NextContinuationToken) == "":
				err = errors.New("truncated page without a continuation token")
			case *page.IsTruncated && *page.NextContinuationToken == token:
				err = errors.New("reply repeats the continuation token")
			}
			token = aws.ToString(page.NextContinuationToken)
			if err != nil {
				yield(objectstore.Entry{}, fmt.Errorf("objectstore/s3: list %s: %w", prefix, err))
				return
			}
			for _, e := range entries {
				if !yield(e, nil) {
					return
				}
			}
		}
	}
}

// merge interleaves one page's keys and common prefixes in lexicographic
// order. S3 sorts each list on its own. It refuses a key without a
// LastModified, which GC would take for an old object.
func merge(objects []types.Object, prefixes []types.CommonPrefix) ([]objectstore.Entry, error) {
	out := make([]objectstore.Entry, 0, len(objects)+len(prefixes))
	i, j := 0, 0
	for i < len(objects) || j < len(prefixes) {
		if j == len(prefixes) || (i < len(objects) && strings.Compare(aws.ToString(objects[i].Key), aws.ToString(prefixes[j].Prefix)) < 0) {
			o := objects[i]
			if aws.ToTime(o.LastModified).IsZero() {
				return nil, fmt.Errorf("%s has no LastModified", aws.ToString(o.Key))
			}
			out = append(out, objectstore.Entry{
				Key:          aws.ToString(o.Key),
				Size:         aws.ToInt64(o.Size),
				Version:      objectstore.Version(aws.ToString(o.ETag)),
				LastModified: aws.ToTime(o.LastModified),
			})
			i++
			continue
		}
		out = append(out, objectstore.Entry{Key: aws.ToString(prefixes[j].Prefix), IsPrefix: true})
		j++
	}
	return out, nil
}

// Delete implements objectstore.Deleter.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := objectstore.ValidateKey(key); err != nil {
		return err
	}
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil && !noSuchKey(err) {
		return fmt.Errorf("objectstore/s3: delete %s: %w", key, err)
	}
	return nil
}
