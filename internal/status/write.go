package status

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	// ErrDenied means access could not be confirmed before a write.
	ErrDenied = errors.New("status: access recheck failed")
	// ErrStore means the store failed before any write could land.
	ErrStore = errors.New("status: store request failed")
	// ErrContention means other writers won until the retry limit.
	ErrContention = errors.New("status: contention")
	// ErrUnknownOutcome means a write could have landed.
	ErrUnknownOutcome = errors.New("status: outcome unknown")
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Report is one authorized request for a commit already checked in Git.
// Row carries the request's fresh ULID and must stay unchanged.
// Recheck must confirm access, the repository ID, subject and token
// before each PUT, including resends.
type Report struct {
	RepoID, Commit string
	Row            *margitv1.CommitStatus
	Recheck        func(context.Context) bool
}

// Publish prepends one row. Only ErrUnknownOutcome leaves open whether the
// report landed. A changed version allows a new attempt only when it also
// rules out eviction of our row. Its errors contain only fixed causes,
// safe for the handler to log. See ADR 0131.
func Publish(ctx context.Context, s store, r Report) error {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	base, err := Read(ctx, s, r.RepoID, r.Commit)
	switch {
	case errors.Is(err, ErrCorrupt):
		// Even a store error can wrap ErrCorrupt and include private data.
		return fmt.Errorf("%w: initial read", ErrCorrupt)
	case err != nil && !errors.Is(err, objectstore.ErrNotFound):
		return fmt.Errorf("%w: initial read", ErrStore)
	case find(base, r.Row.GetRequestId()) != nil:
		return fmt.Errorf("%w: request ID already present", ErrCorrupt)
	}

	for retries := 0; ; retries++ {
		b, err := r.prepare(base)
		if err != nil {
			return err
		}
		base, err = r.send(ctx, s, base, b)
		if !errors.Is(err, ErrContention) {
			return err
		}
		if retries == 5 || time.Since(start) >= 10*time.Second ||
			wal.WaitResend(ctx, min(retries, 2)) != nil || time.Since(start) >= 10*time.Second {
			return ErrContention
		}
	}
}

func (r Report) prepare(base Snapshot) ([]byte, error) {
	// Keep unknown fields on the list and each retained row. Keep the
	// original snapshot intact to recognize its first row on read-back.
	next := proto.CloneOf(base.Statuses)
	if next == nil {
		next = &margitv1.CommitStatuses{SchemaVersion: 1, RepoId: r.RepoID, Commit: r.Commit}
	}
	next.WriterToken = make([]byte, 16)
	_, _ = rand.Read(next.GetWriterToken())
	rows := next.GetRows()
	next.Rows = append([]*margitv1.CommitStatus{r.Row}, rows[:min(len(rows), maxRows-1)]...)
	return Encode(r.RepoID, r.Commit, next)
}

// send uses identical bytes and a single condition across all resends.
// A refusal or local error on a resend can't settle an earlier PUT.
func (r Report) send(ctx context.Context, s store, base Snapshot, b []byte) (Snapshot, error) {
	cond := objectstore.IfMatch(base.Version)
	if base.Version == "" {
		cond = objectstore.CreateOnly()
	}
	for resends := 0; ; resends++ {
		if r.Recheck == nil || !r.Recheck(ctx) || ctx.Err() != nil {
			if resends > 0 {
				return Snapshot{}, fmt.Errorf("%w: resend prevented", ErrUnknownOutcome)
			}
			if ctx.Err() != nil {
				return Snapshot{}, fmt.Errorf("%w: deadline before write", ErrStore)
			}
			return Snapshot{}, ErrDenied
		}
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		_, err := s.Put(rctx, key(r.RepoID, r.Commit), bytes.NewReader(b), int64(len(b)), cond)
		cancel()
		if err == nil {
			return Snapshot{}, nil
		}
		if !errors.Is(err, objectstore.ErrUnknownOutcome) && !errors.Is(err, objectstore.ErrPreconditionFailed) {
			if resends > 0 {
				return Snapshot{}, fmt.Errorf("%w: resend failed", ErrUnknownOutcome)
			}
			return Snapshot{}, fmt.Errorf("%w: write", ErrStore)
		}

		back, err := r.readBack(ctx, s)
		if err != nil {
			return Snapshot{}, err
		}
		if own := find(back, r.Row.GetRequestId()); own != nil {
			if sameRow(own, r.Row) {
				return Snapshot{}, nil
			}
			return Snapshot{}, fmt.Errorf("%w: request ID mismatch", ErrUnknownOutcome)
		}
		if back.Version != base.Version {
			if lost(base, back) {
				return back, ErrContention
			}
			return Snapshot{}, fmt.Errorf("%w: possible eviction", ErrUnknownOutcome)
		}
		if resends == 3 || wal.WaitResend(ctx, resends) != nil {
			return Snapshot{}, fmt.Errorf("%w: unchanged version", ErrUnknownOutcome)
		}
	}
}

func (r Report) readBack(ctx context.Context, s objectstore.Getter) (Snapshot, error) {
	for attempt := 0; ; attempt++ {
		back, err := Read(ctx, s, r.RepoID, r.Commit)
		switch {
		case err == nil, errors.Is(err, objectstore.ErrNotFound):
			return back, nil
		case errors.Is(err, ErrCorrupt):
			return Snapshot{}, fmt.Errorf("%w: corrupt read-back", ErrUnknownOutcome)
		case wal.WaitResend(ctx, min(attempt, 2)) != nil:
			return Snapshot{}, fmt.Errorf("%w: read-back failed", ErrUnknownOutcome)
		}
	}
}

// A later prepend would have evicted the old first row before ours.
// On a competing creation a full list leaves no such evidence.
func lost(base, back Snapshot) bool {
	if base.Statuses == nil {
		return len(back.Statuses.GetRows()) < maxRows
	}
	first := base.Statuses.GetRows()[0]
	return sameRow(first, find(back, first.GetRequestId()))
}

// proto.Equal can ignore the order of unknown fields with different numbers.
// A pod that does not know those fields cannot tell whether order matters.
func sameRow(a, b *margitv1.CommitStatus) bool {
	return proto.Equal(a, b) && bytes.Equal(a.ProtoReflect().GetUnknown(), b.ProtoReflect().GetUnknown())
}

func find(s Snapshot, id string) *margitv1.CommitStatus {
	for _, row := range s.Statuses.GetRows() {
		if row.GetRequestId() == id {
			return row
		}
	}
	return nil
}
