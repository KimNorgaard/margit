// Package storageapi serves the Storage API and the optional Gitea status routes.
// One table declares the action and resource for every route. The wrapper
// authenticates and authorizes before any handler runs. See
// docs/adr/0033-storage-api-foundation.md.
package storageapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/KimNorgaard/margit/internal/admission"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxBody bounds a request body.
const maxBody = 64 << 10

// unmatched is logged for a request that ServeHTTP refuses before the mux sets
// its pattern. The path is never logged, because the client chooses it.
const unmatched = "unmatched"

// smallResponse is the largest response that maxWaiting doesn't count, so
// errors and short answers always go out.
const smallResponse = 64 << 10

// maxWaiting bounds the bytes of finished responses above smallResponse that
// wait in memory for their clients. It is an eighth of the 2 GiB pod that
// docs/performance.md plans for. Tests lower it.
var maxWaiting int64 = 256 << 20

// closeUnread makes the connection close when the handler left the body
// unread. Otherwise net/http would read the rest of it, with no deadline, to
// reuse the connection, and send the buffered response only after that.
func (h *handler) closeUnread(w http.ResponseWriter, r *http.Request, body *eofBody) {
	if body.eof {
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(time.Now()); err != nil {
		h.Log.ErrorContext(r.Context(), "set read deadline", "route", cmp.Or(r.Pattern, unmatched), "error", logCause(r, err, "read deadline failed"))
	}
}

// eofBody records whether the request body was read to its end.
type eofBody struct {
	io.ReadCloser
	eof bool
}

func (b *eofBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	return n, err
}

// readIdle bounds the time a request body may make no progress.
var readIdle = 60 * time.Second

// idleReader moves the connection's read deadline readIdle ahead before each
// read, so a client that stops sending its body fails the read. It copies
// Smart HTTP's, so the two transports share no package.
type idleReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i *idleReader) Read(p []byte) (int, error) {
	if err := i.rc.SetReadDeadline(time.Now().Add(readIdle)); err != nil {
		return 0, err
	}
	return i.r.Read(p)
}

// tokens issues and revokes service-account tokens and records each in the
// audit log. main implements it, because only main picks an authn
// implementation.
type tokens interface {
	// Issue fails with ErrNoIssueKey when the server has no key to sign
	// with, and with an error that wraps ErrInvalid for a name, scope or
	// lifetime that fails its check.
	Issue(ctx context.Context, a wal.Actor, name string, scopes []string, ttl time.Duration) (tok, id string, expires time.Time, err error)
	// Revoke revokes the token id, or every token of subject, exactly one of
	// which is set. It fails with an error that wraps ErrInvalid for a
	// subject that fails its check. For a subject, it returns the time
	// before which its tokens are revoked.
	Revoke(ctx context.Context, a wal.Actor, id, subject string) (before time.Time, err error)
}

var (
	// ErrInvalid is wrapped by the errors of a tokens implementation and of
	// Config.SealMergeTicket for input that fails a check.
	ErrInvalid = errors.New("storageapi: invalid")

	// ErrNoIssueKey means the server has no key to sign tokens with.
	ErrNoIssueKey = errors.New("storageapi: no token issue key")
)

type verifier interface {
	Verify(ctx context.Context, scope string, msg []byte, sigs []*margitv1.Signature) error
}

type store interface {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
}

