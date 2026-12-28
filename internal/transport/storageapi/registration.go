package storageapi

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// invalidForgeClient is the error code that tells a wrong forge credential
	// from a caller without access.
	invalidForgeClient = "invalid_forge_client"

	// notRegistered is the error code that tells a missing registration from a
	// missing repository, and from an older pod without the route.
	notRegistered = "not_registered"

	otherRepository   = "the repository has another ID"
	reviewUnavailable = "review is unavailable in this repository, or not under this marker"
)

var errNoForgeClients = fmt.Errorf("%w: forge clients are not configured", authn.ErrUnauthenticated)

// forgeClients verifies the credential that a forge sends for itself.
type forgeClients interface {
	// Authenticate returns the ID of the client whose credential is in h, if the
	// client may act on the repository with ID repoID. Its errors hold nothing
	// from h, and wrap authn.ErrUnauthenticated only if the credential isn't valid.
	Authenticate(h http.Header, repoID string) (string, error)
}

// fromForge checks that r has its access token as a Bearer token, and the credential
// of a forge that may act on the repository, and records the client in c. It answers
// the request and returns false when the request may not go on.
func (h *handler) fromForge(w http.ResponseWriter, r *http.Request, c *call) bool {
	if !bearer(r) {
		h.unauthorized(w, r)
		return false
	}
	client, err := h.forgeClient(r, c.repoID)
	if err != nil {
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		h.errorCode(w, r, http.StatusForbidden, invalidForgeClient, "invalid client credentials")
		return false
	}
	c.forgeClient = client
	return true
}

// getRegistration answers the registration with exactly the IDs in the request,
// for a forge on behalf of a person who may read the repository. The caller needs
// no account. See docs/adr/0087-review-storage.md.
func (h *handler) getRegistration(w http.ResponseWriter, r *http.Request, c *call) {
	if !h.fromForge(w, r, c) {
		return
	}
	// The route has no body fields, so decode refuses any field in a body.
	if r.ContentLength != 0 && !h.decode(w, r, &struct{}{}) {
		return
	}
	id, msg := registrationID(r)
	if msg != "" {
		h.error(w, r, http.StatusUnprocessableEntity, msg)
		return
	}

	got, err := h.registrar.Get(r.Context(), c.repoID, c.snap.Manifest, id)
	switch {
	case errors.Is(err, register.ErrNotRegistered):
		h.errorCode(w, r, http.StatusNotFound, notRegistered, "not registered")
	case errors.Is(err, register.ErrRefused):
		h.error(w, r, http.StatusConflict, otherRepository)
	case errors.Is(err, wal.ErrReviewUnavailable):
		// The cause can be the pod's marker file, which only the operator can fix.
		h.Log.WarnContext(r.Context(), "storage api: review unavailable", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusConflict, reviewUnavailable)
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusOK, toRegistration(id, got))
	}
}

// registrationID returns the IDs that r names, or what is wrong with them.
func registrationID(r *http.Request) (id register.ID, msg string) {
	q := r.URL.Query()
	for _, name := range []string{"repository_id", "marker"} {
		if len(q[name]) != 1 || q.Get(name) == "" {
			return register.ID{}, name + " must be given exactly once"
		}
	}
	id = register.ID{
		RepositoryID: q.Get("repository_id"), Marker: q.Get("marker"),
		PullRequestID: r.PathValue("pull_request_id"), VersionID: r.PathValue("version_id"),
	}
	if !ulid.Valid(id.RepositoryID) || !ulid.Valid(id.PullRequestID) || !ulid.Valid(id.VersionID) {
		return register.ID{}, "the repository, pull request and version IDs must be ULIDs"
	}
	return id, ""
}

// toRegistration leaves out the client that registered an automatic version, and an
// empty author shows that no person did.
func toRegistration(id register.ID, g register.Registration) *storageapiv1.Registration {
	p, c := g.PullRequest, g.Comparison()
	return &storageapiv1.Registration{
		RepositoryId: id.RepositoryID, Marker: id.Marker, PullRequestId: id.PullRequestID, VersionId: id.VersionID,
		OpenerAccountId: p.GetOpenerAccountId(), OpenerSubject: p.GetOpenerSubject(),
		SourceRef: validUTF8(p.GetSourceRef()), SourceRefRaw: p.GetSourceRef(),
		TargetRef: validUTF8(p.GetTargetRef()), TargetRefRaw: p.GetTargetRef(),
		FirstVersionId:  p.GetFirstVersionId(),
		AuthorAccountId: g.Version.GetAuthorAccountId(), AuthorSubject: g.Version.GetAuthorSubject(), Automatic: g.Automatic != nil,
		SourceOid: c.SourceOID, TargetOid: c.TargetOID, MergeBase: c.MergeBase,
	}
}

func (h *handler) errorCode(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	h.write(w, r, status, &storageapiv1.Error{Code: &code, Message: msg, RequestId: requestid.FromContext(r.Context())})
}
