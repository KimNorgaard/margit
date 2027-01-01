package sshlogin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Key is the bucket key of the login registry.
const Key = "auth/ssh-login-keys"

// Purpose identifies the slot reserved for a registry read.
type Purpose uint8

// Each caller has its own slot so that logins cannot block revocations.
const (
	Authentication Purpose = iota
	Command
	Browser
	Revocation
	purposeCount
)

// ErrDisabled means SSH needs repair and a restart. Other read errors
// refuse the request but allow another attempt.
var ErrDisabled = errors.New("sshlogin: registry disabled until restart")

// Reader holds one pod's registry checks. It caches no keys or grants.
type Reader struct {
	store       objectstore.Getter
	verifier    *signing.Verifier
	directoryID string
	slots       [purposeCount]chan struct{}
	disabled    chan struct{}

	mu      sync.Mutex
	epoch   string
	ready   bool
	highest uint64
	failure error // immutable once disabled closes
	reason  string
}

// NewReader returns a reader shared by all four callers on the pod.
func NewReader(store objectstore.Getter, verifier *signing.Verifier, directoryID string) *Reader {
	r := &Reader{store: store, verifier: verifier, directoryID: directoryID, disabled: make(chan struct{})}
	for i := range r.slots {
		r.slots[i] = make(chan struct{}, 1)
	}
	return r
}

// Disabled closes when a permanent registry failure requires a restart.
func (r *Reader) Disabled() <-chan struct{} { return r.disabled }

// DisabledReason returns a fixed log message or "" while the reader is usable.
func (r *Reader) DisabledReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reason
}

// Epoch returns the epoch for starting a sign-in, or "" before the first
// verified read or once SSH is disabled.
func (r *Reader) Epoch() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || r.failure != nil {
		return ""
	}
	return r.epoch
}

// Read returns a fresh, verified registry and the version that supplied it.
// Waiting for the slot and verification count against the same 30 seconds.
func (r *Reader) Read(ctx context.Context, purpose Purpose) (*margitv1.SSHLoginKeys, objectstore.Version, error) {
	if purpose >= purposeCount {
		return nil, "", errors.New("sshlogin: invalid read purpose")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	slot := r.slots[purpose]
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case <-r.disabled:
		return nil, "", r.failure
	case slot <- struct{}{}:
	}

	// VerifyTrusted can wait on a lock across another key set read. Let the
	// caller time out, but keep the slot until the work actually finishes.
	var (
		keys    *margitv1.SSHLoginKeys
		version objectstore.Version
		err     error
	)
	done := make(chan struct{})
	go func() {
		defer func() { <-slot }()
		keys, version, err = r.check(ctx)
		close(done)
	}()
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case <-r.disabled:
		return nil, "", r.failure
	case <-done:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return nil, "", r.failure
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err == nil {
		// A late result can raise the generation floor but cannot enable sign-in.
		r.ready = true
	}
	return keys, version, err
}

func (r *Reader) check(ctx context.Context) (*margitv1.SSHLoginKeys, objectstore.Version, error) {
	// A GET that finishes later may legitimately have read an older version.
	r.mu.Lock()
	floor, failure := r.highest, r.failure
	r.mu.Unlock()
	if failure != nil {
		return nil, "", failure
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	keys, version, err := r.fetch(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return nil, "", r.failure
	}
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		r.reason = "missing registry"
	case errors.Is(err, signing.ErrSignature):
		r.reason = "untrusted signature"
	case errors.Is(err, ErrCorrupt):
		r.reason = "invalid registry"
	case err != nil:
		return nil, "", err
	case r.epoch != "" && keys.GetEpoch() != r.epoch:
		r.reason, err = "changed epoch", ErrCorrupt
	case keys.GetGeneration() < floor:
		r.reason, err = "generation rollback", ErrCorrupt
	}
	if err != nil {
		r.failure = fmt.Errorf("%w: %w", ErrDisabled, err)
		close(r.disabled)
		return nil, "", r.failure
	}
	r.highest = max(r.highest, keys.GetGeneration())
	r.epoch = keys.GetEpoch()
	return keys, version, nil
}

// Only offline restore can use the version of a damaged registry.
// check discards the version on every error.
func (r *Reader) fetch(ctx context.Context) (*margitv1.SSHLoginKeys, objectstore.Version, error) {
	o, err := r.store.Get(ctx, Key, "")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = o.Body.Close() }()
	if o.Size <= 0 || o.Size > MaxSize || o.Version == "" {
		return nil, o.Version, ErrCorrupt
	}
	b, err := io.ReadAll(io.LimitReader(o.Body, o.Size+1))
	if err != nil {
		return nil, "", fmt.Errorf("sshlogin: read registry: %w", err)
	}
	if int64(len(b)) != o.Size {
		return nil, "", errors.New("sshlogin: registry body did not end at its declared size")
	}
	keys, err := Decode(ctx, r.verifier, r.directoryID, b)
	return keys, o.Version, err
}
