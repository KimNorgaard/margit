package sshlogin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The external digest authenticates this exact copy. The signing keys
// used at backup time may since have been compromised (ADR 0104).
func decodeBackup(directoryID string, backup []byte, digest [sha256.Size]byte) (*margitv1.SSHLoginKeys, error) {
	if sha256.Sum256(backup) != digest {
		return nil, errors.New("sshlogin: the copy has another SHA-256 digest")
	}
	payload, sigs, err := envelope(backup)
	if err != nil {
		return nil, err
	}
	for _, sig := range sigs {
		if sig.GetKeyId() == "" || len(sig.GetValue()) == 0 {
			return nil, ErrCorrupt
		}
	}
	a, b := sigs[0].GetAlgorithm(), sigs[1].GetAlgorithm()
	if a == signing.ECDSAP384 {
		a, b = b, a
	}
	if a != signing.MLDSA87 || b != signing.ECDSAP384 {
		return nil, ErrCorrupt
	}
	return decodeRegistry(directoryID, payload)
}

// Restore requires a fresh writer, stopped pods and the verified independent
// evidence required by PlanRestore. The operator supplies the backup digest
// from outside the bucket. Only when independent records prove rollback
// does staleEpoch name the earlier live epoch to replace.
func (w *Writer) Restore(ctx context.Context, backup []byte, digest [sha256.Size]byte, staleEpoch string, events iter.Seq2[*margitv1.AuditEvent, error]) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.used {
		return errors.New("sshlogin: restore requires a fresh writer")
	}
	w.used = true
	r := w.reader
	keys, err := decodeBackup(r.directoryID, backup, digest)
	if err != nil {
		return fmt.Errorf("sshlogin: verify backup: %w", err)
	}

	// Pin the target before reading evidence. A damaged registry
	// supplies only the condition for replacing it.
	readCtx, stop := context.WithTimeout(ctx, time.Minute)
	live, version, err := r.fetch(readCtx)
	stop()
	cond := objectstore.IfMatch(version)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		cond = objectstore.CreateOnly()
	case errors.Is(err, errUnsupported):
		return fmt.Errorf("sshlogin: cannot replace live registry: %w", err)
	case version != "" && (errors.Is(err, ErrCorrupt) || errors.Is(err, signing.ErrSignature)):
		live = nil
	case err != nil:
		return fmt.Errorf("sshlogin: read restore target: %w", err)
	}
	// Epoch IDs prove neither order nor coverage.
	var different string
	if live != nil && live.GetEpoch() != keys.GetEpoch() {
		different = live.GetEpoch()
	}
	if staleEpoch != different {
		return errors.New("sshlogin: epoch mismatch, confirm only a proven rollback to the exact earlier epoch or keep SSH off")
	}
	next, err := PlanRestore(r.directoryID, keys, events)
	if err != nil {
		return err
	}
	if !coversLive(live, next) {
		return errors.New("sshlogin: restore would lose a key or revocation, check the backup and audit evidence")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	next.Epoch = ulid.New(time.Now())
	err = w.publish(ctx, next, proposal{op: margitv1.SSHLoginOperation_SSH_LOGIN_OPERATION_RESTORE}, cond)
	if !errors.Is(err, ErrUnknownOutcome) {
		return err
	}
	// Never repeat restore over an intervening change.
	stored, _, readErr := r.Read(ctx, Command)
	if readErr == nil && proto.Equal(stored, next) {
		return nil
	}
	return errors.Join(err, readErr)
}

// A signed registry can disprove coverage even though a replay means
// it can never prove it. Never take keys or grants from the live object.
func coversLive(live, next *margitv1.SSHLoginKeys) bool {
	revoked := make(map[string]bool, len(next.GetKeys()))
	for _, k := range next.GetKeys() {
		revoked[string(k.GetFingerprint())] = k.GetRevoked()
	}
	for _, k := range live.GetKeys() {
		if barred, ok := revoked[string(k.GetFingerprint())]; !ok || k.GetRevoked() && !barred {
			return false
		}
	}
	return true
}
