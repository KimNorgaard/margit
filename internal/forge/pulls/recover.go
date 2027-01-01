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

// Limits of the steps of RecoverMerge. Each step has its own, because a merge that
// always loses its cancellation to a slow lookup would stay pending forever.
const (
	// databaseTimeout bounds each transaction, with the wait for a connection.
	databaseTimeout = 30 * time.Second

	// lookupTimeout leaves storage its 30 seconds for the manifest and 30 for the
	// index (docs/spec/13-storage-api.md, section 4.7.1), and time for the rest.
	lookupTimeout = 90 * time.Second

	// cancelTimeout leaves an attempt in storage its three limits of 60 seconds
	// (docs/spec/05-wal.md, section 4), and time for a lost race and the rest.
	cancelTimeout = 4 * time.Minute
)

// errNoReceipt means that storage gave no receipt, and wraps the client's error.
var errNoReceipt = errors.New("pulls: recover merge")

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
// Each step has its own time limit, so the call ends without a deadline on ctx. A
// deadline shorter than their sum can keep a slow cancellation from ever finishing.
func RecoverMerge(ctx context.Context, db *sql.DB, storage *client.Client, credential string, op MergeOperation) error {
	var expired bool
	readCtx, cancelRead := context.WithTimeout(ctx, databaseTimeout)
	defer cancelRead()
	err := collabdb.Read(readCtx, db, func(tx *sql.Tx) error {
		if err := collabdb.CheckRepositoryTx(readCtx, tx, op.Binding.RepositoryId); err != nil {
			return err
		}
		var err error
		op, err = scanMerge(tx.QueryRowContext(readCtx, selectOperation, op.Binding.RepositoryId, op.Binding.OperationId))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// The database set the deadline, so its clock also decides when it has passed.
		var now time.Time
		if err := tx.QueryRowContext(readCtx, `SELECT now()`).Scan(&now); err != nil {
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
	settleCtx, cancelSettle := context.WithTimeout(ctx, databaseTimeout)
	defer cancelSettle()
	return SettleMerge(settleCtx, db, *got)
}

// receipt gets the receipt of op, and cancels the merge if there is none and the
// deadline had expired before the call. The client compares the whole binding.
func (op MergeOperation) receipt(ctx context.Context, storage *client.Client, credential string, expired bool) (*storageapiv1.MergeReceipt, error) {
	lookupCtx, cancelLookup := context.WithTimeout(ctx, lookupTimeout)
	defer cancelLookup()
	got, err := storage.GetMergeReceipt(lookupCtx, op.Org, op.Repo, credential, op.Binding)
	if e, ok := errors.AsType[*client.Error](err); ok && e.Code == client.CodeReceiptNotFound && expired {
		cancelCtx, stop := context.WithTimeout(ctx, cancelTimeout)
		defer stop()
		got, err = storage.CancelMerge(cancelCtx, op.Org, op.Repo, credential, op.Binding)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoReceipt, err)
	}
	return got, nil
}
