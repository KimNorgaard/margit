package storageapi

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/status"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	giteaVersionPattern = "GET /api/v1/version"
	giteaCreatePattern  = "POST /api/v1/repos/{org}/{repo}/statuses/{sha}"
	giteaListPattern    = "GET /api/v1/repos/{org}/{repo}/commits/{sha}/statuses"
)

func giteaRoute(pattern string) bool {
	return pattern == giteaVersionPattern || pattern == giteaListPattern || pattern == giteaCreatePattern
}

// Backend errors can hold submitted values. ADR 0131 limits these logs to
// fixed causes and the usual records of refused credentials and access.
func logCause(r *http.Request, err error, cause string) error {
	if giteaRoute(r.Pattern) {
		return errors.New(cause)
	}
	return err
}

// Only the registered Gitea routes accept the SDK's token scheme. Leave
// verification and revocation to the same authenticator as for Bearer.
func (h *handler) giteaRequest(w http.ResponseWriter, r *http.Request) *http.Request {
	if r.URL.EscapedPath() != r.URL.Path {
		h.error(w, r, http.StatusNotFound, "not found")
		return nil
	}
	if len(r.Header.Values("Authorization")) > 1 || r.Header.Values("Sudo") != nil ||
		r.Header.Values("Margit-Forge-Client") != nil || r.Header.Values(reviewerClientHeader) != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, errors.New("multiple credentials or impersonation"))
		h.unauthorized(w, r)
		return nil
	}
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "token") {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func (h *handler) giteaRead(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength != 0 && !h.decode(w, r, &struct{}{}) {
		return false
	}
	for name, values := range r.URL.Query() {
		if r.Pattern == giteaListPattern && len(values) == 1 &&
			(name == "page" && values[0] == "1" || name == "limit" && values[0] == "0") {
			continue
		}
		h.error(w, r, http.StatusUnprocessableEntity, "unsupported query")
		return false
	}
	return true
}

// This is the compatibility level needed by Forgejo SDK v3.0.0, not the
// version of a Gitea installation. See ADR 0131.
func (h *handler) giteaVersion(w http.ResponseWriter, r *http.Request, _ *call) {
	if h.giteaRead(w, r) {
		h.write(w, r, http.StatusOK, storageapiv1.GiteaVersion{Version: "1.11.0+margit.status"})
	}
}

func (h *handler) listStatuses(w http.ResponseWriter, r *http.Request, c *call) {
	if !h.giteaRead(w, r) {
		return
	}
	sha := r.PathValue("sha")
	if !reviewindex.ValidCommit(sha) {
		h.error(w, r, http.StatusUnprocessableEntity, "the commit must be a full lowercase commit ID")
		return
	}
	got, err := status.Read(r.Context(), h.Store, c.repoID, sha)
	switch {
	case errors.Is(err, status.ErrCorrupt):
		h.fail(w, r, status.ErrCorrupt)
		return
	case err != nil && !errors.Is(err, objectstore.ErrNotFound):
		h.fail(w, r, errors.New("commit status read failed"))
		return
	}
	// Even an empty list discloses information about the repository.
	if !h.recheckStatus(w, r, c) {
		return
	}
	rows := got.Statuses.GetRows()
	out := make([]storageapiv1.GiteaCommitStatus, len(rows))
	for i, row := range rows {
		out[i] = giteaStatus(row)
	}
	h.write(w, r, http.StatusOK, out)
}

func giteaStatus(row *margitv1.CommitStatus) storageapiv1.GiteaCommitStatus {
	return storageapiv1.GiteaCommitStatus{
		Status: storageapiv1.GiteaState(row.GetState()), Context: row.GetContext(),
		Description: row.GetDescription(), TargetUrl: row.GetTargetUrl(),
	}
}

func (h *handler) recheckStatus(w http.ResponseWriter, r *http.Request, c *call) bool {
	again := &call{route: c.route, org: c.org, repo: c.repo}
	if !h.admit(w, r, again) {
		return false
	}
	a, b := c.principal, again.principal
	if c.repoID != again.repoID || c.accountID != again.accountID || a.Subject != b.Subject || a.TokenID != b.TokenID ||
		!slices.Equal(a.Scopes, b.Scopes) || !slices.Equal(a.Groups, b.Groups) {
		h.forbidden(w, r, c)
		return false
	}
	return true
}
