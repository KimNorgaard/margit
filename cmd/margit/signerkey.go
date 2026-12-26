package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/KimNorgaard/margit/pkg/api/signerproof"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// maxPublicKey is more than any .pub file of a supported key takes.
const maxPublicKey = 16 << 10

func signerKeyCmd(g *globals) *cobra.Command {
	cmd := group("signer-key", "Manage the SSH keys you sign commits and tags with")
	cmd.AddCommand(signerKeyListCmd(g), signerKeyAddCmd(g), signerKeyRemoveCmd(g))
	return cmd
}

func signerKeyListCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List your signer keys, removed ones included",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			l, err := c.ListSignerKeys(cmd.Context())
			if err != nil {
				return err
			}
			if g.json {
				return writeJSON(g.stdout, l)
			}
			rows := make([][]string, 0, len(l.SignerKeys))
			for _, k := range l.SignerKeys {
				removed := ""
				if k.RemovedAt != nil {
					removed = k.RemovedAt.UTC().Format(time.RFC3339)
				}
				rows = append(rows, []string{k.Fingerprint, k.Algorithm, k.AddedAt.UTC().Format(time.RFC3339), removed, k.Title})
			}
			return writeTable(g.stdout, []string{"FINGERPRINT", "ALGORITHM", "ADDED", "REMOVED", "TITLE"}, rows)
		},
	}
}

func signerKeyAddCmd(g *globals) *cobra.Command {
	var title string
	cmd := &cobra.Command{
		Use:   "add <key file>",
		Short: "Add an SSH key, which ssh-keygen uses once to prove that you hold it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pub, err := readPublicKey(args[0])
			if err != nil {
				return err
			}
			if !cmd.Flags().Changed("title") {
				if f := strings.SplitN(pub, " ", 3); len(f) == 3 {
					title = f[2]
				}
			}
			cr, err := g.target(cmd.Context())
			if err != nil {
				return err
			}
			c := client.New(cr.host, staticToken(cr.token), newHTTPClient(headerTimeout))
			me, err := c.Caller(cmd.Context())
			if err != nil {
				return err
			}
			if me.AccountId == nil {
				return errors.New("you have no account on this server, so you can't add a signer key")
			}
			if _, err := fmt.Fprintln(g.stderr, "Everyone who is signed in and can read a commit or tag signed with this key will see that you signed it."); err != nil {
				return err
			}
			proof, err := g.proveKey(cmd.Context(), args[0], cr.host, *me.AccountId)
			if err != nil {
				return err
			}
			k, err := c.AddSignerKey(cmd.Context(), storageapiv1.AddSignerKeyRequest{PublicKey: pub, Title: title, Proof: proof})
			if err != nil {
				return err
			}
			return g.writeSignerKey(k)
		},
	}
	cmd.Flags().StringVar(&title, "title", "", "what you call the key (default the comment in the .pub file)")
	return cmd
}

func signerKeyRemoveCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "remove <fingerprint>",
		Short: "Remove a signer key, after which its commits and tags no longer show who signed them",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client(cmd.Context())
			if err != nil {
				return err
			}
			k, err := c.RemoveSignerKey(cmd.Context(), args[0])
			if errors.Is(err, client.ErrName) {
				return usagef("%w", err)
			}
			if err != nil {
				return err
			}
			return g.writeSignerKey(k)
		},
	}
}

func (g *globals) writeSignerKey(k *storageapiv1.SignerKey) error {
	if g.json {
		return writeJSON(g.stdout, k)
	}
	fields := []string{"fingerprint", k.Fingerprint, "algorithm", k.Algorithm, "title", k.Title, "added", k.AddedAt.UTC().Format(time.RFC3339)}
	if k.RemovedAt != nil {
		fields = append(fields, "removed", k.RemovedAt.UTC().Format(time.RFC3339))
	}
	return writeFields(g.stdout, fields...)
}

// readPublicKey returns the line in the .pub file of the key at path, which can
// be either of its two files. It never opens the private key.
func readPublicKey(path string) (string, error) {
	path = strings.TrimSuffix(path, ".pub") + ".pub"
	fi, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("public key: %w", err)
	}
	if fi.Size() > maxPublicKey {
		return "", fmt.Errorf("public key: %s is too large", path)
	}
	b, err := os.ReadFile(path) // #nosec G304 -- The person running the command names their own key.
	if err != nil {
		return "", fmt.Errorf("public key: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// proveKey has ssh-keygen sign the proof for one server and account. ssh-keygen
// asks for a passphrase or a touch itself, on the terminal or on stderr.
func (g *globals) proveKey(ctx context.Context, path, server, accountID string) (string, error) {
	msg, err := signerproof.Message(server, accountID)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-Y", "sign", "-n", signerproof.Namespace, "-f", path) // #nosec G204 -- No shell runs here, and ssh-keygen takes the argument after -f as a file name.
	var out bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(msg), &out, g.stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ssh-keygen: %w", err)
	}
	return out.String(), nil
}
