package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const prWriteUsage = `

Select storage with --host, MARGIT_HOST or your only stored login.
Set MARGIT_FORGE_HOST and MARGIT_FORGE_TOKEN for the forge.
Check both HTTPS origins and type the fresh code to confirm each send.
If the outcome is unknown, use the printed retry command with the same
origins and account. A retry can be the first send to reach the forge.`

func prCommentCmd(g *globals) *cobra.Command {
	var path, parent string
	cmd := &cobra.Command{
		Use:   "comment <org>/<repo> <pull-request-id> <version-id> --body-file F [--parent-id ID]",
		Short: "Comment on a pull request version",
		Long:  "Comment on the version you reviewed. The file is read unchanged, including trailing newlines." + prWriteUsage,
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			if !approvalID.MatchString(args[1]) || !approvalID.MatchString(args[2]) ||
				cmd.Flags().Changed("parent-id") && !approvalID.MatchString(parent) {
				return usagef("pull request, version and parent IDs must be ULIDs")
			}
			if path == "" {
				return usagef("--body-file is required")
			}
			file, err := os.Open(path) // #nosec G304 -- The user selects the local file and reviews its exact contents before sending.
			if err != nil {
				return fmt.Errorf("open comment file: %w", err)
			}
			body, err := io.ReadAll(io.LimitReader(file, (16<<10)+1))
			if err := errors.Join(err, file.Close()); err != nil {
				return fmt.Errorf("read comment file: %w", err)
			}
			return g.prComment(cmd.Context(), savedPRWrite{
				Org: org, Repo: repo, State: prWriteState{Kind: prPending},
				Comment: client.CommentRequest{
					PullRequestID: args[1], VersionID: args[2], ParentID: parent,
					Body: string(body), IdempotencyKey: newApprovalID(),
				},
			}, "")
		},
	}
	cmd.Flags().StringVar(&path, "body-file", "", "file containing the comment (UTF-8, up to 16 KiB including JSON encoding and other fields)")
	cmd.Flags().StringVar(&parent, "parent-id", "", "ID of the comment to reply to")
	return cmd
}

func prRetryCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "retry <key>",
		Short: "Retry a saved pull request comment",
		Long:  "Retry the saved comment without changing its inputs, or repeat a saved refusal." + prWriteUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !approvalID.MatchString(args[0]) {
				return usagef("retry takes a saved request ULID")
			}
			return g.prComment(cmd.Context(), savedPRWrite{}, args[0])
		},
	}
}

