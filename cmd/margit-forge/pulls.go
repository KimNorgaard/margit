package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

// forgeClientID is the form of a client ID that storage accepts (Spec 12 section 7).
var forgeClientID = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// pullConfig holds the flags of the pull request API and of the web UI's forms.
type pullConfig struct {
	reviewerSecretFile  string
	forgeCredentialFile string
	forms               bool
	recoverMerges       bool
	apiMerges           bool
	browserMerge        bool
	automaticVersions   bool

	// storagePublicURL is only the target of links and of the redirect with a merge
	// ticket, and the default of -clone-url. Requests go to -storage-url, which can be
	// the same origin. check replaces it with the origin as a browser writes it.
	storagePublicURL string
}

func addPullFlags(flags *flag.FlagSet, c *pullConfig) {
	flags.StringVar(&c.reviewerSecretFile, "reviewer-secret-file", "", "`file` with the store's reviewer secret, which turns on the pull request API and needs -database-dsn-file")
	flags.StringVar(&c.forgeCredentialFile, "forge-credential-file", "", "`file` with <client ID>:<secret> of this forge from the store's -forge-clients-file, which registers pull requests in storage, also from the forms of -browser-pull-requests, and needs -reviewer-secret-file")
	flags.BoolVar(&c.forms, "browser-pull-requests", false, "let signed-in users comment on and close pull requests, list themselves as reviewers, and find, assign and remove reviewers in the web UI, show them the pull requests that wait for their review, and with -forge-credential-file also open and refresh pull requests; needs sign-in, -reviewer-secret-file and storage pods with the session routes for each of these")
	flags.BoolVar(&c.recoverMerges, "recover-merges", false, "settle pending merges in the background with the receipts from storage, and cancel those that have none after their deadline; needs -forge-credential-file and the database grants to recover merges")
	flags.BoolVar(&c.apiMerges, "api-merges", false, "let people merge pull requests through the pull request API; needs -recover-merges on every forge pod, the database grants to merge, and storage pods that all enforce required checks")
	flags.BoolVar(&c.browserMerge, "browser-merge", false, "let signed-in users reserve a merge in the web UI and confirm it on the store's page; needs -browser-pull-requests, -storage-public-url, -recover-merges on every forge pod, the database grants to merge, and storage pods that all serve browser merges and enforce required checks")
	flags.BoolVar(&c.automaticVersions, "automatic-versions", false, "add a version to an open, registered pull request after its source branch has moved, and let the API and the web UI show a branch that moved and came back; needs -forge-credential-file, the automatic_versions permission of that client in storage and the database grants for automatic versions")
	flags.StringVar(&c.storagePublicURL, "storage-public-url", "", "the store's -public-url, a `URL` https://host[:port] with another host than -public-url, which links registered pull requests to the store's approval page and is where -browser-merge sends people to confirm a merge; needs -reviewer-secret-file and a store that serves the page")
}

// check returns what is wrong with the flags, or "".
func (c *pullConfig) check(flags *flag.FlagSet, dsnFile, publicURL string) string {
	credentialSet, linksSet := false, false
	flags.Visit(func(f *flag.Flag) {
		credentialSet = credentialSet || f.Name == "forge-credential-file"
		linksSet = linksSet || f.Name == "storage-public-url"
	})
	switch {
	case c.forms && c.reviewerSecretFile == "":
		return "-browser-pull-requests needs sign-in and -reviewer-secret-file"
	case credentialSet && c.forgeCredentialFile == "":
		// An unset variable must not turn registration off without notice.
		return "-forge-credential-file must not be empty"
	case credentialSet && c.reviewerSecretFile == "":
		return "-forge-credential-file needs -reviewer-secret-file"
	case c.recoverMerges && c.forgeCredentialFile == "":
		return "-recover-merges needs -forge-credential-file"
	case c.automaticVersions && c.forgeCredentialFile == "":
		return "-automatic-versions needs -forge-credential-file"
	case c.apiMerges && !c.recoverMerges:
		// Nothing else ends a merge whose reply was lost.
		return "-api-merges needs -recover-merges"
	case c.browserMerge && !c.recoverMerges:
		// Nothing else ends a merge that nobody confirms.
		return "-browser-merge needs -recover-merges"
	case c.browserMerge && !c.forms:
		// Without the forms, a session can't prove write access.
		return "-browser-merge needs -browser-pull-requests"
	case c.browserMerge && c.storagePublicURL == "":
		return "-browser-merge needs -storage-public-url"
	case c.reviewerSecretFile != "" && dsnFile == "":
		return "-reviewer-secret-file needs -database-dsn-file"
	case linksSet && c.reviewerSecretFile == "":
		return "-storage-public-url needs -reviewer-secret-file"
	case linksSet:
		store, err := parseOrigin(c.storagePublicURL)
		if err != nil {
			return "-storage-public-url " + err.Error()
		}

		// Without the links, sign-in accepts more spellings of -public-url. This only
		// compares the hosts, and sign-in keeps the URL as the operator wrote it.
		self, err := parseOrigin(publicURL)
		if err != nil {
			return "with -storage-public-url, -public-url " + err.Error()
		}
		if store.sameHost(self) {
			return "-storage-public-url and -public-url must have different hosts"
		}
		c.storagePublicURL = store.String()
	}
	return ""
}

