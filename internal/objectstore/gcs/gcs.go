// Package gcs implements the object store seam on Google Cloud Storage, through
// the JSON API. See docs/adr/0011-gcs-store.md.
package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

const (
	// retries is how often Get, List and Delete retry a 429, a 5xx or a
	// connection error. Put never retries.
	retries      = 3
	firstBackoff = 100 * time.Millisecond
)

// Store is an object store backed by one GCS bucket.
type Store struct {
	client   *http.Client
	endpoint string
	bucket   string
}

// New returns a store for bucket. client carries the credentials, and
// endpoint is https://storage.googleapis.com outside tests. The store doesn't
// follow redirects, because the client turns a redirected upload into a GET,
// whose reply would look like a finished write.
func New(client *http.Client, endpoint, bucket string) *Store {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Store{client: &c, endpoint: strings.TrimSuffix(endpoint, "/"), bucket: bucket}
}

func (s *Store) objectURL(key string, q url.Values) string {
	u := s.endpoint + "/storage/v1/b/" + url.PathEscape(s.bucket) + "/o/" + url.PathEscape(key)
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// generation parses a version as a GCS generation: a positive int64 in the
// canonical form this store returns, so "017" can't match generation 17.
func generation(v objectstore.Version) (int64, bool) {
	g, err := strconv.ParseInt(string(v), 10, 64)
	return g, err == nil && g > 0 && strconv.FormatInt(g, 10) == string(v)
}

// validateKey adds GCS's own rule to objectstore.ValidateKey. GCS forbids the
// names . and .., and url.PathEscape leaves them as dot segments that a proxy
// could resolve to the bucket itself.
func validateKey(key string) error {
	if key == "." || key == ".." {
		return fmt.Errorf("%w: %q", objectstore.ErrInvalidKey, key)
	}
	return objectstore.ValidateKey(key)
}

// Get implements objectstore.Getter.
func (s *Store) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	q := url.Values{"alt": {"media"}}
	if g, ok := generation(ifNoneMatch); ok {
		q.Set("ifGenerationNotMatch", strconv.FormatInt(g, 10))
	}
	resp, err := s.retry(ctx, http.MethodGet, s.objectURL(key, q))
	if err != nil {
		return nil, fmt.Errorf("objectstore/gcs: get %s: %w", key, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	// A 304 without a condition answers nothing, and the caller would take it
	// to mean that its copy is current.
	case resp.StatusCode == http.StatusNotModified && q.Has("ifGenerationNotMatch"):
		_ = resp.Body.Close()
		return nil, objectstore.ErrNotModified
	default:
		err := failure(resp)
		if resp.StatusCode == http.StatusNotFound && !errors.Is(err, errNoBucket) {
			return nil, fmt.Errorf("%w: %s: %w", objectstore.ErrNotFound, key, err)
		}
		return nil, fmt.Errorf("objectstore/gcs: get %s: %w", key, err)
	}

	v := objectstore.Version(resp.Header.Get("X-Goog-Generation"))
	if _, ok := generation(v); !ok {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("objectstore/gcs: get %s: bad generation %q", key, v)
	}
	// A server may ignore ifGenerationNotMatch, so check the generation too.
	if ifNoneMatch != "" && v == ifNoneMatch {
		_ = resp.Body.Close()
		return nil, objectstore.ErrNotModified
	}
	size := resp.ContentLength
	if size < 0 {
		size, err = strconv.ParseInt(resp.Header.Get("X-Goog-Stored-Content-Length"), 10, 64)
		if err != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("objectstore/gcs: get %s: no content length: %w", key, err)
		}
	}
	return &objectstore.Object{Body: objectstore.SizedBody(resp.Body, size), Size: size, Version: v}, nil
}

