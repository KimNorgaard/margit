// Package audit writes and reads signed host-level audit events under
// audit/<ulid>. See docs/adr/0026-audit-log.md.
package audit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Prefix is the key prefix of every audit event.
const Prefix = "audit/"

// writeTimeout bounds a write and the read-back of an unknown outcome.
const writeTimeout = time.Minute

// maxSize bounds what Read loads. An event holds a few short strings, so
// anything larger isn't an event.
const maxSize = 64 << 10

// messagePrefix separates signed audit events from WAL entries and other
// data signed with the same keys.
const messagePrefix = "margit.v1.AuditEvent\x00"

// endorsementScope is the scope of endorsements of audit events, signing.ScopeAudit.
const endorsementScope = "audit"

// ErrCorrupt means an object under Prefix isn't an event, or holds the event
// of another key.
var ErrCorrupt = errors.New("audit: object isn't the event its key names")

// ErrTooLarge means Write refused an event that Read would refuse.
var ErrTooLarge = errors.New("audit: event too large")

// ErrReservedActor means Write refused an actor that only merge cancellations
// in the WAL have.
var ErrReservedActor = errors.New("audit: actor is reserved for merge cancellations")

// Signer signs events. internal/signing implements it.
type Signer interface {
	// Sign returns one signature over msg per algorithm.
	Sign(msg []byte) ([]*margitv1.Signature, error)
}

// Verifier checks the signatures of events. internal/signing implements it.
type Verifier interface {
	// Verify returns an error unless sigs prove that trusted keys signed msg.
	// scope names what a revoked key's endorsement must cover.
	Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error
}

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Writer writes signed audit events.
type Writer struct {
	s      store
	signer Signer
	now    func() time.Time
}

// NewWriter returns a Writer that signs events with signer. now sets event
// times and IDs.
func NewWriter(s interface {
	objectstore.Getter
	objectstore.Putter
}, signer Signer, now func() time.Time,
) *Writer {
	return &Writer{s: s, signer: signer, now: now}
}

// Write sets e's ID and time, signs it and writes it create-only to
// audit/<id>. The caller sets the actor fields and the body. An error means
// the event may be missing, so the caller must not go on with the action.
func (w *Writer) Write(ctx context.Context, e *margitv1.AuditEvent) error {
	now := w.now()
	e.Id, e.Time = ulid.New(now), timestamppb.New(now)
	eb, err := proto.Marshal(e)
	if err != nil {
		return fmt.Errorf("audit: encode event: %w", err)
	}

	// Unknown fields are encoded last, so one can replace the actor in e. The
	// check covers the actor that a reader gets.
	got := &margitv1.AuditEvent{}
	if err := proto.Unmarshal(eb, got); err != nil {
		return fmt.Errorf("audit: encode event: %w", err)
	}
	if authn.IsForgeActor(e.GetActor()) || authn.IsForgeActor(got.GetActor()) {
		return ErrReservedActor
	}

	sigs, err := w.signer.Sign(Message(eb))
	if err != nil {
		return fmt.Errorf("audit: sign event: %w", err)
	}
	b, err := proto.Marshal(&margitv1.SignedAuditEvent{Event: eb, Signatures: sigs})
	if err != nil {
		return fmt.Errorf("audit: encode signed event: %w", err)
	}
	if len(b) > maxSize {
		return fmt.Errorf("%w: event is %d bytes, over %d", ErrTooLarge, len(b), maxSize)
	}

	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	// The key holds a fresh ULID, so an object there with other bytes can
	// only be another writer's, and createonly reports it as ErrExists.
	err = createonly.Put(ctx, w.s, Prefix+e.GetId(), b, func(stored []byte) (bool, error) {
		return bytes.Equal(stored, b), nil
	})
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}

// Read reads the event at key and returns it with its signed envelope. It verifies the signatures with v before it
// decodes the event, and the event's ID must equal the ULID in key, so an
// event copied to another key is refused. An event whose body type this code
// doesn't know has no body, and callers skip it.
func Read(ctx context.Context, g objectstore.Getter, v Verifier, key string) (*margitv1.SignedAuditEvent, *margitv1.AuditEvent, error) {
	o, err := g.Get(ctx, key, "")
	if err != nil {
		return nil, nil, fmt.Errorf("audit: read %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(o.Body, maxSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("audit: read %s: %w", key, err)
	}
	if len(b) > maxSize {
		return nil, nil, fmt.Errorf("%w: %s is over %d bytes", ErrCorrupt, key, maxSize)
	}
	se, err := decodeSigned(b)
	if err != nil {
		return nil, nil, fmt.Errorf("audit: read %s: %w", key, err)
	}
	if err := v.Verify(ctx, endorsementScope, Message(se.GetEvent()), se.GetSignatures()); err != nil {
		return nil, nil, fmt.Errorf("audit: read %s: %w", key, err)
	}
	e, err := decodeEvent(se)
	if err != nil {
		return nil, nil, fmt.Errorf("audit: read %s: %w", key, err)
	}
	id, ok := strings.CutPrefix(key, Prefix)
	if !ok || !ulid.Valid(id) || e.GetId() != id {
		return nil, nil, fmt.Errorf("%w: %s holds event %q", ErrCorrupt, key, e.GetId())
	}
	return se, e, nil
}

// Message returns the bytes the signatures over event cover.
func Message(event []byte) []byte {
	return append([]byte(messagePrefix), event...)
}

func decodeSigned(b []byte) (*margitv1.SignedAuditEvent, error) {
	se := &margitv1.SignedAuditEvent{}
	if err := proto.Unmarshal(b, se); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return se, nil
}

func decodeEvent(se *margitv1.SignedAuditEvent) (*margitv1.AuditEvent, error) {
	e := &margitv1.AuditEvent{}
	if err := proto.Unmarshal(se.GetEvent(), e); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorrupt, err)
	}
	return e, nil
}
