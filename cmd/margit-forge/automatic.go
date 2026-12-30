package main

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// automaticEvery is the wait after each round. It starts when the round ends, so slow
	// rounds never overlap.
	automaticEvery = 30 * time.Second

	// automaticPageSize is the most versions that storage takes in one question
	// (docs/performance.md#round-results).
	automaticPageSize = 100
)

var errAutomaticPanicked = errors.New("the round panicked")

// startAutomaticVersions polls for moved source branches until ctx ends or stop is
// called. stop returns once the poll no longer uses the database. Without
// -automatic-versions it does nothing, and store can be nil.
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func (c pullConfig) startAutomaticVersions(ctx context.Context, store *profileStore, storage *client.Client, forgeCredential string, log *slog.Logger) (stop func()) {
	if !c.automaticVersions {
		return func() {}
	}
	clientID, _, _ := strings.Cut(forgeCredential, ":")
	poll := pulls.SourcePoll{
		ForgeClientID: clientID,
		Moved:         pulls.AskMoved(storage, forgeCredential),
		Register:      pulls.RegisterAutomatic(storage, forgeCredential),
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		pollRounds(ctx, log, func(ctx context.Context) error { return poll.Round(ctx, store.db, automaticPageSize) })
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// askMoved returns what the web UI asks storage's record of branch moves with, or nil
// without -automatic-versions.
func (c pullConfig) askMoved(storage *client.Client, forgeCredential string) pulls.MovedFunc {
	if !c.automaticVersions {
		return nil
	}
	return pulls.AskMoved(storage, forgeCredential)
}

// pollRounds calls round at once, and again automaticEvery after each round, until ctx
// ends. The errors of round must be safe to log.
func pollRounds(ctx context.Context, log *slog.Logger, round func(context.Context) error) {
	for ctx.Err() == nil {
		if err := safeRound(ctx, log, round); err != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "poll for automatic versions", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(automaticEvery):
		}
	}
}

// safeRound turns a panic into an error, because one bad record must not crash every pod
// in turn. The log has the stack but not the panic value, which can hold anything.
func safeRound(ctx context.Context, log *slog.Logger, round func(context.Context) error) (err error) {
	defer func() {
		if recover() != nil {
			log.ErrorContext(ctx, "poll for automatic versions panicked", "stack", string(debug.Stack()))
			err = errAutomaticPanicked
		}
	}()
	return round(ctx)
}