// Put implements objectstore.Putter. It sends exactly one request, because a
// retried conditional write that already succeeded comes back as a 412 (see
// docs/prior-art.md).
func (s *Store) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	if err := cond.Validate(); err != nil {
		return "", err
	}
	var match int64 // 0 means the object must not exist.
	if !cond.IsCreateOnly() {
		g, ok := generation(cond.MatchVersion())
		if !ok {
			// No object has this generation, and "0" would mean create-only.
			return "", fmt.Errorf("%w: %s: %q isn't a generation", objectstore.ErrPreconditionFailed, key, cond.MatchVersion())
		}
		match = g
	}
	if err := checkSize(body, size); err != nil {
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
	}

	q := url.Values{
		"uploadType":        {"media"},
		"name":              {key},
		"ifGenerationMatch": {strconv.FormatInt(match, 10)},
	}
	u := s.endpoint + "/upload/storage/v1/b/" + url.PathEscape(s.bucket) + "/o?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, io.NopCloser(body))
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := s.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusPreconditionFailed:
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrPreconditionFailed, key, failure(resp))
	default:
		return "", fmt.Errorf("%w: %s: %w", objectstore.ErrUnknownOutcome, key, failure(resp))
	}

	// The write landed, so a reply we can't read still leaves its version
	// unknown.
	var meta struct {
		Generation string `json:"generation"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return "", fmt.Errorf("%w: %s: read reply: %w", objectstore.ErrUnknownOutcome, key, err)
	}
	v := objectstore.Version(meta.Generation)
	if _, ok := generation(v); !ok {
		return "", fmt.Errorf("%w: %s: bad generation %q", objectstore.ErrUnknownOutcome, key, v)
	}
	return v, nil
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

type listPage struct {
	Kind  string `json:"kind"`
	Items []struct {
		Name       string    `json:"name"`
		Size       string    `json:"size"`
		Generation string    `json:"generation"`
		Updated    time.Time `json:"updated"`
	} `json:"items"`
	Prefixes      []string `json:"prefixes"`
	NextPageToken string   `json:"nextPageToken"`
}

// List implements objectstore.Lister.
func (s *Store) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	return s.listFrom(ctx, prefix, delimiter, "")
}

// ListAfter implements objectstore.Lister. GCS's startOffset includes the
// key itself, so a key equal to after is skipped.
func (s *Store) ListAfter(ctx context.Context, prefix, after string) iter.Seq2[objectstore.Entry, error] {
	return s.listFrom(ctx, prefix, "", after)
}

func (s *Store) listFrom(ctx context.Context, prefix, delimiter, after string) iter.Seq2[objectstore.Entry, error] {
	return func(yield func(objectstore.Entry, error) bool) {
		token := ""
		for {
			page, err := s.listPage(ctx, prefix, delimiter, after, token)
			if err != nil {
				yield(objectstore.Entry{}, fmt.Errorf("objectstore/gcs: list %s: %w", prefix, err))
				return
			}
			entries, err := merge(page)
			if err != nil {
				yield(objectstore.Entry{}, fmt.Errorf("objectstore/gcs: list %s: %w", prefix, err))
				return
			}
			for _, e := range entries {
				if after != "" && e.Key == after {
					continue
				}
				if !yield(e, nil) {
					return
				}
			}
			if page.NextPageToken == "" {
				return
			}
			token = page.NextPageToken
		}
	}
}

func (s *Store) listPage(ctx context.Context, prefix, delimiter, after, token string) (*listPage, error) {
	q := url.Values{"prefix": {prefix}}
	if delimiter != "" {
		q.Set("delimiter", delimiter)
	}
	if after != "" {
		q.Set("startOffset", after)
	}
	if token != "" {
		q.Set("pageToken", token)
	}
	resp, err := s.retry(ctx, http.MethodGet, s.endpoint+"/storage/v1/b/"+url.PathEscape(s.bucket)+"/o?"+q.Encode())
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, failure(resp)
	}
	var page listPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, fmt.Errorf("read reply: %w", err)
	}
	// Other JSON, such as {}, would read as a complete and empty listing, and
	// GC would take every repository for an unnamed one.
	if page.Kind != "storage#objects" {
		return nil, fmt.Errorf("reply has kind %q, want storage#objects", page.Kind)
	}
	if page.NextPageToken != "" && page.NextPageToken == token {
		return nil, errors.New("reply repeats the page token")
	}
	return &page, nil
}

// merge interleaves one page's objects and common prefixes in lexicographic
// order. GCS sorts each list on its own. It refuses an object without an
// updated time, which GC would take for an old object.
func merge(page *listPage) ([]objectstore.Entry, error) {
	out := make([]objectstore.Entry, 0, len(page.Items)+len(page.Prefixes))
	i, j := 0, 0
	for i < len(page.Items) || j < len(page.Prefixes) {
		if j == len(page.Prefixes) || (i < len(page.Items) && page.Items[i].Name < page.Prefixes[j]) {
			o := page.Items[i]
			size, err := strconv.ParseInt(o.Size, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("size of %s: %w", o.Name, err)
			}
			if o.Updated.IsZero() {
				return nil, fmt.Errorf("%s has no updated time", o.Name)
			}
			out = append(out, objectstore.Entry{
				Key:          o.Name,
				Size:         size,
				Version:      objectstore.Version(o.Generation),
				LastModified: o.Updated,
			})
			i++
			continue
		}
		out = append(out, objectstore.Entry{Key: page.Prefixes[j], IsPrefix: true})
		j++
	}
	return out, nil
}

// Delete implements objectstore.Deleter.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	resp, err := s.retry(ctx, http.MethodDelete, s.objectURL(key, nil))
	if err != nil {
		return fmt.Errorf("objectstore/gcs: delete %s: %w", key, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent:
		return nil
	}
	err = failure(resp)
	if resp.StatusCode == http.StatusNotFound && !errors.Is(err, errNoBucket) {
		return nil
	}
	return fmt.Errorf("objectstore/gcs: delete %s: %w", key, err)
}

// retry sends a bodiless request, retrying 429, 5xx and connection errors with
// exponential backoff. The caller closes the returned body.
func (s *Store) retry(ctx context.Context, method, u string) (*http.Response, error) {
	backoff := firstBackoff
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, http.NoBody)
		if err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		transient := err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if !transient || attempt == retries {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		backoff *= 2
	}
}

// errNoBucket has the message of a 404 for a missing bucket. Only the message
// tells it from the 404 for a missing object, because both have the reason
// notFound. See docs/adr/0063-missing-buckets-and-probe-gaps.md.
var errNoBucket = errors.New("The specified bucket does not exist.") //nolint:staticcheck // GCS's text, compared as is

// failure reads an error reply, closes its body, and returns its status and
// message. The error wraps errNoBucket if the bucket doesn't exist.
func failure(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(b))
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		msg = e.Error.Message
	}
	if msg == errNoBucket.Error() {
		return fmt.Errorf("%s: %w", resp.Status, errNoBucket)
	}
	return errors.New(resp.Status + ": " + msg)
}
