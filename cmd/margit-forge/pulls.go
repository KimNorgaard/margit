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
			Outdated: got.Outdated,
			Comments: make([]webui.PullComment, len(got.Comments)),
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
}

// allowForms turns on the web UI's forms to comment on and close a pull request,
// which write to db.
func allowForms(auth *webui.Auth, db *sql.DB) {
	auth.AddComment = func(ctx context.Context, c *client.Client, p webui.CommentPost) error {
		return pulls.PostComment(ctx, db, c, pulls.CommentPost(p))
	}
	auth.ClosePull = func(ctx context.Context, c *client.Client, p webui.ClosePost) error {
		return pulls.PostClose(ctx, db, c, pulls.ClosePost(p))
	}
}

func pullRequest(pr pulls.PullRequest) webui.PullRequest {
	return webui.PullRequest{
		ID: pr.ID, Title: pr.Title, Closed: pr.State != "open", CreatedAt: pr.CreatedAt,
		SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
	}
}

// withAPI sends the paths of the Forge API to api and all others to ui. An
// outer ServeMux would redirect some paths before ui sets its headers.
func withAPI(api, ui http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, pulls.PathPrefix) {
			api.ServeHTTP(w, r)
			return
		}
		ui.ServeHTTP(w, r)
	})
}
