// Package status stores Gitea commit statuses for display. Admission never
// reads these objects. See docs/adr/0131-gitea-commit-statuses.md.
package status

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	requestTimeout = 10 * time.Second
	maxSize        = 64 << 10
	maxRows        = 30
)

// ErrCorrupt means the object or its key failed validation.
var ErrCorrupt = errors.New("status: corrupt")

// Snapshot holds the whole list and the version that returned it.
type Snapshot struct {
	Statuses *margitv1.CommitStatuses
	Version  objectstore.Version
}

func key(repoID, commit string) string { return "compat/statuses/" + repoID + "/" + commit }

func validKey(repoID, commit string) bool {
	return ulid.Valid(repoID) && reviewindex.ValidCommit(commit)
}

// Read returns a snapshot for one commit. Only an absent object gives
// objectstore.ErrNotFound. An empty object is corrupt.
func Read(ctx context.Context, g objectstore.Getter, repoID, commit string) (Snapshot, error) {
	if !validKey(repoID, commit) {
		return Snapshot{}, fmt.Errorf("%w: invalid key", ErrCorrupt)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	o, err := g.Get(ctx, key(repoID, commit), "")
	if err != nil {
		return Snapshot{}, fmt.Errorf("status: get: %w", err)
	}
	defer func() { _ = o.Body.Close() }()
	if o.Size > maxSize || o.Version == "" {
		return Snapshot{}, fmt.Errorf("%w: size or store version", ErrCorrupt)
	}
	b, err := io.ReadAll(io.LimitReader(o.Body, maxSize+1))
	if errors.Is(err, objectstore.ErrNotFound) {
		// GET found a version. Losing the body cannot prove absence.
		return Snapshot{}, errors.New("status: lost object body")
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("status: read: %w", err)
	}
	if int64(len(b)) != o.Size {
		return Snapshot{}, fmt.Errorf("%w: size mismatch", ErrCorrupt)
	}
	m, err := Decode(repoID, commit, b)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Statuses: m, Version: o.Version}, nil
}

// Encode validates the list against its key and keeps unknown fields.
func Encode(repoID, commit string, m *margitv1.CommitStatuses) ([]byte, error) {
	if err := validate(repoID, commit, m); err != nil {
		return nil, err
	}
	if proto.Size(m) > maxSize {
		return nil, fmt.Errorf("%w: too large", ErrCorrupt)
	}
	b, err := proto.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("%w: encode", ErrCorrupt)
	}
	return b, nil
}

// Decode checks the entire list before returning any row.
func Decode(repoID, commit string, b []byte) (*margitv1.CommitStatuses, error) {
	if len(b) > maxSize {
		return nil, fmt.Errorf("%w: too large", ErrCorrupt)
	}
	// Count before allocating. A 64 KiB object can fit 32,768 empty rows.
	rows := 0
	for rest := b; len(rest) > 0; {
		num, typ, n := protowire.ConsumeField(rest)
		if n < 0 {
			return nil, fmt.Errorf("%w: wire format", ErrCorrupt)
		}
		if num == 5 && typ == protowire.BytesType {
			rows++
			if rows > maxRows {
				return nil, fmt.Errorf("%w: too many rows", ErrCorrupt)
			}
		}
		rest = rest[n:]
	}
	m := new(margitv1.CommitStatuses)
	if err := proto.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("%w: decode", ErrCorrupt)
	}
	if err := validate(repoID, commit, m); err != nil {
		return nil, err
	}
	return m, nil
}

func validate(repoID, commit string, m *margitv1.CommitStatuses) error {
	switch {
	case m.GetSchemaVersion() != 1:
		return fmt.Errorf("%w: unsupported schema version", ErrCorrupt)
	case !validKey(repoID, commit) || m.GetRepoId() != repoID || m.GetCommit() != commit:
		return fmt.Errorf("%w: key mismatch", ErrCorrupt)
	case len(m.GetWriterToken()) != 16:
		return fmt.Errorf("%w: writer token", ErrCorrupt)
	case len(m.GetRows()) == 0 || len(m.GetRows()) > maxRows:
		return fmt.Errorf("%w: row count", ErrCorrupt)
	case !validUnknown(m):
		return fmt.Errorf("%w: unknown fields", ErrCorrupt)
	}
	seen := make(map[string]bool, len(m.GetRows()))
	for _, row := range m.GetRows() {
		if !validRow(row) || seen[row.GetRequestId()] {
			return fmt.Errorf("%w: invalid or repeated row", ErrCorrupt)
		}
		seen[row.GetRequestId()] = true
	}
	return nil
}

func validRow(row *margitv1.CommitStatus) bool {
	switch row.GetState() {
	case "pending", "success", "error", "failure", "warning":
		return ulid.Valid(row.GetRequestId()) && ulid.Valid(row.GetTokenId()) &&
			reviewindex.ValidReporter(row.GetReporterSubject()) && reviewindex.ValidCheckContext(row.GetContext()) &&
			len(row.GetDescription()) <= 255 && reviewindex.ValidTargetURL(row.GetTargetUrl()) && validUnknown(row)
	default:
		return false
	}
}

// An encoder appends unknown fields after the checked ones. A field using
// a known number there could replace a value that passed validation.
func validUnknown(m proto.Message) bool {
	r := m.ProtoReflect()
	for b := r.GetUnknown(); len(b) > 0; {
		num, _, n := protowire.ConsumeField(b)
		if n < 0 || !num.IsValid() || r.Descriptor().Fields().ByNumber(num) != nil {
			return false
		}
		b = b[n:]
	}
	return true
}
