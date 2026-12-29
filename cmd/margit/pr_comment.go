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
			body, err := readPRText(path)
			if err != nil {
				return fmt.Errorf("read comment file: %w", err)
			}
			return g.prWrite(cmd.Context(), savedPRWrite{
				Command: prComment, Org: org, Repo: repo, PullRequestID: args[1],
				VersionID: args[2], ParentID: parent, Body: body,
			}, "")
		},
	}
	cmd.Flags().StringVar(&path, "body-file", "", "file containing the comment (UTF-8, up to 16 KiB including JSON encoding and other fields)")
	cmd.Flags().StringVar(&parent, "parent-id", "", "ID of the comment to reply to")
	return cmd
}

// Leave the encoded size check, including JSON escaping, to pkg/client.
func readPRText(path string) (string, error) {
	file, err := os.Open(path) // #nosec G304 -- The user selects the local file and reviews its exact contents before sending.
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(io.LimitReader(file, (16<<10)+1))
	return string(body), errors.Join(err, file.Close())
}

func prAssignmentCmd(g *globals, command string) *cobra.Command {
	short := "Assign a reviewer by exact handle"
	if command == prUnassign {
		short = "Remove a reviewer by exact handle"
	}
	return &cobra.Command{
		Use:   command + " <org>/<repo> <pull-request-id> <handle>",
		Short: short,
		Long: short + `.
Use -- before a handle that starts with a dash.
The result describes the original request. The assignment may have changed since.` + prWriteUsage,
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			org, repo, err := splitRepo(args[0])
			if err != nil {
				return err
			}
			if !approvalID.MatchString(args[1]) {
				return usagef("the pull request ID must be a ULID")
			}
			return g.prWrite(cmd.Context(), savedPRWrite{
				Command: command, Org: org, Repo: repo, PullRequestID: args[1], Handle: args[2],
			}, "")
		},
	}
}

func prRetryCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "retry <key>",
		Short: "Retry a saved pull request write",
		Long:  "Retry the saved request without changing its inputs, or repeat a saved refusal." + prWriteUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !approvalID.MatchString(args[0]) {
				return usagef("retry takes a saved request ULID")
			}
			return g.prWrite(cmd.Context(), savedPRWrite{}, args[0])
		},
	}
}

func (g *globals) prWrite(ctx context.Context, a savedPRWrite, key string) (err error) {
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
				err = errors.Join(err, fmt.Errorf("close saved request: %w", closeErr))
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
			return g.reportPRFailure(f, nil)
		}
	} else {
		a.State.Kind = prPending
		a.IdempotencyKey = newApprovalID()
	}

	forge, err := g.checkPRWrite(ctx, s, &a, retry)
	if err != nil {
		return err
	}
	if err := g.confirm(ctx, a.writeQuestion()); err != nil {
		return err
	}
	switch {
	case !retry:
		f, err = s.savePRWrite(a)
	case a.State.Kind == prStale:
		err = f.transition(prWriteState{Kind: prPending}, a.Intent)
	default:
		err = f.sync()
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(g.stderr, "To retry, run margit pr retry %s --host %s\n", a.IdempotencyKey, shellQuote(a.StorageOrigin)); err != nil {
		return fmt.Errorf("cannot show the retry command: %w", err)
	}
	if err := f.check(); err != nil {
		return err
	}
	checking = false
	return g.sendPRWrite(ctx, forge, f, retry)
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
		return cred{}, nil, errors.New("the saved request is for a different host")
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

func (g *globals) checkPRWrite(ctx context.Context, s *store, a *savedPRWrite, retry bool) (*client.Forge, error) {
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
		return nil, errors.New("this command requires a verified human account")
	}
	repo, err := storage.GetRepo(ctx, a.Org, a.Repo)
	if errors.Is(err, client.ErrName) {
		return nil, usagef("invalid organization or repository")
	}
	if err != nil || repo.Org != a.Org || repo.Name != a.Repo || !approvalID.MatchString(repo.Id) {
		return nil, errors.New("could not verify the storage repository")
	}
	if retry && (a.AccountID != *caller.AccountId || a.RepositoryID != repo.Id) {
		return nil, errors.New("the saved request is for a different account or repository")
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
		a.Intent = intent
	}
	if a.Command == prEdit {
		if err := g.prepareEdit(ctx, forge, a, retry); err != nil {
			return nil, err
		}
	}
	if _, err := a.requestBody(); err != nil {
		switch a.Command {
		case prOpen:
			return nil, usagef("check the title, description and distinct refs/heads/ branches, and keep the JSON request within 16 KiB")
		case prComment:
			return nil, usagef("comment must be nonempty UTF-8 without NUL and fit in a 16 KiB JSON request")
		case prAssign, prUnassign:
			return nil, usagef("a reviewer handle needs 1 to 64 characters from a-z, 0-9, _ and -")
		case prEdit:
			return nil, usagef("description must be UTF-8 without NUL and fit in a 16 KiB JSON request")
		default:
			return nil, errPRRecord
		}
	}
	return forge, nil
}

