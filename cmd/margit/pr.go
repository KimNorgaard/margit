package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KimNorgaard/margit/pkg/client"
)

// reviewerSends is how often a command sends one confirmed change, the first send included.
const reviewerSends = 3

// maxAnswer bounds the bytes read as an answer. It is longer than any code, so an answer
// that is cut off never matches.
const maxAnswer = 64

// reviewerRetryDelay is the Retry-After of the forge's 429 and 503. A test shortens it.
var reviewerRetryDelay = 10 * time.Second

func prCmd(g *globals) *cobra.Command {
	reviewer := group("reviewer", "List yourself as a reviewer")
	reviewer.AddCommand(reviewerOptInCmd(g), reviewerOptOutCmd(g))
	cmd := group("pr", "Work with pull requests on the forge")
	cmd.AddCommand(prListCmd(g), prViewCmd(g), prOpenCmd(g), prCommentCmd(g), prEditCmd(g), prRetryCmd(g), reviewer,
		prVersionCmd(g, prClose), prVersionCmd(g, prRefresh), prVersionCmd(g, prMerge),
		prAssignmentCmd(g, prAssign), prAssignmentCmd(g, prUnassign))
	return cmd
}

const forgeUsage = `

It calls the forge in MARGIT_FORGE_HOST with the access token in MARGIT_FORGE_TOKEN.
It needs both, and never uses MARGIT_HOST, MARGIT_TOKEN, --host or a stored login.`

const reviewerUsage = forgeUsage + `

After the forge has answered, it shows a new code on stderr.
Type the code exactly as shown to confirm. Any other answer sends nothing.`

func reviewerOptInCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "opt-in <org>/<repo>",
		Short: "List yourself as a reviewer in a repository, or renew the listing",
		Long:  "List yourself as a reviewer in a repository, or renew the listing." + reviewerUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			const notice = `Everyone with write access to %[1]s can then find your handle and assign you as a reviewer of its pull requests.
The listing ends after 30 days unless you renew it, and you can withdraw it earlier.
Writers can still see your assignments after the listing ends or you withdraw it.
List yourself as a reviewer in %[1]s on %[2]s, or renew the listing?`
			var expires time.Time
			err := g.changeReviewer(cmd, args[0], notice, func(f *client.Forge, org, repo string, change client.ReviewerChange) (err error) {
				expires, err = f.AddReviewerSelf(cmd.Context(), org, repo, change)
				return err
			})
			if err != nil {
				return err
			}

			// The answer to a repeated request is that of the first one, so the text says
			// nothing about the listing now.
			if g.json {
				err = writeJSON(g.stdout, struct {
					ExpiresAt time.Time `json:"expires_at"`
				}{expires})
			} else {
				_, err = fmt.Fprintf(g.stdout, "The forge accepted your opt-in to %s, which ends at %s.\n", args[0], expires.UTC().Format(time.RFC3339))
			}
			return acceptedWrite(err)
		},
	}
}

func reviewerOptOutCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "opt-out <org>/<repo>",
		Short: "Withdraw your listing as a reviewer in a repository",
		Long:  "Withdraw your listing as a reviewer in a repository. With --json it prints nothing, because the forge's answer has no body." + reviewerUsage,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			const notice = `This keeps your assignments, and writers can still see them.
Withdraw your listing as a reviewer in %[1]s on %[2]s?`
			err := g.changeReviewer(cmd, args[0], notice, func(f *client.Forge, org, repo string, change client.ReviewerChange) error {
				return f.RemoveReviewerSelf(cmd.Context(), org, repo, change)
			})
			if err != nil || g.json {
				return err
			}
			_, err = fmt.Fprintf(g.stdout, "The forge accepted your withdrawal from %s.\n", args[0])
			return acceptedWrite(err)
		},
	}
}

func acceptedWrite(err error) error {
	if err != nil {
		return fmt.Errorf("the forge accepted the request, but writing the result failed: %w", err)
	}
	return nil
}

