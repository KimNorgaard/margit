package sshlogin

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrUnknownOutcome means the registry write may have landed.
var ErrUnknownOutcome = errors.New("sshlogin: registry write outcome unknown")

// Writer initializes and re-signs the registry on behalf of the operator.
type Writer struct {
	reader *Reader
	store  objectstore.Putter
	signer *signing.Signer
	audit  *audit.Writer

	mu   sync.Mutex
	used bool
}

// NewWriter uses the same store and signing keys for the registry and its audit events.
func NewWriter(s interface {
	objectstore.Getter
	objectstore.Putter
}, signer *signing.Signer, verifier *signing.Verifier, directoryID string,
) *Writer {
	return &Writer{
		reader: NewReader(s, verifier, directoryID), store: s, signer: signer,
		audit: audit.NewWriter(s, signer, time.Now),
	}
}

// Initialize requires the operator to confirm that the deployment never
// had a registry. A missing object alone could mean a loss of revocations.
func (w *Writer) Initialize(ctx context.Context, neverInitialized bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.used {
		return errors.New("sshlogin: initialization requires a fresh writer")
	}
	if !neverInitialized {
		return errors.New("sshlogin: initialization requires confirmation that the deployment never had a registry")
	}
	w.used = true

	// This is the only check where absence is expected.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	o, err := w.reader.store.Get(ctx, Key, "")
	if err == nil {
		_ = o.Body.Close()
		return errors.New("sshlogin: registry already exists")
	}
	if !errors.Is(err, objectstore.ErrNotFound) {
		return fmt.Errorf("sshlogin: check for existing registry: %w", err)
	}
	next := &margitv1.SSHLoginKeys{
		SchemaVersion: 1, DirectoryId: w.reader.directoryID, Epoch: ulid.New(time.Now()), Generation: 1,
	}
	err = w.publish(ctx, next, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT, objectstore.CreateOnly())
	if !errors.Is(err, ErrUnknownOutcome) {
		return err
	}
	// Initialization never retries a write, even if the registry is still missing.
	stored, _, readErr := w.reader.Read(ctx, Command)
	if readErr == nil && proto.Equal(stored, next) {
		return nil
	}
	return errors.Join(err, readErr)
}

// Sign verifies the current registry and signs it again without changing
// the epoch or any key, grant or tombstone.
func (w *Writer) Sign(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.used = true
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var previous *margitv1.SSHLoginKeys
	var pending error
	for attempt := 0; ; attempt++ {
		next, version, err := w.reader.Read(ctx, Command)
		if err != nil {
			return errors.Join(pending, fmt.Errorf("sshlogin: read before signing: %w", err))
		}
		// Another writer can propose the same generation. Only our complete
		// proposal, including its writer token, resolves a lost reply.
		if previous != nil && proto.Equal(next, previous) {
			return nil
		}
		if next.GetGeneration() == math.MaxUint64 {
			return errors.Join(pending, errors.New("sshlogin: registry generation exhausted"))
		}
		next.Generation++
		err = w.publish(ctx, next, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, objectstore.IfMatch(version))
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrUnknownOutcome) {
			return errors.Join(pending, err)
		}
		previous, pending = next, err
		if err := wal.WaitResend(ctx, attempt); err != nil {
			return errors.Join(pending, err)
		}
	}
}

func (w *Writer) publish(ctx context.Context, next *margitv1.SSHLoginKeys, op margitv1.SSHLoginOperation, cond objectstore.Condition) error {
	next.WriterToken = make([]byte, 16)
	_, _ = rand.Read(next.GetWriterToken())
	r := w.reader
	b, err := Encode(ctx, w.signer, r.verifier, r.directoryID, next)
	if err != nil {
		return err
	}
	change := &margitv1.SSHLoginKeysChanged{
		Operation: op, DirectoryId: next.GetDirectoryId(), Epoch: next.GetEpoch(), Generation: next.GetGeneration(),
	}
	e := &margitv1.AuditEvent{Actor: "operator", Body: &margitv1.AuditEvent_SshLoginKeysChanged{SshLoginKeysChanged: change}}
	if err := w.audit.Write(ctx, e); err != nil {
		return fmt.Errorf("sshlogin: record registry change: %w", err)
	}

	putCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = w.store.Put(putCtx, Key, bytes.NewReader(b), int64(len(b)), cond)
	if err == nil {
		r.mu.Lock()
		r.epoch = next.GetEpoch()
		r.highest = max(r.highest, next.GetGeneration())
		r.mu.Unlock()
		return nil
	}
	if !errors.Is(err, objectstore.ErrUnknownOutcome) && !errors.Is(err, objectstore.ErrPreconditionFailed) {
		return fmt.Errorf("sshlogin: write registry: %w", err)
	}

	// A repeated delivery can turn success into a precondition failure.
	return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
}