func (a savedPRWrite) writeQuestion() string {
	warning := ""
	if a.State.Kind == prStale {
		warning = "The earlier outcome is unknown. A new intent after a restore could duplicate this change.\n"
	}
	var question, fields string
	switch a.Command {
	case prOpen:
		question = "Open this pull request?"
		fields = fmt.Sprintf("title: %s\nsource ref: %s\ntarget ref: %s\ndescription: %s",
			strconv.QuoteToASCII(a.Title), strconv.QuoteToASCII(a.SourceRef), strconv.QuoteToASCII(a.TargetRef), strconv.QuoteToASCII(a.Description))
	case prClose, prRefresh, prMerge:
		question = "Close this pull request?"
		switch a.Command {
		case prMerge:
			question = "Merge this pull request and move the target branch to this version's source commit?"
		case prRefresh:
			question = "Refresh this pull request?"
		}
		fields = "version: " + a.VersionID
	case prEdit:
		question = "Edit this description?"
		fields = fmt.Sprintf("description revision: %d\nreplacement: %s", a.DescriptionRevision, strconv.QuoteToASCII(a.Description))
	case prAssign, prUnassign:
		question = "Assign this reviewer?"
		if a.Command == prUnassign {
			question = "Remove this reviewer?"
		}
		fields = "handle: " + strconv.QuoteToASCII(a.Handle)
	case prComment:
		question = "Post this comment?"
		parent := a.ParentID
		if parent == "" {
			parent = "(none)"
		}
		fields = fmt.Sprintf("version: %s\nparent: %s\nbody: %s", a.VersionID, parent, strconv.QuoteToASCII(a.Body))
	}
	if a.Command != prOpen {
		fields = "pull request: " + a.PullRequestID + "\n" + fields
	}
	return fmt.Sprintf(`%s%s
storage: %s
forge: %s
repository: %s/%s
repository ID: %s
account: %s
%s`, warning, question, strconv.QuoteToASCII(a.StorageOrigin), strconv.QuoteToASCII(a.ForgeOrigin),
		a.Org, a.Repo, a.RepositoryID, a.AccountID, fields)
}

func (g *globals) sendPRWrite(ctx context.Context, forge *client.Forge, f *prWriteFile, retry bool) error {
	a := f.saved
	var result any // A successful DELETE has no response body and prints null.
	var fields []string
	var pull *client.PullRequest
	var err error
	switch a.Command {
	case prOpen:
		pull, err = forge.OpenPullRequest(ctx, a.Org, a.Repo, a.openRequest())
	case prRefresh:
		pull, err = forge.RefreshPullRequest(ctx, a.Org, a.Repo, a.refreshRequest())
	case prMerge:
		pull, err = forge.MergePullRequest(ctx, a.Org, a.Repo, a.mergeRequest())
	case prClose:
		pull, err = forge.ClosePullRequest(ctx, a.Org, a.Repo, a.closeRequest())
	case prEdit:
		pull, err = forge.EditDescription(ctx, a.Org, a.Repo, a.editRequest())
	case prComment:
		var c *client.Comment
		c, err = forge.AddComment(ctx, a.Org, a.Repo, a.comment())
		if err == nil {
			result, fields = c, []string{prComment, c.ID}
		}
	case prAssign:
		var r *client.Assignment
		r, err = forge.AssignReviewer(ctx, a.Org, a.Repo, a.assignment())
		if err == nil {
			label := "already assigned"
			if r.Created {
				label = "assigned"
			}
			result, fields = r, []string{label, strconv.QuoteToASCII(r.Handle)}
		}
	case prUnassign:
		err = forge.RemoveReviewer(ctx, a.Org, a.Repo, a.assignment())
		fields = []string{"unassigned", strconv.QuoteToASCII(a.Handle)}
	default:
		return errPRRecord
	}
	if err != nil {
		return g.prWriteFailure(f, retry, err)
	}
	if pull != nil {
		result = pull
		fields = []string{"pull request", pull.ID, "version", pull.Version.ID}
	}
	if g.json {
		err = writeJSON(g.stdout, result)
	} else {
		err = writeFields(g.stdout, fields...)
	}
	if err != nil {
		return fmt.Errorf("%s recorded, writing result: %w", a.Command, err)
	}
	if err := f.remove(); err != nil {
		return fmt.Errorf("%s recorded, cleaning up the saved request: %w", a.Command, err)
	}
	return nil
}