// Config holds what the handler needs.
type Config struct {
	// GiteaStatus enables the status routes of ADR 0131.
	GiteaStatus bool
	Store       store
	// Guard reads the manifests that lookups and settings changes serve or
	// build on.
	Guard *wal.Guard
	// Names resolves the repository routes' names.
	Names *names.Cache
	// Cache holds the git repositories that browse runs git against.
	Cache *cache.Cache
	// Git runs git against Cache's repositories.
	Git *gitexec.Runner
	// Verifier checks the signatures of WAL entries.
	Verifier verifier
	// Accounts finds the caller's account. nil means accounts are disabled,
	// and every human caller then has a null account ID.
	Accounts accountLookup
	// AccountStates finds the active ones of a list of accounts, and counts the
	// approvals of a merge. nil makes the active accounts route and every merge fail.
	AccountStates accountStates
	// AccountAdmin suspends and reactivates accounts. nil means the server can't,
	// and both routes answer 501.
	AccountAdmin accountAdministrator
	// SignerKeys holds the SSH keys that people sign with. It can be nil if
	// ActorAccounts finds no account.
	SignerKeys *signerkeys.Repository
	// ActorAccounts finds the caller's account for SignerKeys. nil means accounts
	// are disabled, and the signer key routes answer 501.
	ActorAccounts actorAccounts
	// PublicURL is margit's external URL, which a proof for a signer key names.
	PublicURL string
	// ReviewerSecrets are the credentials that the active accounts route
	// accepts from the forge, 32 bytes each. There are two while the secret
	// rotates, and without any the route refuses every request.
	ReviewerSecrets [][]byte
	// ForgeClients verifies the credential that the review routes require from
	// the forge. nil refuses every request to them.
	ForgeClients forgeClients
	// AutomaticVersions reports whether the forge client with ID clientID, which
	// ForgeClients has authenticated, may use the routes for automatic versions of the
	// repository with ID repoID. nil refuses every client.
	AutomaticVersions func(clientID, repoID string) bool
	// SealMergeTicket returns the ticket for a merge in the browser. It fails with an
	// error that wraps ErrInvalid if the deadline has passed or is too far ahead. nil
	// means browser merges are off, and the route answers 501.
	SealMergeTicket func(*margitv1.MergeTicket) (string, error)
	// Admit and Refs decide on a merge as they do on a push. Without either, every
	// merge fails.
	Admit admission.Admitter
	Refs  admission.RefChecker
	// Tokens issues and revokes access tokens.
	Tokens tokens
	WAL    *wal.Writer
	Audit  *audit.Writer
	Authn  authn.Authenticator
	Authz  authz.Authorizer
	Log    *slog.Logger

	// ReadSlots bounds the git processes that browse runs at once. main
	// shares it with Smart HTTP. See
	// docs/adr/0050-read-and-request-limits.md.
	ReadSlots chan struct{}

	// ReadQueue, if set, records the waits for ReadSlots, and DecisionSeconds the
	// approvals and merges as decide.Decider.Seconds.
	ReadQueue       *metrics.Queue
	DecisionSeconds *metrics.Histogram

	// Tracing, if set, samples approvals and merges.
	Tracing *tracing.Recorder

	// RunDir is where verify's git check writes a repository's packs.
	RunDir string
}

// kind says which resource a route checks its action on.
type kind int

const (
	// host checks the zero authz.Resource.
	host kind = iota + 1
	// organization checks the organization named in the path.
	organization
	// repository looks up the repository named in the path and checks it.
	repository
	// repositoryOrAdmin is repository, but a caller who is denied the action can
	// have Admin instead. It is for a handler that learns from the body which of the
	// two it needs, and then checks that one itself.
	repositoryOrAdmin
	// perItem checks nothing before the handler, which checks Read on every
	// item it returns.
	perItem

	// ownKey checks nothing before the handler, which checks the action if the
	// signer key in the path is the caller's own, and HostAdmin if it isn't.
	ownKey
)

type route struct {
	pattern string
	act     authz.Action
	kind    kind
	serve   func(h *handler, w http.ResponseWriter, r *http.Request, c *call)
	caller  caller
}

// caller says who may call a route at all, before its check.
type caller int

const (
	anyone caller = iota + 1
	// signedIn refuses anonymous callers before the lookup, even where the
	// action is allowed, so the answer doesn't depend on the repository.
	signedIn
	// forgeOnly takes the credential of a forge that may act on the repository, and
	// refuses any Authorization header. The route's action isn't used, because there
	// is no principal to check it for.
	forgeOnly
	// ticketIssuer is forgeOnly for the route that issues merge tickets. Its 401 asks for
	// the forge credential, and the manifest is read before the body. See
	// docs/adr/0110-merge-ticket-credential.md.
	ticketIssuer
	// receiptReader is forgeOnly for the reads of merge receipts. Its 401 asks for the
	// forge credential, and a malformed query is refused only after the credentials. See
	// docs/adr/0108-merge-receipt-credentials.md.
	receiptReader
	// automaticForge is ticketIssuer for the routes for automatic versions, which also need
	// Config.AutomaticVersions. See docs/adr/0112-automatic-pull-request-versions.md.
	automaticForge
)

