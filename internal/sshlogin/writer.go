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
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// ErrUnknownOutcome means the registry write may have landed.
var ErrUnknownOutcome = errors.New("sshlogin: registry write outcome unknown")

// Writer changes the registry on behalf of the operator or a key owner.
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

	// Initialization, like offline restore, permits an absent registry.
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
	err = w.publish(ctx, next, proposal{op: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_INIT}, objectstore.CreateOnly())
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
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN, sshsig.Fingerprint{}, nil)
}

// RevokeAsOperator permanently bars the fingerprint, even if its owner is
// suspended. It leaves an existing tombstone alone.
func (w *Writer) RevokeAsOperator(ctx context.Context, fp sshsig.Fingerprint) error {
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE, fp, nil)
}

// Exempt excludes a tombstone from its owner's total. The fingerprint
// remains barred and still counts toward the registry limit.
func (w *Writer) Exempt(ctx context.Context, fp sshsig.Fingerprint) error {
	return w.change(ctx, margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT, fp, nil)
}

func (w *Writer) change(ctx context.Context, op margitv1.SSHLoginOperation, fp sshsig.Fingerprint, request *ownerChange) error {
	r := w.Reader()
	owner, purpose := request.caller(op)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var previous *margitv1.SSHLoginKeys
	var original *margitv1.SSHLoginKey
	var pending error
	for attempt := 0; ; attempt++ {
		next, version, err := r.Read(ctx, purpose)
		if err != nil {
			return errors.Join(pending, fmt.Errorf("sshlogin: read before change: %w", err))
		}
		// Another writer can propose the same generation.
		if previous != nil && (proto.Equal(next, previous) || request.confirmed(next, fp)) {
			return nil
		}
		var key *margitv1.SSHLoginKey
		if request != nil {
			key, err = request.apply(next, op, fp)
			if err != nil {
				return changeError(pending, err)
			}
		} else if op != margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_SIGN {
			key = find(next, fp)
			if key == nil {
				return errors.Join(pending, errors.New("sshlogin: key not found"))
			}
			// A different writer can have made the same permanent change.
			exempt := op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT
			if key.GetExempt() || !exempt && key.GetRevoked() {
				return nil
			}
			if attempt == 0 {
				if exempt && !key.GetRevoked() {
					return errors.New("sshlogin: cannot exempt an active key")
				}
				original = proto.CloneOf(key)
			} else if !proto.Equal(key, original) {
				// Don't repeat the change over a concurrent renewal.
				return pending
			}
		}
		if next.GetGeneration() == math.MaxUint64 {
			return errors.Join(pending, errors.New("sshlogin: registry generation exhausted"))
		}
		next.Generation++
		err = w.publish(ctx, next, proposal{op: op, key: key, owner: owner}, objectstore.IfMatch(version))
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrUnknownOutcome) {
			return changeError(pending, err)
		}
		if request != nil {
			request.attempts = append(request.attempts, key)
		}
		previous, pending = next, err
		if err := wal.WaitResend(ctx, attempt); err != nil {
			return errors.Join(pending, err)
		}
	}
}

func find(keys *margitv1.SSHLoginKeys, fp sshsig.Fingerprint) *margitv1.SSHLoginKey {
	for _, key := range keys.GetKeys() {
		if bytes.Equal(fp[:], key.GetFingerprint()) {
			return key
		}
	}
	return nil
}

type proposal struct {
	op    margitv1.SSHLoginOperation
	key   *margitv1.SSHLoginKey
	owner *Owner
}

func (w *Writer) publish(ctx context.Context, next *margitv1.SSHLoginKeys, p proposal, cond objectstore.Condition) error {
	op, key, owner := p.op, p.key, p.owner
	next.WriterToken = make([]byte, 16)
	_, _ = rand.Read(next.GetWriterToken())
	r := w.reader
	restore := op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE
	if key != nil || restore {
		// The registry needs the audit event ID before we can sign it.
		// Check the local keys first to avoid writing an unverifiable event.
		msg := []byte("margit-store ssh-login-keys preflight\x00" + r.directoryID)
		sigs, err := w.signer.Sign(msg)
		if err != nil {
			return err
		}
		if err := r.verifier.VerifyTrusted(ctx, msg, sigs); err != nil {
			return fmt.Errorf("sshlogin: check signing keys: %w", err)
		}
		if owner != nil {
			if err := owner.check(ctx, r); err != nil {
				return err
			}
		}
		if err := w.record(ctx, next, p); err != nil {
			return err
		}
		if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE || op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT {
			key.Revoked, key.Grant = true, nil
			key.Exempt = op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_EXEMPT
		}
	}
	b, err := Encode(ctx, w.signer, r.verifier, r.directoryID, next)
	if err != nil {
		return err
	}
	if key == nil && !restore {
		if err := w.record(ctx, next, p); err != nil {
			return err
		}
	}

	if owner != nil {
		if err := owner.check(ctx, r); err != nil {
			return err
		}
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

func (w *Writer) record(ctx context.Context, next *margitv1.SSHLoginKeys, p proposal) error {
	op, key, owner := p.op, p.key, p.owner
	change := &margitv1.SSHLoginKeysChanged{
		Operation: op, DirectoryId: next.GetDirectoryId(), Epoch: next.GetEpoch(), Generation: next.GetGeneration(),
		Fingerprint: key.GetFingerprint(), Algorithm: key.GetAlgorithm(), AccountId: key.GetAccountId(),
		GrantTokenId: key.GetGrant().GetTokenId(), GrantExpires: key.GetGrant().GetExpiresAt(),
	}
	e := &margitv1.AuditEvent{Actor: "operator", Body: &margitv1.AuditEvent_SshLoginKeysChanged{SshLoginKeysChanged: change}}
	if owner != nil {
		e.Actor, e.ActorTokenId, e.RequestId = owner.Actor.Subject, owner.Actor.TokenID, owner.Actor.RequestID
		if op != margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_REVOKE {
			change.Scopes = key.GetGrant().GetScopes()
		}
	}
	if err := w.audit.Write(ctx, e); err != nil {
		return fmt.Errorf("sshlogin: record registry change: %w", err)
	}
	if key != nil {
		key.EventId = e.GetId()
	} else if op == margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE {
		for _, k := range next.GetKeys() {
			if k.GetEventId() == "" {
				k.EventId = e.GetId()
			}
		}
	}
	return nil
}
