package accounts

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"log/slog"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
)

// maxWarmUpBackoff is the wal.WaitResend argument at which the waits of WarmUp
// stop growing. The wait is then 16 to 32 seconds.
const maxWarmUpBackoff = 6

// WarmUp loads the live directory until the archive confirms it, so that no
// request has to wait for the replay of the history. It returns nil once r holds
// a confirmed generation. r must come from NewV2, or the result is ErrConfig.
//
// The caller runs it in a goroutine at startup, on a context that lives as long
// as the process. Neither readiness nor service accounts may depend on it, so its
// error must not stop the process.
//
// It tries again with backoff after every failure except the archive's permanent
// refusal, which it returns. A load that another call overtook, so that r holds no
// confirmation, counts as a failure. An operator can still repair a missing or
// rolled-back directory, and r accepts the repaired one without a restart. If ctx
// ends first, it returns the error of ctx.
//
// It logs each failure as a fixed reason, because the text of a store's error
// isn't under this package's control. The returned refusal has the full text.
func (r *Repository) WarmUp(ctx context.Context, log *slog.Logger) error {
	if r.schema != schemaVersion2 {
		return fmt.Errorf("%w: warm-up needs a version 2 repository", ErrConfig)
	}
	for attempt := 0; ; attempt++ {
		_, err := r.Load(ctx)
		gen, rejected := r.confirmedGeneration()
		if rejected != nil {
			log.ErrorContext(ctx, "account directory refused until a restart", "reason", failureReason(rejected))
			return rejected
		}
		if err == nil && gen != 0 {
			log.InfoContext(ctx, "account directory confirmed", "generation", gen)
			return nil
		}
		if err == nil {
			// Another call found a later generation in the archive while Load ran, so r
			// kept no confirmation and the next request would still have to replay.
			err = ErrArchive
		}
		if ctx.Err() == nil {
			log.WarnContext(ctx, "account directory not confirmed, trying again", "reason", failureReason(err))
		}
		if err := wal.WaitResend(ctx, min(attempt, maxWarmUpBackoff)); err != nil {
			return fmt.Errorf("accounts: warm up: %w", err)
		}
	}
}

// confirmedGeneration returns the generation whose confirmation r holds, or 0 if
// it holds none, and the archive's permanent refusal if there is one.
func (r *Repository) confirmedGeneration() (gen uint64, rejected error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.confirmed != [sha512.Size384]byte{} {
		gen = r.latest.Directory.GetGeneration()
	}
	return gen, r.rejected
}

// failureReason returns the text of the first known error that err wraps, and
// nothing else from err.
func failureReason(err error) string {
	for _, known := range []error{
		ErrArchiveUnavailable, ErrMissing, ErrRollback, ErrSchemaVersion, ErrMismatch, ErrConfig, ErrCorrupt, ErrFull,
		ErrArchiveConflict, ErrRetention, ErrRecord, ErrSuccessor, ErrIntentMismatch,
		signing.ErrSignature, objectstore.ErrNotFound, ErrArchive,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "read failed"
}
