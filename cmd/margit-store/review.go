package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/origin"
	"github.com/KimNorgaard/margit/internal/transport/reviewpage"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// checkReviewForgeURL returns what is wrong with -review-forge-url, or "". It writes the
// URL as a browser does. The flag turns on the approval page, see
// docs/adr/0091-browser-approval.md. checkOIDCFlags, checkPublicURL and
// accountServeConfig.check report what is wrong with the flags it needs.
func checkReviewForgeURL(fs *flag.FlagSet, c *config) string {
	const name = "review-forge-url"
	if c.reviewForgeURL == "" {
		return checkFileFlag(fs, name, c.reviewForgeURL)
	}
	switch {
	case c.oidc.issuer == "":
		return "-" + name + " needs -oidc-issuer"
	case c.accounts.pinFile == "":
		return "-" + name + " needs -account-pin-file"
	}
	forge, err := origin.Parse(c.reviewForgeURL)
	if err != nil {
		return "-" + name + " " + err.Error()
	}
	public, err := origin.Parse(c.oidc.publicURL)
	if err != nil {
		return "-public-url " + err.Error() + ", because -" + name + " is set"
	}

	// Cookies ignore ports, so the forge would get the confirmation cookie of a shared
	// host.
	if forge.SameHost(public) {
		return "the host of -" + name + " must differ from that of -public-url"
	}
	c.reviewForgeURL = forge.String()
	return ""
}

// checkBrowserMerge returns what is wrong with -browser-merge, or "". forgeClients is the
// value of -forge-clients-file. checkReviewForgeURL requires OIDC and accounts.
func checkBrowserMerge(c *config, forgeClients string) string {
	switch {
	case !c.browserMerge:
		return ""
	case c.reviewForgeURL == "":
		return "-browser-merge needs -review-forge-url"
	case forgeClients == "":
		return "-browser-merge needs -forge-clients-file"
	}
	return ""
}

// Browser merges require the same enforcing checker as Storage API merges.
// Check the configuration passed to both before reporting readiness (ADR 0092).
func checkMergeRules(c storageapi.Config) error {
	if _, ok := c.Refs.(policy.RefChecker); !ok || c.Admit == nil {
		return errors.New("-browser-merge needs admission and ref policy enforcement")
	}
	return nil
}

// useRepos gives the session routes and the approval page the repositories of a.
// forgeURL, the checked -review-forge-url, turns the page and its sign-in on, which need
// accounts. An empty one leaves them off.
func (f *authSetup) useRepos(a repoAccess, forgeURL string, revs *token.RevocationCache, w *wal.Writer) {
	f.repos = a
	if forgeURL == "" {
		return
	}
	f.reviewForgeURL = forgeURL
	f.approvals = &decide.BrowserAccess{
		Revoked: revs.Revoked, RevokedBefore: revs.SubjectBefore, Accepts: f.checker.Accepts,
		Names: a.names, Guard: a.guard, WAL: w, Authz: a.authz,
		Lifetime: token.ConfirmationLifetime, Now: time.Now,
	}
}

// addApprovals adds the sign-in for an approval to hc, if useRepos turned it on.
func (f authSetup) addApprovals(hc *oidc.HandlerConfig, aw *audit.Writer) {
	if f.approvals == nil {
		return
	}
	access, keys := *f.approvals, f.keys
	hc.SealApprovalLogin = func(ls *margitv1.LoginState) (string, error) { return token.SealApprovalLogin(f.key, ls) }
	hc.Approvals = &oidc.ApprovalConfig{
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenApprovalLogin(keys, s, time.Now()) },
		LatestWithdrawal: func(ctx context.Context, cl oidc.Claims, issued time.Time, a oidc.Approval) (uint64, error) {
			var seq uint64
			err := checkBrowserAccess(ctx, func(ctx context.Context) (err error) {
				seq, err = access.LatestWithdrawal(ctx, authn.Principal{Subject: cl.Subject, Groups: cl.Groups, Scopes: cl.Scopes}, issued, decide.BrowserVersion{
					Org: a.Org, Repo: a.Repo, RepositoryID: a.RepoID, PullRequestID: a.PullRequestID, VersionID: a.VersionID,
				})
				return err
			})
			if err != nil {
				return 0, err
			}
			return seq, nil
		},
		Issue: func(ctx context.Context, rc *margitv1.ReviewConfirmation) (string, string, error) {
			cookie, id, err := token.IssueConfirmation(ctx, aw, f.key, rc, time.Now())
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
			}
			return cookie, id, err
		},
	}
}

// merges reports whether a person can merge in the browser. Tickets, sign-ins and the page
// all depend on it, so a pod serves all of them or none.
func (f authSetup) merges() bool { return f.mergeClients != nil && f.approvals != nil }

// sealMergeTicket is storageapi.Config.SealMergeTicket with the pod's token key and clock.
func (f authSetup) sealMergeTicket(mt *margitv1.MergeTicket) (string, error) {
	s, err := token.SealMergeTicket(f.key, mt, time.Now())
	if errors.Is(err, token.ErrInvalid) {
		err = fmt.Errorf("%w: %w", storageapi.ErrInvalid, err)
	}
	return s, err
}