// byForge reports whether the route takes only the credential of a forge.
func (c caller) byForge() bool {
	return c == forgeOnly || c == ticketIssuer || c == receiptReader || c == automaticForge
}

// call is what the wrapper learned about a request before the handler runs.
type call struct {
	route     route
	principal authn.Principal
	// accountID is the account ID that authentication returned with principal.
	accountID string
	org, repo string

	// forgeClient is the ID of the authenticated forge client, on a route that takes
	// its credential.
	forgeClient string

	// repoID and snap are set for a repository route. snap is empty if the route is
	// forgeOnly.
	repoID string
	snap   manifest.Snapshot
}

func (c *call) actor(r *http.Request) wal.Actor {
	return wal.Actor{Subject: c.principal.Subject, TokenID: c.principal.TokenID, RequestID: requestid.FromContext(r.Context()), AccountID: c.accountID}
}

// routes is the only place a handler is registered.
var routes = []route{
	{giteaVersionPattern, authz.ReadSelf, host, (*handler).giteaVersion, signedIn},
	{giteaCreatePattern, authz.ReportStatus, repository, (*handler).createStatus, signedIn},
	{giteaListPattern, authz.Read, repository, (*handler).listStatuses, signedIn},
	{"GET /-/api/v1/caller", authz.ReadSelf, host, (*handler).getCaller, signedIn},
	{"POST /-/api/v1/accounts/suspend", authz.HostAdmin, host, (*handler).suspendAccount, signedIn},
	{"POST /-/api/v1/accounts/reactivate", authz.HostAdmin, host, (*handler).reactivateAccount, signedIn},
	{"GET /-/api/v1/signer-keys", authz.WriteSelf, host, (*handler).listSignerKeys, signedIn},
	{"POST /-/api/v1/signer-keys", authz.WriteSelf, host, (*handler).addSignerKey, signedIn},
	{"DELETE /-/api/v1/signer-keys/{fingerprint}", authz.WriteSelf, ownKey, (*handler).removeSignerKey, signedIn},
	{"POST /-/api/v1/orgs", authz.HostAdmin, host, (*handler).createOrg, anyone},
	{"GET /-/api/v1/orgs/{org}", authz.HostAdmin, host, (*handler).getOrg, anyone},
	{"POST /-/api/v1/tokens", authz.HostAdmin, host, (*handler).issueToken, anyone},
	{"POST /-/api/v1/revocations", authz.HostAdmin, host, (*handler).revoke, anyone},
	{"GET /-/api/v1/audit", authz.HostAdmin, host, (*handler).listAudit, anyone},
	{"POST /-/api/v1/repos/{org}/{repo}/verify", authz.HostAdmin, host, (*handler).verify, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/usage", authz.HostAdmin, host, (*handler).usage, anyone},
	{"GET /-/api/v1/audit/{id}", authz.HostAdmin, host, (*handler).getAudit, anyone},
	{"GET /-/api/v1/orgs/{org}/repos", authz.Read, perItem, (*handler).listRepos, anyone},
	{"GET /-/api/v1/repos", authz.Read, perItem, (*handler).listAllRepos, anyone},
	{"POST /-/api/v1/orgs/{org}/repos", authz.Admin, organization, (*handler).createRepo, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}", authz.Read, repository, (*handler).getRepo, anyone},
	{"PATCH /-/api/v1/repos/{org}/{repo}", authz.Admin, repository, (*handler).updateRepo, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/ref-policy", authz.Read, repository, (*handler).getRefPolicy, anyone},
	{"PUT /-/api/v1/repos/{org}/{repo}/ref-policy", authz.Admin, repository, (*handler).setRefPolicy, anyone},
	{"POST /-/api/v1/repos/{org}/{repo}/active-accounts", authz.Write, repository, (*handler).getActiveAccounts, signedIn},
	{"GET /-/api/v1/repos/{org}/{repo}/refs", authz.Read, repository, (*handler).listRefs, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/refs/{ref...}", authz.Read, repository, (*handler).getRef, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/branches", authz.Read, repository, (*handler).listBranches, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/tags", authz.Read, repository, (*handler).listTags, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/tree", authz.Read, repository, (*handler).getTree, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/tree/{path...}", authz.Read, repository, (*handler).getTree, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/paths", authz.Read, repository, (*handler).listPaths, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/last-commits", authz.Read, repository, (*handler).getLastCommits, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/last-commits/{path...}", authz.Read, repository, (*handler).getLastCommits, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/blob/{path...}", authz.Read, repository, (*handler).getBlob, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/commits", authz.Read, repository, (*handler).listCommits, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/commits/{oid}", authz.Read, repository, (*handler).getCommit, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/compare", authz.Read, repository, (*handler).compare, anyone},
	{"GET /-/api/v1/repos/{org}/{repo}/compare/file", authz.Read, repository, (*handler).compareFile, anyone},
	// Registrations name accounts and subjects.
	{"POST /-/api/v1/repos/{org}/{repo}/review/pull-requests", authz.Write, repository, (*handler).registerPullRequest, signedIn},
	{"POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions", authz.Write, repository, (*handler).registerVersion, signedIn},
	{"GET /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}", authz.Read, repository, (*handler).getRegistration, signedIn},
	{"POST /-/api/v1/repos/{org}/{repo}/review/moved-versions", 0, repository, (*handler).getMovedVersions, automaticForge},
	{"POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/automatic-versions", 0, repository, (*handler).registerAutomaticVersion, automaticForge},
	// The body says whose approval is withdrawn. withdraw then checks Write for the
	// caller's own, and Admin for anyone else's.
	{"POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}/approvals", authz.Write, repository, (*handler).approve, signedIn},
	{"POST /-/api/v1/repos/{org}/{repo}/review/pull-requests/{pull_request_id}/versions/{version_id}/withdrawals", authz.Write, repositoryOrAdmin, (*handler).withdraw, signedIn},
	{"POST /-/api/v1/repos/{org}/{repo}/review/merges", authz.Write, repository, (*handler).merge, signedIn},
	{"POST /-/api/v1/repos/{org}/{repo}/review/merge-cancellations", 0, repository, (*handler).cancelMerge, forgeOnly},
	{"POST /-/api/v1/repos/{org}/{repo}/review/merge-tickets", 0, repository, (*handler).issueMergeTicket, ticketIssuer},
	{"GET /-/api/v1/repos/{org}/{repo}/review/merges", 0, repository, (*handler).listMerges, receiptReader},
	{"GET /-/api/v1/repos/{org}/{repo}/review/merges/{operation_id}", 0, repository, (*handler).getMerge, receiptReader},
	// The scope check includes no Read, so a reporter of a private repository needs both.
	{"POST /-/api/v1/repos/{org}/{repo}/review/checks", authz.Check, repository, (*handler).reportCheck, signedIn},
	{"GET /-/api/v1/repos/{org}/{repo}/review/checks/{commit}", authz.Read, repository, (*handler).listChecks, signedIn},
	// WAL entries name the principals that acted.
	{"GET /-/api/v1/repos/{org}/{repo}/wal", authz.Read, repository, (*handler).listWAL, signedIn},
	{"GET /-/api/v1/repos/{org}/{repo}/wal/{seq}", authz.Read, repository, (*handler).getWAL, signedIn},
}

type handler struct {
	Config
	mux      *http.ServeMux
	refusals *authn.RefusalLog

	registrar register.Registrar
	decider   decide.Decider
	merger    decide.Merger

	// waiting is the sum that maxWaiting bounds.
	waiting atomic.Int64

	// checking is set while verify's git check runs, because each check takes
	// the disk space of a whole repository.
	checking atomic.Bool

	// lookups holds one slot for each account lookup that maxLookups allows.
	lookups chan struct{}

	// changes holds one slot for each account change that maxAccountChanges
	// allows.
	changes chan struct{}

	// signers holds one slot for each request about signer keys that
	// maxSignerRequests allows.
	signers chan struct{}

	// lists holds one slot for each list of all repositories that maxLists
	// allows.
	lists chan struct{}
}

// New returns the Storage API handler. It panics if c.ReadSlots has no
// capacity, because no git command could run.
func New(c Config) http.Handler {
	h := newHandler(c)
	for _, rt := range routes {
		if giteaRoute(rt.pattern) && !c.GiteaStatus {
			continue
		}
		h.mux.Handle(rt.pattern, h.wrap(rt))
	}
	return h
}

// newHandler returns a handler without routes.
func newHandler(c Config) *handler {
	if cap(c.ReadSlots) < 1 {
		panic("storageapi: ReadSlots without capacity")
	}
	h := &handler{
		Config: c, mux: http.NewServeMux(), refusals: authn.NewRefusalLog(c.Log, time.Now),
		lookups: make(chan struct{}, maxLookups), changes: make(chan struct{}, maxAccountChanges),
		signers:   make(chan struct{}, maxSignerRequests),
		lists:     make(chan struct{}, maxLists),
		registrar: register.Registrar{Guard: c.Guard, WAL: c.WAL, Cache: c.Cache, Git: c.Git},
		decider:   decide.Decider{Guard: c.Guard, WAL: c.WAL, Cache: c.Cache, Git: c.Git, Seconds: c.DecisionSeconds, Tracing: c.Tracing},
	}
	h.registrar.Slot, h.decider.Slot = h.read, h.read
	h.merger = decide.Merger{Decider: h.decider, Admit: c.Admit, Refs: c.Refs}
	if c.AccountStates != nil {
		h.merger.CountApprovals = c.AccountStates.CountApprovals
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 {
		body := &eofBody{ReadCloser: r.Body}
		r.Body = body
		defer h.closeUnread(w, r, body)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "sandbox")
	// ServeMux answers a path that isn't clean with a redirect that skips
	// wrap, and anything it doesn't match with a text error.
	if _, pattern := h.mux.Handler(r); pattern == "" || path.Clean(r.URL.Path) != r.URL.Path {
		h.error(w, r, http.StatusNotFound, "not found")
		return
	}
	h.mux.ServeHTTP(w, r)
}

// query refuses a query that doesn't parse. URL.Query drops what it can't parse, which
// would turn a bad limit or cursor into the default. It answers the request and returns
// false when the request may not go on.
func (h *handler) query(w http.ResponseWriter, r *http.Request) bool {
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		h.error(w, r, http.StatusBadRequest, "malformed query")
		return false
	}
	return true
}

// wrap authenticates and authorizes a request in the order of ADR 0021, and
// runs rt's handler only when both pass.
func (h *handler) wrap(rt route) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// receiptRequest checks the query of the others, after the credentials.
		if rt.caller != receiptReader && !h.query(w, r) {
			return
		}
		if rt.act == authz.Check {
			r = r.WithContext(metrics.WithWorkload(r.Context(), metrics.WorkloadCheckReport))
		}
		c := &call{route: rt, org: r.PathValue("org"), repo: r.PathValue("repo")}
		if !validPath(c) {
			h.error(w, r, http.StatusNotFound, "not found")
			return
		}
		if giteaRoute(rt.pattern) {
			r = h.giteaRequest(w, r)
			if r == nil {
				return
			}
		}
		if h.admit(w, r, c) {
			rt.serve(h, w, r, c)
		}
	})
}