func (g *globals) prWriteFailure(f *prWriteFile, retry bool, err error) error {
	state := prWriteState{Kind: prStopped, Unknown: retry}
	switch {
	case errors.Is(err, client.ErrOutcomeUnknown):
		return g.reportPRFailure(f, err)
	case errors.Is(err, client.ErrWriteIntentStale):
		if retry && f.saved.Command != prEdit {
			state = prWriteState{Kind: prStale}
		} else {
			state.Reason = prStaleIntent
		}
	case errors.Is(err, client.ErrIdempotencyKeyReused):
		state.Reason = prKeyReused
	case errors.Is(err, client.ErrRegistrationRefused):
		state.Reason, state.Unknown = prRegistrationRefused, false
	case errors.Is(err, client.ErrRefreshSuperseded):
		state.Reason, state.Unknown = prRefreshSuperseded, false
	case errors.Is(err, client.ErrMergeCanceled):
		state.Reason, state.Unknown = prMergeCanceled, false
	case errors.Is(err, client.ErrOtherMergePending):
		state.Reason = prOtherMergePending
	case errors.Is(err, client.ErrRegistrationUnconfirmed):
		state.Reason = prRegistrationUnconfirmed
	case errors.Is(err, client.ErrVersionUnregistered):
		state.Reason = prVersionUnregistered
	case errors.Is(err, client.ErrMergeTooLarge):
		state.Reason = prMergeTooLarge
	case errors.Is(err, client.ErrPullClosed):
		state.Reason = prPullClosed
	case errors.Is(err, client.ErrPullMerged):
		state.Reason = prPullMerged
	case errors.Is(err, client.ErrVersionChanged):
		state.Reason = prVersionChanged
	case errors.Is(err, client.ErrDescriptionChanged):
		state.Reason = prDescriptionChanged
	case errors.Is(err, client.ErrNotOpener):
		state.Reason = prNotOpener
	case errors.Is(err, client.ErrReviewerUnavailable):
		state.Reason = prReviewerUnavailable
	default:
		return g.reportPRFailure(f, nil)
	}
	if err := f.transition(state, f.saved.Intent); err != nil {
		if retry {
			return fmt.Errorf("the earlier outcome is unknown, cannot save the retry result: %w", err)
		}
		return fmt.Errorf("cannot save the request result: %w", err)
	}
	return g.reportPRFailure(f, nil)
}

// Retire a stopped request only after reporting the refusal under the lock
// and only if it leaves no earlier attempt unresolved (Spec 14 section 5.1.1).
func (g *globals) reportPRFailure(f *prWriteFile, failure error) error {
	var message string
	a := f.saved
	state := a.State
	switch state.Kind {
	case prPending:
		message = a.Command + " outcome is unknown, use the retry command above"
		if errors.Is(failure, client.ErrOriginalLoginRequired) {
			message = "registration needs the original login and the outcome is unknown, use that login with the retry command above"
		}
		if errors.Is(failure, client.ErrMergePending) {
			message = "a merge is pending and the outcome is unknown, use the retry command above after it finishes"
		}
	case prStale:
		message = "stale intent, the earlier outcome is unknown. Use the retry command above to confirm a new intent"
	case prStopped:
		reason := map[string]string{
			prKeyReused:           "idempotency key already used",
			prStaleIntent:         "stale intent, start a new request",
			prPullClosed:          "pull request was closed",
			prPullMerged:          "pull request was merged",
			prReviewerUnavailable: "reviewer unavailable",
			prVersionChanged:      "the version has changed",
			prDescriptionChanged:  "the description has changed",
			prNotOpener:           "only the opener can edit the description",
			prRegistrationRefused: "registration refused by storage, use a new request to try again",
			prRefreshSuperseded:   "refresh superseded by a close, merge or another refresh before publication",

			prMergeCanceled:           "merge canceled",
			prOtherMergePending:       "another merge is pending",
			prRegistrationUnconfirmed: "version registration not confirmed by storage",
			prVersionUnregistered:     "version is unregistered",
			prMergeTooLarge:           "merge is too large for storage",
		}
		if a.Command == prEdit {
			reason[prStaleIntent] = "stale intent, start a new edit after reading the current description"
		}
		message = a.Command + " refused: " + reason[state.Reason]
		if state.Reason == prRegistrationRefused || state.Reason == prRefreshSuperseded || state.Reason == prMergeCanceled {
			message += ". This cannot rule out changes lost in a restore"
		}
		if state.Unknown {
			message += ", the earlier outcome is unknown and starting over may duplicate the change"
		}
		if a.Command == prMerge && state.Reason != prStaleIntent {
			message += ". Another merge requires fresh confirmation and a new key"
		}
	}
	if _, err := fmt.Fprintln(g.stderr, "margit:", message); err != nil {
		return fmt.Errorf("%s, writing result: %w", message, err)
	}
	if state.Kind == prStopped && !state.Unknown {
		if err := f.remove(); err != nil {
			return fmt.Errorf("%s refused, cleaning up the saved request: %w", a.Command, err)
		}
	}
	return errReported
}
