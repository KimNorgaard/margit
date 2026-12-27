package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// readReviewerSecret returns the text of the secret that storage's active
// accounts route accepts. It must differ from the forge's other keys, so that
// a leak of one opens nothing else.
func readReviewerSecret(file string, c authConfig) (string, error) {
	secret, err := readKey(file)
	if err != nil {
		return "", fmt.Errorf("reviewer secret: %w", err)
	}
	for _, other := range []string{c.sessionSecretFile, c.loginKeyFile, c.csrfKeyFile} {
		key, err := readKey(other)
		if err != nil {
			return "", err
		}
		if key == secret {
			return "", errors.New("the reviewer secret must differ from the session secret, the login key and the csrf key")
		}
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

// showPulls turns on the web UI's pull request pages, which read from db. They
// get no account ID and no subject.
func showPulls(auth *webui.Auth, db *sql.DB) {
	auth.ListPulls = func(ctx context.Context, c *client.Client, org, repo, cursor string) ([]webui.PullRequest, string, error) {
		prs, next, err := pulls.ReadList(ctx, db, c, pulls.PageRequest{Org: org, Repo: repo, Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		list := make([]webui.PullRequest, len(prs))
		for i, pr := range prs {
			list[i] = pullRequest(pr)
		}
		return list, next, nil
	}
	auth.ReadPull = func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (*webui.PullDetails, string, error) {
		got, err := pulls.ReadPull(ctx, db, c, pulls.PageRequest{Org: org, Repo: repo, ID: id, Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		v := got.PullRequest.Version
		pr := &webui.PullDetails{
			PullRequest: pullRequest(got.PullRequest),
			VersionID:   v.ID,
			SourceOID:   v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID,
			Outdated:            got.Outdated,
			Description:         got.PullRequest.Description,
			DescriptionRevision: got.PullRequest.DescriptionRevision,
			DescriptionEditedAt: got.PullRequest.DescriptionEditedAt.Time,
			OpenedBy:            func(accountID string) bool { return accountID == got.PullRequest.Opener.AccountID },
			Comments:            make([]webui.PullComment, len(got.Comments)),
		}
		for i, c := range got.Comments {
			pr.Comments[i] = webui.PullComment{ID: c.ID, ParentID: c.ParentID, Body: c.Body, CreatedAt: c.CreatedAt}
		}
		return pr, got.Next, nil
	}
	auth.ReadChanges = func(ctx context.Context, c *client.Client, r webui.DiffRequest) (*webui.Comparison, error) {
		return pulls.ReadChanges(ctx, db, c, pulls.DiffRequest(r))
	}
	auth.ReadFilePatch = func(ctx context.Context, c *client.Client, r webui.DiffRequest) ([]byte, error) {
		return pulls.ReadFilePatch(ctx, db, c, pulls.DiffRequest(r))
	}
	auth.ReadReview = func(ctx context.Context, c *client.Client, r webui.DiffRequest) (webui.Review, error) {
		got, err := pulls.ReadReview(ctx, db, c, pulls.DiffRequest(r))
		return webui.Review(got), err
	}
}

// allowForms turns on the web UI's forms to comment on, close and describe a pull request,
// to list oneself as a reviewer or withdraw, and to assign and remove the
// reviewers of a pull request on their page, which write to db. reviewerSecret is
// for client.Sessions.ActiveAccounts.
func allowForms(auth *webui.Auth, db *sql.DB, reviewerSecret string) {
	auth.AddComment = func(ctx context.Context, c *client.Client, p webui.CommentPost) error {
		return pulls.PostComment(ctx, db, c, pulls.CommentPost(p))
	}
	auth.ClosePull = func(ctx context.Context, c *client.Client, p webui.ClosePost) error {
		return pulls.PostClose(ctx, db, c, pulls.ClosePost(p))
	}
	auth.EditDescription = func(ctx context.Context, c *client.Client, p webui.DescriptionPost) (bool, error) {
		return pulls.PostDescription(ctx, db, c, pulls.DescriptionPost(p))
	}
	auth.ListReviewer = func(ctx context.Context, c *client.Client, p webui.ListingPost) error {
		return reviewers.PostListing(ctx, db, c, reviewers.ListingPost(p))
	}
	auth.WithdrawReviewer = func(ctx context.Context, c *client.Client, p webui.ListingPost) error {
		return reviewers.PostWithdrawal(ctx, db, c, reviewers.ListingPost(p))
	}
	auth.ReadReviewers = func(ctx context.Context, c *client.Client, q webui.ReviewerQuery) ([]string, string, error) {
		return reviewers.ReadSessionPage(ctx, db, c, reviewerSecret, reviewers.PageRequest(q))
	}
	auth.AssignReviewer = func(ctx context.Context, c *client.Client, p webui.AssignmentPost) error {
		return reviewers.PostAssignment(ctx, db, c, reviewerSecret, reviewers.AssignmentPost(p))
	}
	auth.RemoveReviewer = func(ctx context.Context, c *client.Client, p webui.AssignmentPost) error {
		return reviewers.PostRemoval(ctx, db, c, reviewers.AssignmentPost(p))
	}
}

func pullRequest(pr pulls.PullRequest) webui.PullRequest {
	return webui.PullRequest{
		ID: pr.ID, Title: pr.Title, Closed: pr.State != "open", CreatedAt: pr.CreatedAt,
		SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
	}
}

// withAPI sends the paths of the Forge API to reviewerAPI or pullAPI, and all
// others to ui. Each API handler answers the routes of the other with 404.
func withAPI(pullAPI, reviewerAPI, ui http.Handler) http.Handler {
	// The mux only looks up the pattern. Serving from it would redirect some paths
	// before a handler sets its headers, and a client could send its token along.
	reviewerPaths := http.NewServeMux()
	for _, path := range []string{"reviewers", "reviewers/", "pulls/{id}/reviewers", "pulls/{id}/reviewers/"} {
		reviewerPaths.Handle(pulls.PathPrefix+"repos/{org}/{repo}/"+path, reviewerAPI)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, pulls.PathPrefix) {
			ui.ServeHTTP(w, r)
			return
		}
		if _, pattern := reviewerPaths.Handler(r); pattern != "" {
			reviewerAPI.ServeHTTP(w, r)
			return
		}
		pullAPI.ServeHTTP(w, r)
	})
}