// admit authenticates and authorizes r for c's route, and records in c what it
// learned. It answers the request and returns false when the request may not go
// on. A route that writes in several attempts calls it again for each.
func (h *handler) admit(w http.ResponseWriter, r *http.Request, c *call) bool {
	if c.route.caller.byForge() {
		return h.admitForge(w, r, c)
	}
	p, accountID, err := h.Authn.Authenticate(r)
	if errors.Is(err, authn.ErrUnauthenticated) {
		if giteaRoute(c.route.pattern) {
			if _, verified := errors.AsType[*authn.RefusedError](err); !verified {
				err = authn.ErrUnauthenticated
			}
		}
		h.refusals.Unauthenticated(r.Context(), r.Pattern, err)
		h.unauthorized(w, r)
		return false
	} else if err != nil {
		h.fail(w, r, logCause(r, err, "authentication failed"))
		return false
	}
	c.principal, c.accountID = p, accountID
	if c.route.caller == signedIn && p.Anonymous() {
		h.unauthorized(w, r)
		return false
	}
	return c.route.kind == perItem || c.route.kind == ownKey || h.check(w, r, c.route, c)
}

// validPath reports whether the names in the path, if any, are valid.
func validPath(c *call) bool {
	if c.org != "" && names.CheckOrg(c.org) != nil {
		return false
	}
	return c.repo == "" || names.CheckRepo(c.repo) == nil
}

