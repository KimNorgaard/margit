package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// Storage can spend 60 seconds each on preparation, receipt lookup and
// commit, and can retry a lost race (ADR 0125). A test shortens this.
var approvalHeaderTimeout = 4 * time.Minute

func approveCmd(g *globals) *cobra.Command {
	var a savedApproval
	var retry, source, target, withdrawal string
	r := &a.Approval.Request
	cmd := &cobra.Command{
		Use:   "approve <org>/<repo> <pull-request-id> <version-id> | approve --retry <operation-id>",
		Short: "Approve a reviewed pull request version through storage",
		Long: `Approve the exact comparison you reviewed. Supply all eight request flags.
Copy the refs, tips and merge base from the reviewed diff headers.
If you lack the review marker, run margit status <org>/<repo> <source-oid> --json.
Use zero only if there was no withdrawal. If the sequence is unknown,
withdraw again through the Storage API or use browser approval.

Type the fresh code to confirm each send. The saved request has no token.
After an unknown outcome, use --retry with the same host and login.
A retry can record the approval if the first send never arrived.
A receipt says when the approval was recorded, even if it no longer counts.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			again := cmd.Flags().Changed("retry")
			for _, name := range []string{
				"repository-id", "marker", "source-ref-raw", "target-ref-raw",
				"source-oid", "target-oid", "merge-base", "latest-withdrawal-seq",
			} {
				if again && cmd.Flags().Changed(name) {
					return usagef("--retry takes no request flags")
				}
				if !again && !cmd.Flags().Changed(name) {
					return usagef("--%s is required", name)
				}
			}
			if again {
				if len(args) != 0 || !approvalID.MatchString(retry) {
					return usagef("--retry takes only the operation ULID")
				}
			} else if err := a.setComparison(args, source, target, withdrawal); err != nil {
				return err
			}
			return g.approve(cmd.Context(), a, retry)
		},
	}
	f := cmd.Flags()
	f.StringVar(&retry, "retry", "", "resend a saved approval by operation ULID")
	f.StringVar(&r.RepositoryId, "repository-id", "", "repository ID of the reviewed pull request")
	f.StringVar(&r.Marker, "marker", "", "review marker")
	f.StringVar(&source, "source-ref-raw", "", "Margit-Source-Ref-Raw (standard base64)")
	f.StringVar(&target, "target-ref-raw", "", "Margit-Target-Ref-Raw (standard base64)")
	f.StringVar(&r.SourceOid, "source-oid", "", "Margit-Source-Oid")
	f.StringVar(&r.TargetOid, "target-oid", "", "Margit-Target-Oid")
	f.StringVar(&r.MergeBase, "merge-base", "", "Margit-Merge-Base")
	f.StringVar(&withdrawal, "latest-withdrawal-seq", "", "latest withdrawal sequence, or 0 for none")
	return cmd
}

func (a *savedApproval) setComparison(args []string, source, target, withdrawal string) error {
	if len(args) != 3 {
		return usagef("approve takes <org>/<repo> <pull-request-id> <version-id>")
	}
	org, repo, err := splitRepo(args[0])
	if err != nil {
		return err
	}
	seq, err := strconv.ParseUint(withdrawal, 10, 64)
	if err != nil {
		return usagef("invalid withdrawal sequence")
	}
	a.Org, a.Repo = org, repo
	a.Approval.PullRequestID, a.Approval.VersionID = args[1], args[2]
	r := &a.Approval.Request
	r.LatestWithdrawalSeq = &seq
	r.OperationId = newApprovalID()
	// Strict still allows line breaks, which the diff headers never contain.
	r.SourceRefRaw, err = base64.StdEncoding.Strict().DecodeString(source)
	if err != nil || strings.ContainsAny(source, "\r\n") {
		return usagef("--source-ref-raw must be standard base64")
	}
	r.TargetRefRaw, err = base64.StdEncoding.Strict().DecodeString(target)
	if err != nil || strings.ContainsAny(target, "\r\n") {
		return usagef("--target-ref-raw must be standard base64")
	}
	return nil
}

// The CLI can't import internal/ulid. A ULID has 48 bits of Unix time in
// milliseconds and 80 random bits, in Crockford base32.
func newApprovalID() string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixMilli())<<16)
	_, _ = rand.Read(b[6:])
	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	var out [26]byte
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:])
}

func (g *globals) approve(ctx context.Context, a savedApproval, retry string) (err error) {
	var f *approvalFile
	var receipt *storageapiv1.ReviewReceipt
	defer func() {
		if f != nil {
			if closeErr := f.close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close approval file: %w", closeErr))
			}
		}
		// A receipt settles the earlier send even if output or cleanup fails.
		if retry == "" || receipt != nil || err == nil || errors.Is(err, client.ErrOutcomeUnknown) {
			return
		}
		if f == nil {
			err = fmt.Errorf("cannot determine the earlier outcome: %w", err)
		} else {
			err = fmt.Errorf("the earlier outcome is unknown, retry failed: %w", err)
		}
	}()
	s, err := g.store()
	if err != nil {
		return err
	}
	if retry != "" {
		a, f, err = s.loadApproval(retry)
		if err != nil {
			return err
		}
		if a.Origin == "" || a.Subject == "" || a.Approval.ReviewerAccountID == "" {
			return errors.New("saved approval lacks the host or login")
		}
	}
	cr, err := g.approvalLogin(ctx, &a, retry != "")
	if err != nil {
		return err
	}
	if err := g.confirm(ctx, a.question()); err != nil {
		return err
	}
	if retry == "" {
		f, err = s.saveApproval(a)
		if err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(g.stderr, "To retry, run margit approve --retry %s --host %s\n", a.Approval.Request.OperationId, shellQuote(cr.host)); err != nil {
		return fmt.Errorf("cannot show the retry command: %w", err)
	}
	if retry == "" {
		err = f.check() // saveApproval already synced the file and directories.
	} else {
		err = f.sync()
	}
	if err != nil {
		return err
	}
	c := client.New(cr.host, staticToken(cr.token), newHTTPClient(approvalHeaderTimeout))
	receipt, err = c.ApproveVersion(ctx, a.Org, a.Repo, a.Approval)
	if err != nil {
		return approvalFailure(f, retry != "", err)
	}
	if g.json {
		err = writeJSON(g.stdout, receipt)
	} else {
		err = writeFields(g.stdout, "seq", strconv.FormatUint(receipt.Seq, 10))
	}
	if err != nil {
		return fmt.Errorf("approval recorded at seq %d, writing receipt: %w", receipt.Seq, err)
	}
	if err := f.remove(); err != nil {
		return fmt.Errorf("approval recorded, cleaning up the saved request: %w", err)
	}
	return nil
}

// Spec 4 section 3.5.8 bounds the OIDC subject after the issuer key.
const maxApprovalSubject = len("oidc-") + 32 + 1 + 255

var approvalSubject = regexp.MustCompile(`(?s)^oidc-[0-9a-f]{32}:.`)

// A different token source on the second request could approve as somebody
// else before the client discovers the mismatch in the receipt.
func (g *globals) approvalLogin(ctx context.Context, a *savedApproval, retry bool) (cred, error) {
	cr, err := g.targetFor(ctx, a.Origin)
	if err != nil {
		return cred{}, approvalLoginError(err)
	}
	if cr.token == "" {
		return cred{}, fmt.Errorf("no storage login: %w", errLogin)
	}
	if err := client.CheckApproval(a.Org, a.Repo, cr.token, a.Approval); err != nil {
		if !retry && (errors.Is(err, client.ErrName) || errors.Is(err, client.ErrApprovalRequest)) {
			return cred{}, usagef("%w", err)
		}
		return cred{}, err
	}
	c := client.New(cr.host, staticToken(cr.token), newHTTPClient(headerTimeout))
	caller, err := c.VerifiedCaller(ctx)
	if err != nil {
		if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusUnauthorized {
			if cr.source == "MARGIT_TOKEN" {
				return cred{}, fmt.Errorf("storage rejected MARGIT_TOKEN, replace it or unset it and %w", errLogin)
			}
			return cred{}, fmt.Errorf("storage rejected the login: %w", errLogin)
		}
		return cred{}, errors.New("could not verify the storage login")
	}
	if caller.Kind != storageapiv1.Human || caller.AccountId == nil || len(caller.Subject) > maxApprovalSubject ||
		!approvalSubject.MatchString(caller.Subject) || strings.Contains(caller.Subject, cr.token) {
		return cred{}, errors.New("approval requires a verified human account")
	}
	if retry {
		if a.Subject != caller.Subject || a.Approval.ReviewerAccountID != *caller.AccountId {
			return cred{}, errors.New("the saved approval is for a different login")
		}
	} else {
		a.Origin, a.Subject, a.Approval.ReviewerAccountID = cr.host, caller.Subject, *caller.AccountId
	}
	return cr, nil
}

// Token exchanges and credential helpers can include secrets in errors.
func approvalLoginError(err error) error {
	if _, ok := errors.AsType[refreshWriteError](err); ok {
		return fmt.Errorf("could not save the storage login, check the credential store and %w", errLogin)
	}
	switch {
	case errors.Is(err, errLogin):
		return fmt.Errorf("could not renew the storage login: %w", errLogin)
	case errors.Is(err, errHostsMode), errors.Is(err, errDifferentHost):
		return err
	case errors.Is(err, errUsage):
		// A malformed host can include credentials.
		return usagef("check --host and MARGIT_HOST, and set MARGIT_HOST when using MARGIT_TOKEN")
	default:
		return errors.New("could not load or renew the storage login, check hosts.json and the credential store")
	}
}

func (a savedApproval) question() string {
	v := a.Approval
	r := v.Request
	return fmt.Sprintf(`Approve this comparison?
host: %s
repository: %s/%s
repository ID: %s
account: %s
subject: %s
pull request: %s
version: %s
marker: %s
source ref: %s
source tip: %s
target ref: %s
target tip: %s
merge base: %s
latest withdrawal seq: %d`, strconv.QuoteToASCII(a.Origin), a.Org, a.Repo, r.RepositoryId, v.ReviewerAccountID,
		strconv.QuoteToASCII(a.Subject), v.PullRequestID, v.VersionID, r.Marker,
		strconv.QuoteToASCII(string(r.SourceRefRaw)), r.SourceOid, strconv.QuoteToASCII(string(r.TargetRefRaw)), r.TargetOid, r.MergeBase, *r.LatestWithdrawalSeq)
}

func approvalFailure(f *approvalFile, retry bool, err error) error {
	if errors.Is(err, client.ErrOutcomeUnknown) {
		return err
	}
	if e, ok := errors.AsType[*client.Error](err); ok && e.StatusCode == http.StatusConflict && e.Code != "" {
		if !retry {
			if cleanupErr := f.remove(); cleanupErr != nil {
				return fmt.Errorf("approval refused (%s), cleaning up the saved request: %w", e.Code, cleanupErr)
			}
		}
		return fmt.Errorf("approval refused (%s)", e.Code)
	}
	return err
}