func (g *globals) prComment(ctx context.Context, a savedPRWrite, key string) (err error) {
	var f *prWriteFile
	retry := key != ""
	checking := retry
	defer func() {
		if checking && err != nil {
			if f == nil {
				err = fmt.Errorf("cannot determine the earlier outcome: %w", err)
			} else {
				err = fmt.Errorf("the earlier outcome is unknown, retry failed: %w", err)
			}
		}
		if f != nil {
			if closeErr := f.close(); closeErr != nil {
				if errors.Is(err, errReported) {
					err = nil
				}
				err = errors.Join(err, fmt.Errorf("close saved comment: %w", closeErr))
			}
		}
	}()
	s, err := g.store()
	if err != nil {
		return err
	}
	if retry {
		a, f, err = s.loadPRWrite(key)
		if err != nil {
			return err
		}
		if a.State.Kind == prStopped {
			checking = a.State.Unknown
			if err := f.sync(); err != nil {
				return err
			}
			checking = false
			return g.reportCommentFailure(f)
		}
	}

	forge, err := g.checkComment(ctx, s, &a, retry)
	if err != nil {
		return err
	}
	if err := g.confirm(ctx, a.commentQuestion()); err != nil {
		return err
	}
	switch {
	case !retry:
		f, err = s.savePRWrite(a)
	case a.State.Kind == prStale:
		err = f.transition(prWriteState{Kind: prPending}, a.Comment.Intent)
	default:
		err = f.sync()
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(g.stderr, "To retry, run margit pr retry %s --host %s\n", a.Comment.IdempotencyKey, shellQuote(a.StorageOrigin)); err != nil {
		return fmt.Errorf("cannot show the retry command: %w", err)
	}
	if err := f.check(); err != nil {
		return err
	}
	checking = false
	return g.sendComment(ctx, forge, f, retry)
}

const prRequestTimeout = 3 * time.Minute

// Pin both destinations before targetFor can call a helper or refresh a login.
// targetFor rechecks storage in case the sole stored host changed meanwhile.
func (g *globals) prLogin(ctx context.Context, s *store, a *savedPRWrite, retry bool) (cred, *client.Forge, error) {
	hc := newHTTPClient(2 * time.Minute)
	hc.Timeout = prRequestTimeout
	if g.forgeTransport != nil {
		hc.Transport = g.forgeTransport
	}
	forge, origin, err := g.forgeFromEnv(hc)
	if err != nil {
		return cred{}, nil, err
	}
	var hosts *hostsFile
	if g.host == "" && g.getenv("MARGIT_HOST") == "" {
		hosts, err = s.load()
		if err != nil {
			return cred{}, nil, approvalLoginError(err)
		}
	}
	storage, err := g.chosenHost(hosts)
	if err != nil || !strings.HasPrefix(storage, "https://") || storage == origin {
		return cred{}, nil, usagef("select a storage host with --host or MARGIT_HOST and use different HTTPS origins for storage and the forge")
	}
	if retry && (a.StorageOrigin != storage || a.ForgeOrigin != origin) {
		return cred{}, nil, errors.New("the saved comment is for a different host")
	}
	a.StorageOrigin, a.ForgeOrigin = storage, origin
	loginCtx, cancel := context.WithTimeout(ctx, prRequestTimeout)
	defer cancel()
	cr, err := g.targetFor(loginCtx, storage)
	if errors.Is(err, errDifferentHost) {
		return cred{}, nil, errors.New("the storage host changed during login")
	}
	if err != nil {
		return cred{}, nil, approvalLoginError(err)
	}
	if cr.token == "" {
		return cred{}, nil, fmt.Errorf("no storage login: %w", errLogin)
	}
	return cr, forge, nil
}

func (g *globals) checkComment(ctx context.Context, s *store, a *savedPRWrite, retry bool) (*client.Forge, error) {
	cr, forge, err := g.prLogin(ctx, s, a, retry)
	if err != nil {
		return nil, err
	}
	hc := newHTTPClient(headerTimeout)
	hc.Timeout = prRequestTimeout
	storage := client.New(cr.host, staticToken(cr.token), hc)
	caller, err := storage.VerifiedCaller(ctx)
	if err != nil {
		return nil, errors.New("could not verify the storage login, check MARGIT_TOKEN or run margit auth login")
	}
	if caller.Kind != storageapiv1.Human || caller.AccountId == nil {
		return nil, errors.New("commenting requires a verified human account")
	}
	repo, err := storage.GetRepo(ctx, a.Org, a.Repo)
	if errors.Is(err, client.ErrName) {
		return nil, usagef("invalid organization or repository")
	}
	if err != nil || repo.Org != a.Org || repo.Name != a.Repo || !approvalID.MatchString(repo.Id) {
		return nil, errors.New("could not verify the storage repository")
	}
	if retry && (a.AccountID != *caller.AccountId || a.RepositoryID != repo.Id) {
		return nil, errors.New("the saved comment is for a different account or repository")
	}
	a.AccountID, a.RepositoryID = *caller.AccountId, repo.Id
	intent, err := forge.CheckedWriteIntent(ctx, a.Org, a.Repo, a.AccountID, a.RepositoryID)
	if errors.Is(err, client.ErrName) {
		return nil, usagef("invalid organization or repository")
	}
	if err != nil {
		if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusNotFound {
			return nil, errors.New("repository not found or checked writes may be disabled on this forge")
		}
		return nil, errors.New("could not verify write access, check that storage and forge logins and repositories match")
	}
	// A pending send may predate a restore. Only a stale refusal permits
	// reconfirming the same request under a new intent (ADR 0099).
	if !retry || a.State.Kind == prStale {
		a.Comment.Intent = intent
	}
	if _, err := client.CheckComment(a.Org, a.Repo, a.Comment); err != nil {
		return nil, usagef("comment must be nonempty UTF-8 without NUL and fit in a 16 KiB JSON request")
	}
	return forge, nil
}

func (a savedPRWrite) commentQuestion() string {
	warning := ""
	if a.State.Kind == prStale {
		warning = "The earlier outcome is unknown. A new intent after a restore could duplicate this comment.\n"
	}
	c := a.Comment
	parent := c.ParentID
	if parent == "" {
		parent = "(none)"
	}
	return fmt.Sprintf(`%sPost this comment?
storage: %s
forge: %s
repository: %s/%s
repository ID: %s
account: %s
pull request: %s
version: %s
parent: %s
body: %s`, warning, strconv.QuoteToASCII(a.StorageOrigin), strconv.QuoteToASCII(a.ForgeOrigin),
		a.Org, a.Repo, a.RepositoryID, a.AccountID, c.PullRequestID, c.VersionID, parent, strconv.QuoteToASCII(c.Body))
}

func (g *globals) sendComment(ctx context.Context, forge *client.Forge, f *prWriteFile, retry bool) error {
	a := f.saved
	result, err := forge.AddComment(ctx, a.Org, a.Repo, a.Comment)
	if err != nil {
		state := prWriteState{Kind: prStopped, Unknown: retry}
		switch {
		case errors.Is(err, client.ErrOutcomeUnknown):
			return g.reportCommentFailure(f)
		case errors.Is(err, client.ErrWriteIntentStale):
			if retry {
				state = prWriteState{Kind: prStale}
			} else {
				state.Reason = prStaleIntent
			}
		case errors.Is(err, client.ErrIdempotencyKeyReused):
			state.Reason = prKeyReused
		default:
			return g.reportCommentFailure(f)
		}
		if err := f.transition(state, a.Comment.Intent); err != nil {
			if retry {
				return fmt.Errorf("the earlier outcome is unknown, cannot save the retry result: %w", err)
			}
			return fmt.Errorf("cannot save the comment result: %w", err)
		}
		return g.reportCommentFailure(f)
	}

	if g.json {
		err = writeJSON(g.stdout, result)
	} else {
		err = writeFields(g.stdout, "comment", result.ID)
	}
	if err != nil {
		return fmt.Errorf("comment recorded, writing result: %w", err)
	}
	if err := f.remove(); err != nil {
		return fmt.Errorf("comment recorded, cleaning up the saved request: %w", err)
	}
	return nil
}

// Report the durable state under the lock. Only a first send's definitive
// refusal can be retired, and only after the person has seen it.
func (g *globals) reportCommentFailure(f *prWriteFile) error {
	state := f.saved.State
	message := "comment outcome is unknown, use the retry command above"
	switch state.Kind {
	case prStale:
		message = "stale intent, the earlier outcome is unknown. Use the retry command above to confirm a new intent"
	case prStopped:
		message = "comment refused: idempotency key already used"
		if state.Reason == prStaleIntent {
			message = "comment refused: stale intent, start a new comment"
		}
		if state.Unknown {
			message += ", the earlier outcome is unknown and starting over may duplicate the comment"
		}
	}
	if _, err := fmt.Fprintln(g.stderr, "margit:", message); err != nil {
		return fmt.Errorf("%s, writing result: %w", message, err)
	}
	if state.Kind == prStopped && !state.Unknown {
		if err := f.remove(); err != nil {
			return fmt.Errorf("comment refused, cleaning up the saved request: %w", err)
		}
	}
	return errReported
}
