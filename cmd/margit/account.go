package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const subjectUsage = "the exact subject of the person's access tokens, oidc-<issuer key>:<sub>"

// accountHeaderTimeout is the response header timeout of an account change.
// Storage waits up to 30 seconds for a slot and then works for up to 30 seconds,
// after it has authenticated the request. Giving up earlier would leave the
// outcome unknown. A test shortens it.
var accountHeaderTimeout = 2 * time.Minute

func adminAccountCmd(g *globals) *cobra.Command {
	cmd := group("account", "Suspend and reactivate the accounts of people")
	cmd.AddCommand(accountSuspendCmd(g), accountReactivateCmd(g))
	return cmd
}

func accountSuspendCmd(g *globals) *cobra.Command {
	var subject string
	cmd := &cobra.Command{
		Use:   "suspend --subject <subject>",
		Short: "Suspend a person's account and print the event ID of the suspension",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if subject == "" {
				return usagef("admin account suspend needs --subject")
			}
			return g.changeAccount(cmd.Context(), func(c *client.Client) (*storageapiv1.AccountStatus, error) {
				return c.SuspendAccount(cmd.Context(), subject)
			})
		},
	}
	cmd.Flags().StringVar(&subject, "subject", "", subjectUsage)
	return cmd
}

func accountReactivateCmd(g *globals) *cobra.Command {
	var subject, event string
	cmd := &cobra.Command{
		Use:   "reactivate --subject <subject> --event-id <event id>",
		Short: "Lift one suspension of a person's account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if subject == "" || event == "" {
				return usagef("admin account reactivate needs --subject and --event-id")
			}
			return g.changeAccount(cmd.Context(), func(c *client.Client) (*storageapiv1.AccountStatus, error) {
				return c.ReactivateAccount(cmd.Context(), subject, event)
			})
		},
	}
	cmd.Flags().StringVar(&subject, "subject", "", subjectUsage)
	cmd.Flags().StringVar(&event, "event-id", "", "the event ID of the suspension to lift")
	return cmd
}

// changeAccount runs change and prints the state of the account. It prints the
// confirmed state in a conflict too. The change may have taken effect before
// another administrator superseded it.
func (g *globals) changeAccount(ctx context.Context, change func(*client.Client) (*storageapiv1.AccountStatus, error)) error {
	cr, err := g.target(ctx)
	if err != nil {
		return err
	}
	s, err := change(client.New(cr.host, staticToken(cr.token), newHTTPClient(accountHeaderTimeout)))
	if errors.Is(err, client.ErrAccountRequest) {
		return usagef("%w", err)
	}

	// An unknown outcome can also be a *client.Error, which then confirms no
	// state.
	if errors.Is(err, client.ErrOutcomeUnknown) {
		return err
	}
	conflict, ok := errors.AsType[*client.Error](err)
	if ok {
		s = conflict.Account
	}
	if s == nil {
		return err
	}
	if writeErr := g.writeAccountStatus(s, conflict); writeErr != nil {
		state := fmt.Sprintf("account %s, suspended %t, event ID %s", s.AccountId, s.Suspended, cmp.Or(s.EventId, "none"))
		if err != nil {
			return fmt.Errorf("%w (%s): writing account state: %w", err, state, writeErr)
		}
		// A second suspension could undo another administrator's reactivation.
		return fmt.Errorf("request succeeded (%s), do not retry: writing account state: %w", state, writeErr)
	}
	return err
}

func (g *globals) writeAccountStatus(s *storageapiv1.AccountStatus, conflict *client.Error) error {
	if g.json {
		if conflict != nil {
			return writeJSON(g.stdout, storageapiv1.AccountConflict{
				Account: *s, Message: conflict.Message, RequestId: conflict.RequestID,
			})
		}
		return writeJSON(g.stdout, s)
	}
	fields := []string{
		"account", s.AccountId,
		"suspended", strconv.FormatBool(s.Suspended),
		"event id", cmp.Or(s.EventId, "none"),
	}
	if s.NotBefore != nil {
		fields = append(fields, "not before", s.NotBefore.UTC().Format(time.RFC3339))
	}
	return writeFields(g.stdout, fields...)
}