// changeReviewer gets a consent value, asks the person, and only then sends the change
// (docs/adr/0097-reviewer-consent-after-restore.md). notice takes the repository and the
// forge's host.
func (g *globals) changeReviewer(cmd *cobra.Command, name, notice string, send func(*client.Forge, string, string, client.ReviewerChange) error) error {
	org, repo, err := splitRepo(name)
	if err != nil {
		return err
	}
	f, host, err := g.forge(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	consent, err := f.ReviewerConsent(ctx, org, repo)
	if err != nil {
		return err
	}
	if err := g.confirm(ctx, fmt.Sprintf(notice, name, host)); err != nil {
		return err
	}
	change := client.ReviewerChange{Consent: consent, IdempotencyKey: rand.Text()}
	return g.sendChange(ctx, name, func() error { return send(f, org, repo, change) })
}

// forge returns a client for the forge and its host. They come only from the forge's own
// variables, so no token reaches the other host (docs/adr/0124-cli-forge-destination.md).
func (g *globals) forge(cmd *cobra.Command) (*client.Forge, string, error) {
	if cmd.Flags().Changed("host") {
		return nil, "", usagef("--host names storage, and %s calls the forge in MARGIT_FORGE_HOST", cmd.CommandPath())
	}
	return g.forgeFromEnv(g.forgeHTTPClient())
}

func (g *globals) forgeFromEnv(hc *http.Client) (*client.Forge, string, error) {
	v, token := g.getenv("MARGIT_FORGE_HOST"), g.getenv("MARGIT_FORGE_TOKEN")
	if v == "" || token == "" {
		return nil, "", usagef("this command needs both MARGIT_FORGE_HOST and MARGIT_FORGE_TOKEN")
	}

	// The error leaves out the value, which is the token if somebody mixed up the two.
	host, err := normalizeHost(v)
	if err != nil {
		return nil, "", usagef("MARGIT_FORGE_HOST must be host[:port] or https://host[:port]")
	}
	f, err := client.NewForge(host, token, hc)
	if err != nil {
		return nil, "", usagef("MARGIT_FORGE_HOST or MARGIT_FORGE_TOKEN: %w", err)
	}
	return f, host, nil
}

func (g *globals) forgeHTTPClient() *http.Client {
	hc := newHTTPClient(headerTimeout)
	hc.Timeout = headerTimeout // Also bounds the body.
	if g.forgeTransport != nil {
		hc.Transport = g.forgeTransport
	}
	return hc
}

// confirm asks question on stderr, and returns an error unless the person types back the
// code that it shows. The code is new each time, so input from before the question, such as
// a piped yes, can't confirm it.
func (g *globals) confirm(ctx context.Context, question string) error {
	code := rand.Text()[:6]
	if _, err := fmt.Fprintf(g.stderr, "%s\nType %s to confirm: ", question, code); err != nil {
		return fmt.Errorf("nothing was sent, because the question couldn't be shown: %w", err)
	}

	// main catches an interrupt, which therefore doesn't end a read from a terminal.
	answer := make(chan error, 1)
	go func() { answer <- readCode(g.stdin, code) }()
	select {
	case <-ctx.Done():
	case err := <-answer:
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("nothing was sent: %w", err)
	}
	return nil
}

// readCode returns an error unless the first line of r is code. The line can end at EOF.
func readCode(r io.Reader, code string) error {
	s, err := bufio.NewReader(io.LimitReader(r, maxAnswer)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("nothing was sent, because reading the answer failed: %w", err)
	}
	if strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r") != code {
		return errors.New("not confirmed, so nothing was sent")
	}
	return nil
}

// sendChange calls send, which sends the same request each time, until its outcome is known
// or another send wouldn't help.
func (g *globals) sendChange(ctx context.Context, name string, send func() error) error {
	for n := 1; ; n++ {
		err := send()
		if err == nil {
			return nil
		}
		if !errors.Is(err, client.ErrOutcomeUnknown) {
			stale := errors.Is(err, client.ErrConsentStale)
			if e, ok := errors.AsType[*client.Error](err); ok {
				err = e
			}

			// A refusal covers only its own send.
			if n > 1 {
				return fmt.Errorf("the forge refused the retry, and it is unknown whether an earlier send took effect, so you may be listed in %s or not. If you still want the change, run the command again: %w", name, err)
			}
			if stale {
				return fmt.Errorf("the forge refused the request, which changed nothing. If you still want the change, run the command again: %w", err)
			}
			return fmt.Errorf("the request changed nothing: %w", err)
		}
		if n < reviewerSends && canRepeat(err) && ctx.Err() == nil {
			_, _ = fmt.Fprintf(g.stderr, "The outcome is unknown. Sending the same request again in %v.\n", reviewerRetryDelay)
			select {
			case <-ctx.Done():
			case <-time.After(reviewerRetryDelay):
				continue
			}
		}
		return fmt.Errorf("you may be listed in %s or not: %w", name, err)
	}
}

// canRepeat reports whether the same request can get another answer than err. That covers a
// lost or malformed answer, a 429 and a 5xx, and leaves out answers such as a 401.
func canRepeat(err error) bool {
	e, ok := errors.AsType[*client.Error](err)
	return !ok || e.StatusCode < 300 || e.StatusCode >= 500 || e.StatusCode == http.StatusTooManyRequests
}