// read returns the secrets of the API, each "" without its flag. They must differ
// from the sign-in secrets s, and the credential also from the
// password of store, which is nil only without the flags of the API.
func (c pullConfig) read(s authSecrets, store *profileStore) (reviewerSecret, forgeCredential string, err error) {
	if c.reviewerSecretFile == "" {
		return "", "", nil
	}
	reviewer, err := readReviewerSecret(c.reviewerSecretFile, s)
	if err != nil {
		return "", "", err
	}
	if c.forgeCredentialFile != "" {
		if forgeCredential, err = readForgeCredential(c.forgeCredentialFile, reviewer, s, store.password); err != nil {
			return "", "", fmt.Errorf("-forge-credential-file: %w", err)
		}
	}
	return base64.RawURLEncoding.EncodeToString(reviewer[:]), forgeCredential, nil
}

// startRecovery recovers pending merges until ctx ends or stop is called. stop
// returns once recovery no longer uses the database. Without -recover-merges it does
// nothing, and store can be nil.
func (c pullConfig) startRecovery(ctx context.Context, store *profileStore, storage *client.Client, forgeCredential string, log *slog.Logger) (stop func()) {
	if !c.recoverMerges {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { pulls.NewMergeRecovery(store.db, storage, forgeCredential, log).Run(ctx) })
	return func() {
		cancel()
		wg.Wait()
	}
}

// readForgeCredential returns the forge's own credential, <client ID>:<secret>,
// for storage's registration routes. The secret must differ from every other one
// of the forge (docs/adr/0087-review-storage.md).
func readForgeCredential(file string, reviewer [32]byte, s authSecrets, databasePassword string) (string, error) {
	b, err := os.ReadFile(file) // #nosec G304 -- The path comes only from the operator's -forge-credential-file flag.
	if err != nil {
		// The path is left out, because it is the credential when an operator passes
		// that in place of a file.
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			err = pathErr.Err
		}
		return "", err
	}
	id, text, _ := strings.Cut(string(b), ":")
	secret, ok := parseKey(text)
	if !ok || !forgeClientID.MatchString(id) {
		return "", errors.New("the file must hold <client ID>:<secret>, with a client ID of a-z, 0-9 and - and a secret of 32 bytes in unpadded base64url")
	}
	text = base64.RawURLEncoding.EncodeToString(secret[:])

	// The OIDC client secret and the database password are free text that other
	// services get, so they must not hold the secret in any form, such as the whole
	// credential. The whole file of the client secret is searched, because a decoded
	// secret can end in whitespace, which is trimmed from the value in use.
	inText := func(s string) bool { return strings.Contains(s, text) || strings.Contains(s, string(secret[:])) }
	if secret == s.session || secret == s.login || secret == s.csrf || secret == reviewer ||
		inText(s.clientFile) || inText(databasePassword) {
		return "", errors.New("the secret must differ from the session secret, the login key, the csrf key and the reviewer secret, and neither the OIDC client secret nor the database password may contain it")
	}
	return id + ":" + text, nil
}