// check runs the lookup and the authorization of a route that isn't per item.
// It answers the request and returns false when the request may not go on.
func (h *handler) check(w http.ResponseWriter, r *http.Request, rt route, c *call) bool {
	var res authz.Resource
	var missing bool
	var lookupErr error
	switch rt.kind {
	case host, perItem, ownKey:
	case organization:
		res = authz.Resource{Org: c.org}
	case repository, repositoryOrAdmin:
		// A repository that can't be read is checked as private, so the
		// answer depends on what the principal may do with the name.
		c.repoID, c.snap, missing, lookupErr = h.lookup(r, c.org, c.repo)
		// A failed lookup leaves no manifest, which reads as private.
		res = authz.Resource{Org: c.org, Repo: c.repo, RepoID: c.repoID, Public: manifest.Public(c.snap.Manifest.GetVisibility())}
	}
	acts := []authz.Action{rt.act}
	if rt.kind == repositoryOrAdmin {
		acts = append(acts, authz.Admin)
	}
	if !h.authorize(w, r, c, res, acts...) {
		return false
	}
	switch {
	case missing:
		h.error(w, r, http.StatusNotFound, "repository not found")
		return false
	case lookupErr != nil:
		h.fail(w, r, logCause(r, lookupErr, "repository lookup failed"))
		return false
	}
	return true
}

