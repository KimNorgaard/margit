package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// RecoverMerge makes one attempt to end a pending merge with storage's receipt. It
// returns nil only if the operation is settled, by this call or before it. That says
// nothing about the pull request's current state, because after a canceled merge it
// can have changed again, for example to merging for a later operation.
//
// It takes only the repository ID and the operation ID from op, and reads the rest
// from the database, so an old copy can't cancel with other values than the forge
// recorded.
//
// If storage says that it has no receipt, and the deadline had passed before it was
// asked, RecoverMerge cancels the merge. The merge can still commit first, and
// storage then answers with that receipt. No other answer leads to a cancellation
// (docs/adr/0092-browser-merge.md#recovery).
//
// credential is the forge's own, as for client.GetMergeReceipt, and storage's token
// isn't used. No person, idempotency key or WriteIntent takes part. The caller must
// check a person's access before it shows them anything from the result.
//
// It returns ErrNotFound if the forge has no such operation, and the errors of
// SettleMerge. An error of the client is wrapped and leaves the operation pending. One
// with CodeReceiptNotFound means that the deadline hadn't passed. Storage can have a
// receipt after any error, and calling again is always safe, also from several pods
// at once.
//
// RecoverMerge sets no deadline for storage, so ctx has to have one.
func RecoverMerge(ctx context.Context, db *sql.DB, storage *client.Client, credential string, op MergeOperation) error {
	var expired bool
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		op, err = scanMerge(tx.QueryRowContext(ctx, selectOperation, op.Binding.RepositoryId, op.Binding.OperationId))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// The database set the deadline, so its clock also decides when it has passed.
		var now time.Time
		if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&now); err != nil {
			return fmt.Errorf("pulls: read the time: %w", err)
		}
		expired = now.After(op.Deadline)
		return nil
	})
	if err != nil {
		return err
	}
	if op.State != statePending {
		return nil
	}
	got, err := op.receipt(ctx, storage, credential, expired)
	if err != nil {
		return err
	}
	return SettleMerge(ctx, db, *got)
}

// receipt gets the receipt of op, and cancels the merge if there is none and the
// deadline had expired before the call. The client compares the whole binding.
func (op MergeOperation) receipt(ctx context.Context, storage *client.Client, credential string, expired bool) (*storageapiv1.MergeReceipt, error) {
	got, err := storage.GetMergeReceipt(ctx, op.Org, op.Repo, credential, op.Binding)
	if e, ok := errors.AsType[*client.Error](err); ok && e.Code == client.CodeReceiptNotFound && expired {
		got, err = storage.CancelMerge(ctx, op.Org, op.Repo, credential, op.Binding)
	}
	if err != nil {
		return nil, fmt.Errorf("pulls: recover merge: %w", err)
	}
	return got, nil
}