// readReviewerSecret returns the secret that storage's active accounts route
// accepts. It must differ from the forge's other keys, so that a leak of one opens
// nothing else.
func readReviewerSecret(file string, s authSecrets) ([32]byte, error) {
	secret, err := readKey(file)
	if err != nil {
		return secret, fmt.Errorf("reviewer secret: %w", err)
	}
	if secret == s.session || secret == s.login || secret == s.csrf {
		return secret, errors.New("the reviewer secret must differ from the session secret, the login key and the csrf key")
	}
	return secret, nil
}

// show turns on the web UI's pull request pages, and the forms and merges that the flags
// allow. The rest is as for showPulls, allowForms and allowMerges.
func (c pullConfig) show(auth *webui.Auth, db *sql.DB, reviewerSecret, forgeCredential string, moved pulls.MovedFunc) {
	showPulls(auth, db, c.storagePublicURL, moved)
	if c.forms {
		allowForms(auth, db, reviewerSecret, forgeCredential, moved)
	}
	if c.browserMerge {
		allowMerges(auth, db, forgeCredential)
	}
}

// showPulls turns on the web UI's pull request pages, which read from db. They
// get no account ID and no subject. They link to storage's approval page at
// storagePublicURL, unless that is "". moved is as for pulls.ReadPull.
func showPulls(auth *webui.Auth, db *sql.DB, storagePublicURL string, moved pulls.MovedFunc) {
	auth.StorageOrigin = storagePublicURL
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
		got, err := pulls.ReadPull(ctx, db, c, moved, pulls.PageRequest{Org: org, Repo: repo, ID: id, Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		v := got.PullRequest.Version
		pr := &webui.PullDetails{
			PullRequest:  pullRequest(got.PullRequest),
			RepositoryID: got.PullRequest.RepositoryID,
			VersionID:    v.ID,
			Registered:   got.PullRequest.Registered,
			SourceOID:    v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID,
			Outdated:            got.Outdated,
			Movement:            (*webui.Movement)(got.Movement),
			CompareErr:          got.CompareErr,
			MatchErr:            got.MatchErr,
			Refreshable:         got.Refreshable,
			Description:         got.PullRequest.Description,
			DescriptionRevision: got.PullRequest.DescriptionRevision,
			DescriptionEditedAt: got.PullRequest.DescriptionEditedAt.Time,
			OpenedBy:            func(accountID string) bool { return accountID == got.PullRequest.Opener.AccountID },
			Comments:            pullComments(got.Comments),
		}
		return pr, got.Next, nil
	}
	auth.ReadVersion = func(ctx context.Context, c *client.Client, org, repo, id, version, cursor string) (*webui.VersionDetails, string, error) {
		got, err := pulls.ReadVersion(ctx, db, c, pulls.PageRequest{Org: org, Repo: repo, ID: id, Version: version, Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return &webui.VersionDetails{
			PullRequest: pullRequest(got.PullRequest),
			Version:     pullVersion(got.PullRequest.Version),
			Current:     !got.Superseded,
			Comments:    pullComments(got.Comments),
		}, got.Next, nil
	}
	auth.ListVersions = func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (webui.VersionPage, error) {
		got, err := pulls.ReadVersions(ctx, db, c, pulls.PageRequest{Org: org, Repo: repo, ID: id, Cursor: cursor})
		if err != nil {
			return webui.VersionPage{}, err
		}
		p := webui.VersionPage{Versions: make([]webui.PullVersion, len(got.Versions)), CurrentID: got.CurrentID, Next: got.Next}
		for i, v := range got.Versions {
			p.Versions[i] = pullVersion(v)
		}
		return p, nil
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
// reviewers of a pull request on their page, which write to db. It also turns on the
// section of the front page with the pull requests that wait for the visitor. reviewerSecret is
// for client.Sessions.ActiveAccounts. The forms to open and refresh a pull request
// need forgeCredential too, because they never do so without registration, and stay
// off if it is "". moved is as for pulls.RefreshPost.
func allowForms(auth *webui.Auth, db *sql.DB, reviewerSecret, forgeCredential string, moved pulls.MovedFunc) {
	auth.WaitingPulls = func(ctx context.Context, c *client.Client, limit int) ([]webui.WaitingPull, error) {
		prs, err := reviewers.Waiting(ctx, db, c, limit)
		list := make([]webui.WaitingPull, len(prs))
		for i, pr := range prs {
			list[i] = webui.WaitingPull(pr)
		}
		return list, err
	}
	auth.AddComment = func(ctx context.Context, c *client.Client, p webui.CommentPost) error {
		return pulls.PostComment(ctx, db, c, pulls.CommentPost(p))
	}
	auth.ClosePull = func(ctx context.Context, c *client.Client, p webui.ClosePost) error {
		return formError(pulls.PostClose(ctx, db, c, pulls.ClosePost(p)))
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
		return formError(reviewers.PostAssignment(ctx, db, c, reviewerSecret, reviewers.AssignmentPost(p)))
	}
	auth.RemoveReviewer = func(ctx context.Context, c *client.Client, p webui.AssignmentPost) error {
		return formError(reviewers.PostRemoval(ctx, db, c, reviewers.AssignmentPost(p)))
	}
	if forgeCredential == "" {
		return
	}
	auth.OpenPull = func(ctx context.Context, c *client.Client, p webui.OpenPost) (string, error) {
		id, err := pulls.PostOpen(ctx, db, c, forgeCredential, pulls.OpenPost(p))
		return id, formError(err)
	}
	auth.RefreshPull = func(ctx context.Context, c *client.Client, p webui.RefreshPost) error {
		return formError(pulls.PostRefresh(ctx, db, c, forgeCredential, pulls.RefreshPost{
			Org: p.Org, Repo: p.Repo, PullRequestID: p.PullRequestID, VersionID: p.VersionID, IdempotencyKey: p.IdempotencyKey,
			Moved: moved, Confirm: p.Confirm, Sessions: p.Sessions, SessionID: p.SessionID, SessionDigest: p.SessionDigest,
		}))
	}
}

// allowMerges turns on the web UI's form to reserve a merge and the link to confirm it on
// storage's page. It sends no merge to storage. pullConfig.check makes sure that the forms,
// storage's public origin and recovery are on too.
func allowMerges(auth *webui.Auth, db *sql.DB, forgeCredential string) {
	auth.MergePull = func(ctx context.Context, c *client.Client, p webui.MergePost) error {
		return formError(pulls.PostMerge(ctx, db, c, forgeCredential, pulls.MergePost(p)))
	}
	auth.MergeTicket = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
		return pulls.MergeTicket(ctx, db, c, forgeCredential, pulls.MergeContinuation(p))
	}
	auth.MergeLink = func(ctx context.Context, c *client.Client, p webui.MergeContinuation) (string, error) {
		return pulls.MergeLink(ctx, db, c, pulls.MergeContinuation(p))
	}
}

// formError adds the web UI's error for a refusal that its page has to explain. The
// status stays that of err.
func formError(err error) error {
	for _, e := range []struct{ from, to error }{
		{pulls.ErrNotPending, webui.ErrNotPending},
		{pulls.ErrOtherLogin, webui.ErrOtherLogin},
		{pulls.ErrUnregistrable, webui.ErrUnregistrable},
		{pulls.ErrUnchanged, webui.ErrUnchanged},
		{pulls.ErrRebaseNeeded, webui.ErrRebaseNeeded},
		{pulls.ErrIntegrated, webui.ErrIntegrated},
		{pulls.ErrMerging, webui.ErrMerging},
		{pulls.ErrMerged, webui.ErrMerged},
	} {
		if errors.Is(err, e.from) {
			return fmt.Errorf("%w: %w", e.to, err)
		}
	}
	return err
}

func pullRequest(pr pulls.PullRequest) webui.PullRequest {
	return webui.PullRequest{
		ID: pr.ID, Title: pr.Title, State: pr.State, CreatedAt: pr.CreatedAt,
		SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
	}
}

// pullVersion leaves out the author, because the API doesn't name one.
func pullVersion(v pulls.Version) webui.PullVersion {
	return webui.PullVersion{
		ID: v.ID, CreatedAt: v.CreatedAt, SourceRef: v.SourceRef, TargetRef: v.TargetRef,
		SourceOID: v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID,
	}
}

// pullComments leaves out the authors, as pullVersion does.
func pullComments(comments []pulls.Comment) []webui.PullComment {
	list := make([]webui.PullComment, len(comments))
	for i, c := range comments {
		list[i] = webui.PullComment{
			ID: c.ID, ParentID: c.ParentID, Position: webui.CommentPosition(c.Position),
			Body: c.Body, CreatedAt: c.CreatedAt,
		}
	}
	return list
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