// lookup resolves org/repo to its ID and manifest. missing is true only for a
// name without a claim. A claim without a manifest is an error, because the
// claim is written last. On an error, repoID is set if the name resolved.
func (h *handler) lookup(r *http.Request, org, repo string) (repoID string, snap manifest.Snapshot, missing bool, err error) {
	repoID, err = h.Names.Resolve(r.Context(), org, repo)
	if err != nil {
		return "", manifest.Snapshot{}, errors.Is(err, objectstore.ErrNotFound), err
	}
	snap, err = h.Guard.Read(r.Context(), repoID)
	if err != nil {
		return repoID, manifest.Snapshot{}, false, err
	}
	return repoID, snap, false, nil
}

// authorize checks that the caller may do one of acts on res. It answers the
// request and returns false when the request may not go on. An error is no
// decision, so a denial, and no later action is checked.
func (h *handler) authorize(w http.ResponseWriter, r *http.Request, c *call, res authz.Resource, acts ...authz.Action) bool {
	var allowed bool
	var err error
	for _, act := range acts {
		if allowed, err = h.Authz.Check(r.Context(), c.principal, c.accountID, act, res); allowed || err != nil {
			break
		}
	}
	switch {
	case err != nil:
		h.fail(w, r, logCause(r, err, "authorization failed"))
	case allowed:
		return true
	case c.principal.Anonymous():
		h.unauthorized(w, r)
	default:
		h.refusals.Denied(r.Context(), r.Pattern, c.repoID, c.principal)
		h.error(w, r, http.StatusForbidden, "forbidden")
	}
	return false
}

