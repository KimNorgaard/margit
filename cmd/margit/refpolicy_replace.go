package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// maxRefPolicyFile leaves room for indentation, because the rules have at most 60 KiB as
// compact JSON.
const maxRefPolicyFile = 512 << 10

// refPolicyReplace holds the flags of repo ref-policy replace.
type refPolicyReplace struct {
	// A slice keeps every occurrence. "--file --dry-run --file F" gives two paths, where a
	// string would keep only F and lose --dry-run.
	repoIDs, paths []string

	apply, dryRun, renew bool

	// modes counts the mode flags that were given, also with =false. Without it,
	// "--dry-run --apply --dry-run=false" would send the change.
	modes int
}

func refPolicyReplaceCmd(g *globals) *cobra.Command {
	var in refPolicyReplace
	cmd := &cobra.Command{
		Use:   "replace <org>/<repo> --repo-id ID --file F (--dry-run | --apply | --renew)",
		Short: "Preview or replace a repository's whole ref policy",
		Long: `Replace all rules with those in a file, which is the edited output of
"margit repo ref-policy view --json". A rule that the file leaves out is removed.

Give exactly one of --dry-run, --apply and --renew. --dry-run shows the current
and the proposed rules and sends nothing. --apply replaces the policy. --renew
stores the current rules under a new revision. Give --repo-id and --file once
each.

--repo-id is the id from "margit repo view --json". Get it when you choose the
repository and keep it with the file. If the repository with this name has
another ID, the command stops before it reads the policy.

Keep the revision from the policy output. If the policy has another revision and
other rules, the command sends nothing, shows both policies on stderr and fails.
View the policy again and redo the edit.

Keep ssh_signers_version too, also to remove the last SSH signer.

--apply sends nothing if the rules already match. Use --renew after a restore,
with a file that has the current rules and revision.

The command never sends the rules twice. After an unknown outcome, run it again
with the same file. It reads the policy first.

If storage reports a conflict, the command reads the policy again. It succeeds if
the rules match the file, which doesn't show who set them. --renew always fails
after a conflict. If someone else changed the policy, the command shows both
policies on stderr and fails.

--json writes the policy that storage holds, and only on success. It can't be
used with --dry-run.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, mode := range []string{"dry-run", "apply", "renew"} {
				if cmd.Flags().Changed(mode) {
					in.modes++
				}
			}
			return g.replaceRefPolicy(cmd.Context(), args[0], in)
		},
	}
	cmd.Flags().StringArrayVar(&in.repoIDs, "repo-id", nil, "the `ID` that the repository must have")
	cmd.Flags().StringArrayVar(&in.paths, "file", nil, "`file` containing the complete ref policy as JSON")
	cmd.Flags().BoolVar(&in.apply, "apply", false, "replace the ref policy")
	cmd.Flags().BoolVar(&in.dryRun, "dry-run", false, "show the current and the proposed rules and send nothing")
	cmd.Flags().BoolVar(&in.renew, "renew", false, "store the current rules under a new revision")
	return cmd
}

func (g *globals) replaceRefPolicy(ctx context.Context, repo string, in refPolicyReplace) error {
	org, name, err := splitRepo(repo)
	if err != nil {
		return err
	}
	if err := in.check(g.json); err != nil {
		return err
	}
	proposed, err := readRefPolicy(in.paths[0])
	if err != nil {
		return fmt.Errorf("read ref policy file: %w", err)
	}
	c, err := g.client(ctx)
	if err != nil {
		return err
	}

	current, err := in.read(ctx, c, org, name)
	if err != nil {
		return fmt.Errorf("%w, nothing was sent", err)
	}

	if err := in.refuse(current, proposed); err != nil {
		_ = writeRefPolicyChange(g.stderr, current, proposed)
		return err
	}
	if in.dryRun {
		return writeRefPolicyChange(g.stdout, current, proposed)
	}
	if !in.renew && sameRules(current, proposed) {
		_, _ = fmt.Fprintln(g.stderr, "The rules already match, so nothing was sent.")
		return g.writeRefPolicy(current)
	}

	stored, err := c.SetRefPolicy(ctx, org, name, *proposed)
	if errors.Is(err, client.ErrOutcomeUnknown) {
		return fmt.Errorf("%w, run the same command again with the same file", err)
	}
	if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusConflict {
		if e.Code == client.CodeManifestTooLarge {
			return fmt.Errorf("the repository has no room for the change (%s), make room before you run the command again: %w", e.Code, err)
		}
		now, readErr := in.read(ctx, c, org, name)
		if readErr != nil {
			return fmt.Errorf("storage refused the request: %w, and the outcome is unresolved because reading the ref policy again failed: %w", err, readErr)
		}
		return g.resolveConflict(in, current, now, proposed, err)
	}
	if err != nil {
		return err
	}
	if err := g.writeRefPolicy(stored); err != nil {
		return fmt.Errorf("the ref policy is stored with revision %s, but writing it failed: %w", *stored.Revision, err)
	}
	return nil
}

// check returns a usage error for flags that don't say exactly what to do. A string flag
// takes the next argument as its value, even if that is another flag.
func (in refPolicyReplace) check(asJSON bool) error {
	switch {
	case len(in.repoIDs) != 1 || len(in.paths) != 1 || in.repoIDs[0] == "" || in.paths[0] == "":
		return usagef("repo ref-policy replace needs --repo-id and --file, once each")
	case strings.HasPrefix(in.repoIDs[0], "-"):
		return usagef("--repo-id needs a repository ID, not %s", in.repoIDs[0])
	case strings.HasPrefix(in.paths[0], "-"):
		return usagef("--file needs a path, write ./%s for a file with that name", in.paths[0])
	case in.modes != 1 || !in.dryRun && !in.apply && !in.renew:
		return usagef("repo ref-policy replace needs exactly one of --dry-run, --apply and --renew")
	case in.dryRun && asJSON:
		return usagef("--dry-run can't be used with --json")
	}
	return nil
}

// read returns the ref policy if the repository has the ID of --repo-id. The revision can't
// identify the repository, because it is "" in every repository that never had a policy.
func (in refPolicyReplace) read(ctx context.Context, c *client.Client, org, name string) (*storageapiv1.RefPolicy, error) {
	r, err := c.GetRepo(ctx, org, name)
	if err != nil {
		return nil, err
	}
	if r.Id != in.repoIDs[0] {
		return nil, fmt.Errorf("%s/%s has repository ID %q and --repo-id is %q", org, name, r.Id, in.repoIDs[0])
	}
	return c.GetRefPolicy(ctx, org, name)
}

// resolveConflict reports the policy that storage holds after it refused proposed with
// conflict. before and now are the policies from before and after the request.
func (g *globals) resolveConflict(in refPolicyReplace, before, now, proposed *storageapiv1.RefPolicy, conflict error) error {
	// Equal rules don't show that a renewal happened, so --renew never succeeds here.
	if !in.renew && sameRules(now, proposed) {
		_, _ = fmt.Fprintln(g.stderr, "Storage refused this request, but the ref policy already has the rules in the file.")
		return g.writeRefPolicy(now)
	}
	if *now.Revision == *before.Revision && sameRules(now, before) {
		return fmt.Errorf("storage refused the request and the ref policy is unchanged, you can run the command again: %w", conflict)
	}
	_ = writeRefPolicyChange(g.stderr, now, proposed)
	return fmt.Errorf("storage refused the request, the ref policy now has revision %s and the file has %s: %w",
		revisionText(now), revisionText(proposed), conflict)
}

// refuse returns why the command must not send proposed, or nil.
func (in refPolicyReplace) refuse(current, proposed *storageapiv1.RefPolicy) error {
	same := sameRules(current, proposed)
	switch {
	case in.renew && !same:
		return errors.New("--renew needs a file with the current rules, nothing was sent")
	case same && !in.renew:
		return nil
	case *current.Revision != *proposed.Revision:
		// A renewal whose reply was lost ends here too, with equal rules.
		return fmt.Errorf("the ref policy has revision %s and the file has %s, nothing was sent",
			revisionText(current), revisionText(proposed))
	case current.SshSignersVersion != nil && proposed.SshSignersVersion == nil:
		return errors.New("the current ref policy has SSH signers, so the file needs ssh_signers_version, nothing was sent")
	case addsSSHSigner(current, proposed):
		return errors.New("this release can't add required SSH signers to a branch, nothing was sent")
	}
	return nil
}

// addsSSHSigner reports whether proposed has a signer on a branch where current lacks it.
// Storage refuses that in this release, also if another branch has the signer (ADR 0134).
func addsSSHSigner(current, proposed *storageapiv1.RefPolicy) bool {
	type pin struct {
		branch string
		signer storageapiv1.RequiredSSHSigner
	}
	had := map[pin]bool{}
	for _, r := range current.Rules {
		if r.RequiredSshSigners != nil {
			for _, s := range *r.RequiredSshSigners {
				had[pin{string(r.RefRaw), s}] = true
			}
		}
	}
	for _, r := range proposed.Rules {
		if r.RequiredSshSigners != nil {
			for _, s := range *r.RequiredSshSigners {
				if !had[pin{string(r.RefRaw), s}] {
					return true
				}
			}
		}
	}
	return false
}

// sameRules compares policies from GetRefPolicy and NormalizeRefPolicy, which have the
// same form.
func sameRules(a, b *storageapiv1.RefPolicy) bool { return reflect.DeepEqual(a.Rules, b.Rules) }

// readRefPolicy refuses anything in the file that the request would drop.
func readRefPolicy(path string) (*storageapiv1.RefPolicy, error) {
	f, err := os.Open(path) // #nosec G304 -- The person running the command names their own file.
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRefPolicyFile+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if len(b) > maxRefPolicyFile {
		return nil, fmt.Errorf("the file is over %d bytes", maxRefPolicyFile)
	}

	// A null would decode like a member that was left out. ErrUnsupported selects the
	// default decoding.
	refuseNull := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ any) error {
		if dec.PeekKind() == jsontext.KindNull {
			return errors.New("unexpected null")
		}
		return errors.ErrUnsupported
	})
	var p storageapiv1.RefPolicy
	if err := json.Unmarshal(b, &p, json.RejectUnknownMembers(true), json.WithUnmarshalers(refuseNull)); err != nil {
		return nil, err
	}
	return client.NormalizeRefPolicy(p)
}

// writeRefPolicyChange writes both policies in full as text. The table marks each
// requirement as kept, removed or added.
func writeRefPolicyChange(w io.Writer, current, proposed *storageapiv1.RefPolicy) error {
	if err := writeFields(w, "current revision", revisionText(current), "file revision", revisionText(proposed)); err != nil {
		return err
	}

	change := map[requirement]string{}
	for i := range current.Rules {
		for _, r := range requirements(&current.Rules[i]) {
			change[r] = "remove"
		}
	}
	for i := range proposed.Rules {
		for _, r := range requirements(&proposed.Rules[i]) {
			if change[r] == "" {
				change[r] = "add"
			} else {
				change[r] = "keep"
			}
		}
	}
	rows := make([][]string, 0, len(change))
	for r, c := range change {
		rows = append(rows, []string{c, r.branch, r.name, r.value})
	}
	slices.SortFunc(rows, func(a, b []string) int { return slices.Compare(a[1:], b[1:]) })
	return writeTable(w, []string{"CHANGE", "BRANCH", "REQUIREMENT", "VALUE"}, rows)
}
