package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"strings"
	"syscall"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/sshlogin"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func restoreLogins(ctx context.Context, w *sshlogin.Writer, v *signing.Verifier, c signerKeysConfig, backup []byte) error {
	root, err := os.OpenRoot(c.auditDir)
	if err != nil {
		return errors.New("cannot open -audit-dir")
	}
	defer func() { _ = root.Close() }()
	return w.Restore(ctx, backup, c.sum, c.staleEpoch, auditFiles{root}.events(ctx, v))
}

var errAuditFile = errors.New("expected a readable, unchanged regular audit file")

// Read each retained event through the audit reader so it checks the size,
// signatures and signed ID exactly as it would under audit/<ulid>.
type auditFiles struct{ root *os.Root }

func (a auditFiles) Get(_ context.Context, key string, _ objectstore.Version) (*objectstore.Object, error) {
	id, ok := strings.CutPrefix(key, audit.Prefix)
	if !ok || !ulid.Valid(id) {
		return nil, errors.New("invalid audit file name")
	}
	listed, err := a.root.Lstat(id)
	if err != nil || !listed.Mode().IsRegular() {
		return nil, errAuditFile
	}
	f, err := a.root.OpenFile(id, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errAuditFile
	}
	info, err := f.Stat()
	if err != nil || !os.SameFile(listed, info) {
		_ = f.Close()
		return nil, errAuditFile
	}
	return &objectstore.Object{Body: objectstore.SizedBody(f, info.Size()), Size: info.Size()}, nil
}

func (a auditFiles) events(ctx context.Context, v *signing.Verifier) iter.Seq2[*margitv1.AuditEvent, error] {
	var first []byte
	return func(yield func(*margitv1.AuditEvent, error) bool) {
		d, err := a.root.Open(".")
		if err != nil {
			yield(nil, errors.New("cannot list -audit-dir"))
			return
		}
		defer func() { _ = d.Close() }()
		// If racing adds require a second pass, require the same sequence
		// of signed event bodies without holding every event in memory.
		hash := sha256.New()
		for {
			if err := ctx.Err(); err != nil {
				yield(nil, err)
				return
			}
			names, err := d.Readdirnames(1)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				yield(nil, errors.New("cannot list -audit-dir"))
				return
			}
			id := names[0]
			if !ulid.Valid(id) {
				yield(nil, errors.New("expected only ULID file names in -audit-dir"))
				return
			}
			readCtx, cancel := context.WithTimeout(ctx, signerKeysTimeout)
			envelope, event, err := audit.Read(readCtx, a, v, audit.Prefix+id)
			cancel()
			if err != nil {
				yield(nil, fmt.Errorf("verify -audit-dir event %s: %w", id, auditCause(err)))
				return
			}
			sum := sha256.Sum256(envelope.GetEvent())
			_, _ = hash.Write(sum[:])
			if !yield(event, nil) {
				return
			}
		}
		digest := hash.Sum(nil)
		if first != nil && !bytes.Equal(first, digest) {
			yield(nil, errors.New("-audit-dir changed during restore"))
			return
		}
		first = digest
	}
}

// The original error can contain a signed payload field or a store URL.
func auditCause(err error) error {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, errAuditFile, audit.ErrCorrupt, signing.ErrSignature} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	return errors.New("cannot read the event or verify signing keys")
}