// addMerges adds the sign-in for a merge to hc, if browser merges are on.
func (f authSetup) addMerges(hc *oidc.HandlerConfig, aw *audit.Writer) {
	if !f.merges() {
		return
	}
	access, keys := *f.approvals, f.keys
	hc.SealMergeLogin = func(ls *margitv1.LoginState) (string, error) { return token.SealMergeLogin(f.key, ls, time.Now()) }
	hc.Merges = &oidc.MergeConfig{
		OpenLogin: func(s string) (*margitv1.LoginState, error) { return token.OpenMergeLogin(keys, s, time.Now()) },
		CheckAccess: func(ctx context.Context, cl oidc.Claims, issued time.Time, mt *margitv1.MergeTicket) error {
			return checkBrowserAccess(ctx, func(ctx context.Context) error {
				return access.CheckSignIn(ctx, authn.Principal{Subject: cl.Subject, Groups: cl.Groups, Scopes: cl.Scopes}, issued, decide.BrowserVersion{
					Org: mt.GetOrg(), Repo: mt.GetRepo(), RepositoryID: mt.GetRepoId(), PullRequestID: mt.GetPullRequestId(), VersionID: mt.GetVersionId(),
				})
			})
		},
		Covers: f.mergeClients.Covers,
		Issue: func(ctx context.Context, mt *margitv1.MergeTicket, subject string) (string, string, error) {
			cookie, id, err := token.IssueMergeConfirmation(ctx, aw, f.key, mt, subject, time.Now())
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
			}
			return cookie, id, err
		},
	}
}

// mergePage returns the part of reviewHandler for merges, or nil when browser merges are
// off. hc starts the sign-ins. The page applies the admission and the ref policy that c
// gives the Storage API's merges, and refuses every merge without either.
func (f authSetup) mergePage(hc oidc.HandlerConfig, c storageapi.Config) *reviewpage.MergeConfig {
	if !f.merges() {
		return nil
	}
	return &reviewpage.MergeConfig{
		Open: func(s string) (*margitv1.MergeTicket, error) { return token.OpenMergeTicket(f.keys, s, time.Now()) },
		Start: func(w http.ResponseWriter, r *http.Request, mt *margitv1.MergeTicket) error {
			return oidc.StartMerge(hc, w, r, mt)
		},
		OpenConfirmation: func(s string) (*margitv1.MergeConfirmation, error) {
			return token.OpenMergeConfirmation(f.keys, s, time.Now())
		},
		Covers: f.mergeClients.Covers,
		Merger: decide.Merger{Admit: c.Admit, Refs: c.Refs, CountApprovals: f.checker.CountApprovals},
	}
}

// checkBrowserAccess runs the access check of a callback for at most writeAccessTimeout,
// and refuses an answer that comes later. Its errors are those of approvalError.
func checkBrowserAccess(ctx context.Context, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, writeAccessTimeout)
	defer cancel()
	err := check(ctx)
	if err == nil {
		err = ctx.Err()
	}

	// A timer ends ctx, and it can run late.
	if deadline, _ := ctx.Deadline(); err == nil && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	return approvalError(err)
}

// approvalError marks a refusal by package decide as one by package oidc, which can't
// import it. Any other error stays as it is, because it decided nothing.
func approvalError(err error) error {
	switch {
	case errors.Is(err, decide.ErrNoAccess):
		return fmt.Errorf("%w: %w", oidc.ErrNoAccess, err)

	// decide.ErrAccountRefused wraps authn.ErrUnauthenticated, so it comes first.
	case errors.Is(err, decide.ErrAccountRefused), errors.Is(err, decide.ErrNoAccount):
		return fmt.Errorf("%w: %w", oidc.ErrRefused, err)
	case errors.Is(err, authn.ErrUnauthenticated):
		return fmt.Errorf("%w: %w", oidc.ErrInvalid, err)
	}
	return err
}

// reviewHandler returns the /-/review/ endpoints, or nil when they are off. They share
// the guard, the cache and the read slots of c with the Storage API.
func (f authSetup) reviewHandler(p *oidc.Provider, c storageapi.Config) http.Handler {
	if f.approvals == nil {
		return nil
	}
	hc := f.handlerConfig(p, c.Audit, c.Log)

	// checkReviewForgeURL has parsed it. The zero Origin of an error matches no request.
	self, _ := origin.Parse(f.publicURL)
	return reviewpage.NewHandler(reviewpage.Config{
		Start: func(w http.ResponseWriter, r *http.Request, v decide.BrowserVersion) error {
			return oidc.StartApproval(hc, w, r, oidc.Approval{
				Org: v.Org, Repo: v.Repo, RepoID: v.RepositoryID, PullRequestID: v.PullRequestID, VersionID: v.VersionID,
			})
		},
		Open: func(s string) (*margitv1.ReviewConfirmation, error) {
			return token.OpenConfirmation(f.keys, s, time.Now())
		},
		Access:    *f.approvals,
		Decider:   decide.Decider{Guard: c.Guard, WAL: c.WAL, Cache: c.Cache, Git: c.Git, Seconds: c.DecisionSeconds, Tracing: c.Tracing},
		ReadSlots: c.ReadSlots,
		ReadQueue: c.ReadQueue,
		Origin:    self.String(),
		ForgeURL:  f.reviewForgeURL,
		Log:       c.Log,
		Merge:     f.mergePage(hc, c),
	})
}

// withReview sends /-/review/ to review, when the approval page is on, and the rest to
// next. No organization name starts with "-", so /-/review/ shadows no repository.
func withReview(next, review http.Handler) http.Handler {
	if review == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/-/review/") {
			review.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
