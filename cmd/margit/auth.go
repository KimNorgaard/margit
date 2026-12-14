package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const tokenPrefix = "mgt_"

// decodeToken reads a margit token's claims without checking its MAC, only
// to show them and to decide on a refresh (Spec 9).
func decodeToken(tok string) (*margitv1.AccessToken, error) {
	if !strings.HasPrefix(tok, tokenPrefix) || strings.ContainsAny(tok, "\r\n") {
		return nil, errors.New("not a margit token")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(tok[len(tokenPrefix):])
	if err != nil {
		return nil, fmt.Errorf("not a margit token: %w", err)
	}
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		return nil, fmt.Errorf("not a margit token: %w", err)
	}
	var t margitv1.AccessToken
	if err := proto.Unmarshal(signed.GetToken(), &t); err != nil {
		return nil, fmt.Errorf("not a margit token: %w", err)
	}
	if t.GetSubject() == "" {
		return nil, errors.New("not a margit token: no subject")
	}
	if err := t.GetExpiresAt().CheckValid(); err != nil {
		return nil, fmt.Errorf("not a margit token: expiry: %w", err)
	}
	return &t, nil
}

func authCmd(g *globals) *cobra.Command {
	cmd := group("auth", "Log in to a host and show or remove its token")
	cmd.AddCommand(authLoginCmd(g), authStatusCmd(g), authLogoutCmd(g), authSetupGitCmd(g), authGitCredentialCmd(g))
	return cmd
}

// status is what auth status shows.
type status struct {
	Host    string    `json:"host"`
	Source  string    `json:"source"`
	Subject string    `json:"subject"`
	Scopes  []string  `json:"scopes"`
	Expires time.Time `json:"expires"`
}

func authStatusCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the host's token: its source, subject, scopes and expiry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.target(cmd.Context())
			if err != nil {
				return err
			}
			if c.token == "" {
				return fmt.Errorf("not logged in to %s: run margit auth login", c.host)
			}
			t, err := decodeToken(c.token)
			if err != nil {
				return fmt.Errorf("the token for %s from %s: %w", c.host, c.source, err)
			}
			s := status{c.host, c.source, t.GetSubject(), t.GetScopes(), t.GetExpiresAt().AsTime().UTC()}
			if g.json {
				err = writeJSON(g.stdout, s)
			} else {
				err = writeFields(g.stdout,
					"host", s.Host,
					"source", s.Source,
					"subject", s.Subject,
					"scopes", strings.Join(s.Scopes, " "),
					"expires", s.Expires.Format(time.RFC3339),
				)
			}
			if err != nil {
				return err
			}
			if !time.Now().Before(s.Expires) {
				return fmt.Errorf("the token for %s has expired: run margit auth login", c.host)
			}
			return nil
		},
	}
}

func authLogoutCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Delete the host's tokens from the store that holds them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := g.store()
			if err != nil {
				return err
			}
			var host string
			err = s.update(cmd.Context(), func(h *hostsFile) error {
				if host, err = g.chosenHost(h); err != nil {
					return err
				}
				e := h.Hosts[host]
				if e == nil {
					return fmt.Errorf("not logged in to %s", host)
				}
				// A failed erase keeps the entry, so another logout can retry.
				if e.CredentialStore != "" {
					if err := dockerHelper(e.CredentialStore).erase(cmd.Context(), host); err != nil {
						return err
					}
				}
				delete(h.Hosts, host)
				return nil
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(g.stderr, "logged out of %s\n", sanitize(host))
			return err
		},
	}
}
