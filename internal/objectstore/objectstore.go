// Package objectstore defines the object store seam: conditional puts, reads,
// lists and deletes on a flat key space. See docs/adr/0004-object-store.md.
package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"time"
	"unicode/utf8"
)

var (
	// ErrNotFound is returned by Get when the key doesn't exist.
	ErrNotFound = errors.New("objectstore: not found")

	// ErrNotModified is returned by Get when the object still has the version
	// passed as ifNoneMatch.
	ErrNotModified = errors.New("objectstore: not modified")

	// ErrPreconditionFailed means the store rejected a Put's condition.
	// A proxy that retries a successful write can also produce it, so callers
	// resolve it on contended objects by reading back their writer token.
	ErrPreconditionFailed = errors.New("objectstore: precondition failed")

	// ErrUnknownOutcome means a Put failed in a way that leaves open whether the
	// write happened: a timeout, a canceled context, a lost connection or a 5xx.
	ErrUnknownOutcome = errors.New("objectstore: unknown outcome")

	// ErrInvalidCondition is returned by Put for an empty condition, without
	// sending a request.
	ErrInvalidCondition = errors.New("objectstore: invalid condition")

	// ErrInvalidKey is returned for a key that S3 would reject, without sending
	// a request.
	ErrInvalidKey = errors.New("objectstore: invalid key")
)

// MaxKeyLen is the longest key S3 accepts, in bytes.
const MaxKeyLen = 1024

// ValidateKey returns ErrInvalidKey unless key is valid UTF-8 and 1 to
// MaxKeyLen bytes long. Get, Put and Delete call it before sending a request.
func ValidateKey(key string) error {
	if key == "" || len(key) > MaxKeyLen || !utf8.ValidString(key) {
		return fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return nil
}

// Version identifies one write of an object: the ETag on S3, the generation on
// GCS. It is opaque, and it can repeat when the content repeats.
type Version string

// Condition is the precondition of a Put. The zero value is invalid, so every
// Put is either create-only or conditional on a version.
type Condition struct {
	createOnly bool
	ifMatch    Version
}

// CreateOnly returns a condition that holds only when the key doesn't exist.
func CreateOnly() Condition { return Condition{createOnly: true} }

// IfMatch returns a condition that holds only when the object has version v.
func IfMatch(v Version) Condition { return Condition{ifMatch: v} }

// IsCreateOnly reports whether c was made by CreateOnly.
func (c Condition) IsCreateOnly() bool { return c.createOnly }

// MatchVersion returns the version passed to IfMatch, or "" for CreateOnly.
func (c Condition) MatchVersion() Version { return c.ifMatch }

// Validate returns ErrInvalidCondition for the zero condition and for IfMatch
// with an empty version.
func (c Condition) Validate() error {
	if !c.createOnly && c.ifMatch == "" {
		return ErrInvalidCondition
	}
	return nil
}

// Object is the result of Get. The caller closes Body.
type Object struct {
	Body    io.ReadCloser
	Size    int64
	Version Version
}

// SizedBody returns body with an error in place of io.EOF when it holds fewer
// or more than size bytes. A reply that ends with its connection looks complete
// when it is cut short, and a cut protobuf message can still decode.
func SizedBody(body io.ReadCloser, size int64) io.ReadCloser {
	return &sizedBody{ReadCloser: body, left: size}
}

type sizedBody struct {
	io.ReadCloser
	left int64
}

func (b *sizedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	switch {
	case b.left < 0:
		return n, errors.New("objectstore: body is longer than its size")
	case b.left > 0 && errors.Is(err, io.EOF):
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

// Entry is one result of List.
type Entry struct {
	Key     string
	Size    int64
	Version Version

	// LastModified comes from the store's clock. GC uses it to judge age.
	LastModified time.Time

	// IsPrefix marks a common prefix, returned when List has a delimiter.
	// Only Key is set on a prefix entry.
	IsPrefix bool
}

// Getter reads objects.
type Getter interface {
	// Get returns the object at key. When ifNoneMatch is the current version,
	// it returns ErrNotModified.
	Get(ctx context.Context, key string, ifNoneMatch Version) (*Object, error)
}

// Putter writes objects. Every write is conditional.
type Putter interface {
	// Put writes size bytes from body to key if cond holds, and returns the new
	// version.
	Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond Condition) (Version, error)
}

// Lister lists keys.
type Lister interface {
	// List returns the entries under prefix in lexicographic order. With a
	// delimiter, keys that share a prefix up to the delimiter come back as one
	// IsPrefix entry. List is not a snapshot: on S3, writes made while it runs
	// may or may not appear.
	List(ctx context.Context, prefix, delimiter string) iter.Seq2[Entry, error]

	// ListAfter is List without a delimiter, from the first key after the key
	// after. It saves listing what a caller has already seen.
	ListAfter(ctx context.Context, prefix, after string) iter.Seq2[Entry, error]
}

// Deleter deletes objects. Only GC deletes.
type Deleter interface {
	// Delete removes key. Deleting a missing key succeeds.
	Delete(ctx context.Context, key string) error
}