// decode reads a JSON object into v and refuses unknown and duplicate fields.
// It answers the request and returns false when the body is refused.
func (h *handler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, ok := h.readBody(w, r)
	if !ok {
		return false
	}
	if err := unmarshal(b, v); err != nil {
		h.error(w, r, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// unmarshal reads the JSON object b into v. Its error can repeat what b holds.
func unmarshal(b []byte, v any, opts ...json.Options) error {
	// Unmarshal takes null for an object and leaves v unchanged.
	if jsontext.Value(bytes.TrimLeft(b, " \t\r\n")).Kind() != '{' {
		return errors.New("the body must be an object")
	}
	return json.Unmarshal(b, v, append(opts, json.RejectUnknownMembers(true))...)
}

// readBody returns the body of a JSON request. It answers the request and returns
// false when the body is refused.
func (h *handler) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		h.error(w, r, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return nil, false
	}
	rc := http.NewResponseController(w)
	b, err := io.ReadAll(&idleReader{r: http.MaxBytesReader(w, r.Body, maxBody), rc: rc})
	switch mbe := (*http.MaxBytesError)(nil); {
	case errors.As(err, &mbe):
		h.error(w, r, http.StatusRequestEntityTooLarge, "body too large")
		return nil, false
	case errors.Is(err, os.ErrDeadlineExceeded):
		w.Header().Set("Connection", "close")
		h.error(w, r, http.StatusRequestTimeout, "body stalled")
		return nil, false
	case errors.Is(err, http.ErrNotSupported):
		h.fail(w, r, logCause(r, err, "read deadline failed"))
		return nil, false
	case err != nil:
		h.error(w, r, http.StatusBadRequest, "can't read body")
		return nil, false
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		h.fail(w, r, logCause(r, err, "read deadline failed"))
		return nil, false
	}
	return b, true
}

// write sends v as JSON with status.
func (h *handler) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		h.fail(w, r, logCause(r, err, "response encoding failed"))
		return
	}
	h.send(w, r, status, "application/json", b)
}

// send writes a finished response. It answers 429 instead when b would take
// the responses waiting for their clients past maxWaiting. It doesn't wait for
// room, because b would stay in memory meanwhile.
func (h *handler) send(w http.ResponseWriter, r *http.Request, status int, contentType string, b []byte) {
	if n := int64(len(b)); n > smallResponse {
		if h.waiting.Add(n) > maxWaiting {
			h.waiting.Add(-n)
			h.Log.WarnContext(r.Context(), "storage api: response refused, too many wait for their clients", "route", r.Pattern, "bytes", n)
			w.Header().Del("Link")
			w.Header().Del(mergeBaseHeader)
			w.Header().Del(headOIDHeader)
			h.busy(w, r, "too many large responses on this server, try again later")
			return
		}
		defer h.waiting.Add(-n)
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if _, err := w.Write(b); /* #nosec G705 -- JSON or text/plain, with nosniff and CSP sandbox. gosec reports it on some runs only. */ err != nil {
		h.Log.DebugContext(r.Context(), "write response", "error", logCause(r, err, "response write failed"))
	}
}

// busy answers 429 and closes the connection.
func (h *handler) busy(w http.ResponseWriter, r *http.Request, msg string) {
	w.Header().Set("Connection", "close")
	w.Header().Set("Retry-After", "10")
	h.error(w, r, http.StatusTooManyRequests, msg)
}

func (h *handler) error(w http.ResponseWriter, r *http.Request, status int, msg string) {
	h.write(w, r, status, &storageapiv1.Error{Message: msg, RequestId: requestid.FromContext(r.Context())})
}

func (h *handler) unauthorized(w http.ResponseWriter, r *http.Request) {
	h.challenge(w, r, `Bearer realm="margit"`)
}

// challenge answers 401 with the credential that the route takes.
func (h *handler) challenge(w http.ResponseWriter, r *http.Request, challenge string) {
	w.Header().Set("WWW-Authenticate", challenge)
	h.error(w, r, http.StatusUnauthorized, "unauthorized")
}

// fail logs err and answers 500, so no internal detail reaches the client. It
// escapes line breaks in the error's text, which can hold client input, so the
// record stays on one line whatever the log handler does.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	msg := strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\r", `\r`), "\n", `\n`)
	h.Log.ErrorContext(r.Context(), "storage api", "method", r.Method, "route", cmp.Or(r.Pattern, unmatched), "error", msg)
	h.error(w, r, http.StatusInternalServerError, "internal error")
}
