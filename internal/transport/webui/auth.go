package webui

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// The store has a __Host-margit-login cookie of its own. Cookies ignore ports,
// so these names differ in case both run on one host.
const (
	loginCookie   = "__Host-margit-forge-login"
	sessionCookie = "__Host-margit-forge-session"
)

const (
	loginLifetime = 10 * time.Minute

	// maxLoginCookie and maxLogoutBody bound input that anyone can send.
	maxLoginCookie = 1024
	maxLogoutBody  = 4 << 10
)

// ErrSignInRefused reports a sign-in that the identity provider or a check of
// the ID token refused. Auth.Redeem wraps it, and any other error from there
// counts as an outage.
var ErrSignInRefused = errors.New("webui: sign-in refused")

var (
	errCookie      = errors.New("webui: malformed or repeated cookie")
	errSession     = errors.New("webui: invalid session")
	errUnavailable = errors.New("webui: sign-in service unavailable")
	errLogout      = errors.New("webui: sign-out not confirmed")
	errForbidden   = errors.New("webui: sign-out request refused")
	errSignIn      = errors.New("webui: the page needs sign-in")

	// errNoAccess means the person proved who they are, and storage's account
	// checks don't let them in.
	errNoAccess = errors.New("webui: storage's account checks refused the sign-in")
)

// base64url refuses encodings whose unused bits are set, so each value has one
// encoding.
var base64url = base64.RawURLEncoding.Strict()

// sessionID is the form of a ULID, which storage uses for session IDs.
var sessionID = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// Comparison is storage's summary of the changes between two commits. The alias
// lets cmd/margit-forge implement Auth.ReadChanges without importing the
// Storage API's types, which its import rules don't allow.
type Comparison = storageapiv1.Comparison

// Auth configures sign-in. Every forge pod needs the same keys, because any
// pod may serve the next request of a browser. See
// docs/adr/0075-browser-sessions.md.
type Auth struct {
	// Origin is the forge's external origin, as a browser writes it in an
	// Origin header.
	Origin string

	// AuthCodeURL returns the identity provider's URL that starts a login, with
	// the S256 challenge of verifier.
	AuthCodeURL func(state, nonce, verifier string) string

	// Redeem exchanges a code for an ID token. Once the token and its nonce are
	// verified, it returns the token and the identity read from it. Its errors
	// never hold the code, the verifier, a token or a claim, because they are
	// logged.
	Redeem func(ctx context.Context, code, nonce, verifier string) (idToken string, id Identity, err error)

	Sessions *client.Sessions

	// Issuer is the exact issuer URL that storage is configured with. Only
	// profiles use it.
	Issuer string

	// AssignProfile gives the account a profile unless it has one or assignment
	// is off. It is nil when profiles are off. The account is the one storage
	// names for the session, and the claims are those of Redeem. Its errors never
	// hold an account ID, a claim, a handle or text from the database, because
	// they are logged. They don't stop the sign-in.
	AssignProfile func(ctx context.Context, accountID string, claims map[string]any) error

	// LookupProfile returns the handle of the account's profile, or "" if it has
	// none, and never creates one. It is nil when profiles are off. Its errors
	// are logged, so the rule for those of AssignProfile holds for them too.
	LookupProfile func(ctx context.Context, accountID string) (string, error)

	// LookupProfiles returns the handles of the accounts that have a profile, by
	// account ID. It is nil when profiles are off. The rule for errors is that of
	// LookupProfile.
	LookupProfiles func(ctx context.Context, accountIDs []string) (map[string]string, error)

	// ListPulls and ReadPull read pull requests, and are nil when the pull
	// request API is off. c has the read token of the visitor's session. They make
	// every access check of the API, and errors with a method HTTPStatus carry
	// its status. Their errors are logged, so they never hold an account ID, a
	// subject or text from storage or the database.
	//
	// cursor is "" for the first page, and next is "" on the last one. ReadPull
	// pages the comments on the current version, oldest first. Its cursor is bound
	// to that version. It returns an error with status 409 if the cursor is bound
	// to an earlier version, or if the pull request is refreshed during the read,
	// which can happen on the first page too.
	ListPulls func(ctx context.Context, c *client.Client, org, repo, cursor string) (prs []PullRequest, next string, err error)
	ReadPull  func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (pr *PullDetails, next string, err error)

	// WaitingPulls returns at most limit of the open pull requests that wait for the
	// visitor's review, oldest first, and none for a visitor without an account. It is
	// set or nil together with AddComment, because a comment takes one off the list. The
	// rules for c and errors are those of ListPulls, but it doesn't check access to the
	// repositories. The caller has to do that after it. See
	// docs/adr/0120-pull-requests-waiting.md.
	WaitingPulls func(ctx context.Context, c *client.Client, limit int) ([]WaitingPull, error)

	// ReadVersion reads one recorded version of a pull request, which need not be
	// the current one, with the comments on it, and ListVersions a page of the
	// versions. They are set or nil together, and set only together with ReadPull,
	// whose rules they have. A refresh is no error for ReadVersion, and for
	// ListVersions only one since the previous page is.
	ReadVersion  func(ctx context.Context, c *client.Client, org, repo, id, version, cursor string) (v *VersionDetails, next string, err error)
	ListVersions func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (VersionPage, error)

	// SSHLoginURL is the link to sign in on storage to manage SSH login
	// keys, or empty to omit it and the page that explains it. It is independent
	// of the review pages.
	SSHLoginURL string

	// StorageOrigin is storage's public origin, as https://host[:port], and "" for no
	// links to its approval page and no way to confirm a merge. It is only the target
	// of links and of the redirect with a merge ticket, and never of the forge's
	// requests. See docs/adr/0091-browser-approval.md and
	// docs/adr/0113-browser-merge-handoff.md.
	StorageOrigin string

	// ReadChanges and ReadFilePatch read the changes in the recorded version that
	// r names, also when it isn't the current one. They and ReadReview are all set
	// or all nil, and without them the changes pages don't exist. The rules for access and
	// errors are those of ListPulls. Status 422 means that the recorded commits
	// can't be compared or that the answer is too large.
	//
	// ReadChanges ignores the paths in r and reads no patch. ReadFilePatch reads
	// the patch of one file.
	ReadChanges   func(ctx context.Context, c *client.Client, r DiffRequest) (*Comparison, error)
	ReadFilePatch func(ctx context.Context, c *client.Client, r DiffRequest) ([]byte, error)

	// ReadReview reads the changes in the recorded version that r names together
	// with one patch. Its error is one that costs the visitor the page, with status
	// 409 for a commit that the version doesn't list. Review.Err is any other
	// failure to read the changes. The rules for both are those of ReadChanges.
	ReadReview func(ctx context.Context, c *client.Client, r DiffRequest) (Review, error)

	// AddComment posts a comment on a version. It is nil when the pull request
	// forms are off, and set only together with ListPulls and ReadPull. The rules
	// for access and errors are those of ListPulls, and it returns an error from
	// p.Confirm as it is. After any other error the comment may exist.
	//
	// While it is set, a sign-in asks storage for a session that can prove write
	// access.
	AddComment func(ctx context.Context, c *client.Client, p CommentPost) error

	// ClosePull closes a pull request, and is set or nil together with AddComment.
	// The rules are the same, except that status 409 means that the form closed
	// nothing. The refusal wraps ErrMerging if a merge is pending, and the same form
	// can then succeed later. Otherwise the pull request is closed or merged already
	// or has another current version, or the key was used for another request.
	ClosePull func(ctx context.Context, c *client.Client, p ClosePost) error

	// EditDescription replaces the description of a pull request, and is set or nil
	// together with AddComment. The rules are the same, except that with an error,
	// maybeStored reports whether this call can have stored the text. It is false
	// with status 409, which means that the description has another revision or the
	// key was used for another request.
	EditDescription func(ctx context.Context, c *client.Client, p DescriptionPost) (maybeStored bool, err error)

	// OpenPull opens a pull request and returns its ID, and RefreshPull adds a
	// version to one. Both register in storage with the visitor's session and never
	// change anything without that, so they are nil unless the forge has its own
	// credential for registrations. They are set or nil together, and set only
	// together with AddComment.
	//
	// The rules are those of AddComment, except that a refusal can wrap
	// ErrNotPending, ErrOtherLogin or ErrUnregistrable, and one of RefreshPull also
	// ErrUnchanged, ErrRebaseNeeded, ErrIntegrated or ErrMerging. Any other status 409 means that the form to refresh can never
	// succeed, or that the key of the form to open was used with other values, which
	// can still open a pull request. They get 95 seconds less the time of the session
	// exchange, and can take 10 seconds more to record a refusal.
	OpenPull    func(ctx context.Context, c *client.Client, p OpenPost) (id string, err error)
	RefreshPull func(ctx context.Context, c *client.Client, p RefreshPost) error

	// MergePull reserves a merge that the person then has to confirm on storage's page,
	// and never merges or asks for a ticket itself. It returns nil also for a retry of
	// a merge that is pending or committed. It is nil when browser merges are off, and
	// set only together with AddComment, and only if the forge recovers pending merges,
	// because nothing else ends one that nobody confirms.
	//
	// The rules are those of AddComment, except that status 409 or 422 means that the
	// form has no pending merge. A 409 wraps ErrMerging if another merge is pending, and
	// only then does the page offer the same form again. After any other 409 or 422 the
	// person has to decide again on the page of the pull request, even if the form could
	// succeed once storage confirms the registration.
	MergePull func(ctx context.Context, c *client.Client, p MergePost) error

	// MergeTicket returns storage's ticket for the merge that MergePull reserved and
	// that p names, and changes nothing. It is used only together with MergePull and
	// StorageOrigin. The rules for access and errors are those of ListPulls, and the
	// visitor needs write access. Status 404 means that p names no pending merge that
	// this visitor can confirm, and 409 that storage refused the ticket. Its errors
	// never hold the ticket or the ID of the operation.
	MergeTicket func(ctx context.Context, c *client.Client, p MergeContinuation) (ticket string, err error)

	// MergeLink returns the continuation for a link to the merge that MergeTicket would
	// continue, with the same checks and rules, and asks for no ticket. It ignores
	// p.Continuation, and status 404 also means that the pending merge is of another
	// version than p.VersionID. The caller checks read access again after it. The page of a pull request has the merge form and the link only if
	// MergePull, MergeTicket, MergeLink and StorageOrigin are all set.
	MergeLink func(ctx context.Context, c *client.Client, p MergeContinuation) (continuation string, err error)

	// ListReviewer lists the visitor as a reviewer in a repository or renews the
	// listing, and WithdrawReviewer removes it. They are set or nil together with
	// AddComment, and their rules are the same, except that status 409 means that
	// the key was used for another request, and 422 that the visitor has no profile.
	ListReviewer     func(ctx context.Context, c *client.Client, p ListingPost) error
	WithdrawReviewer func(ctx context.Context, c *client.Client, p ListingPost) error

	// ReadReviewers returns the handles of a page of a pull request's reviewers, or
	// of a search among the listed people. It is set or nil together with
	// AddComment. The rules for access, errors and cursors are those of ListPulls,
	// and the visitor needs write access. Status 403 means that they lack it or an
	// account, 404 also that they can't read the repository, and 422 that the prefix
	// or the cursor is malformed. Its errors never hold a handle or the search.
	ReadReviewers func(ctx context.Context, c *client.Client, q ReviewerQuery) (handles []string, next string, err error)

	// AssignReviewer assigns a listed person to an open pull request, and
	// RemoveReviewer removes an assignment. They are set or nil together with
	// ReadReviewers, and their rules are those of AddComment, except that status 409
	// means that the form changed nothing. The refusal wraps ErrMerging if a merge is
	// pending, and ErrMerged if the pull request is merged. Otherwise the pull request
	// is closed or the key was used for another request. Status 422 means that the
	// person can't be assigned, without the reason. A removal has
	// status 404 also if the person isn't assigned. Their errors never hold a handle.
	AssignReviewer func(ctx context.Context, c *client.Client, p AssignmentPost) error
	RemoveReviewer func(ctx context.Context, c *client.Client, p AssignmentPost) error

	// LoginKey seals the login cookie, and CSRFKey makes the form tokens.
	LoginKey, CSRFKey [32]byte

	Now func() time.Time
}

// Identity is what a verified ID token says about the person signing in. It
// holds no token, so it can go to code that must not see one. Claims must not
// be stored, logged or put in a cookie. See docs/adr/0082-forge-profiles.md.
type Identity struct {
	// Subject is the sub claim verbatim, without the issuer.
	Subject string

	// Claims holds the configured claim if it is a string. If that claim is
	// email, it also holds email_verified if that is a boolean.
	Claims map[string]any
}

// loginState is what the callback needs from the start of the login.
type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Expires  int64  `json:"expires"`

	// To is the page that the sign-in leads back to, or "" for the front page.
	To string `json:"to,omitempty"`
}

// session is the content of a session cookie.
type session struct{ id, secret, digest string }

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // It never returns an error.
	return base64url.EncodeToString(b)
}

// secretDigest returns the digest that storage knows a session's secret by.
func secretDigest(secret string) (string, error) {
	b, err := base64url.DecodeString(secret)
	if err != nil || len(b) != 32 {
		return "", errSession
	}
	sum := sha256.Sum256(b)
	return base64url.EncodeToString(sum[:]), nil
}

func newSession(id, secret string) (*session, error) {
	digest, err := secretDigest(secret)
	if err != nil || !sessionID.MatchString(id) {
		return nil, errSession
	}
	return &session{id: id, secret: secret, digest: digest}, nil
}

func (s *session) cookie() string { return s.id + "." + s.secret }

// cookieValue returns the value of the request's only cookie with this name. It
// returns http.ErrNoCookie if the request has none, and errCookie if it has a
// malformed one or more than one.
func cookieValue(r *http.Request, name string) (string, error) {
	// CookiesNamed drops malformed cookies, and all of them when there are too
	// many, so the occurrences are counted in the header itself.
	sent := 0
	for _, line := range r.Header.Values("Cookie") {
		for part := range strings.SplitSeq(line, ";") {
			if got, _, _ := strings.Cut(part, "="); strings.TrimSpace(got) == name {
				sent++
			}
		}
	}
	if sent == 0 {
		return "", http.ErrNoCookie
	}
	cookies := r.CookiesNamed(name)
	if sent != 1 || len(cookies) != 1 {
		return "", errCookie
	}
	return cookies[0].Value, nil
}

// session returns the session of the request's cookie, which storage hasn't
// checked. It returns nil for a request without the cookie, and errSession for
// a malformed or repeated one, so a bad cookie never counts as an anonymous
// request.
func (h *handler) session(r *http.Request) (*session, error) {
	if h.auth == nil {
		return nil, nil
	}
	value, err := cookieValue(r, sessionCookie)
	if errors.Is(err, http.ErrNoCookie) {
		return nil, nil
	}
	id, secret, ok := strings.Cut(value, ".")
	if err != nil || !ok {
		return nil, errSession
	}
	return newSession(id, secret)
}

// authenticate returns the handler to serve r with. It has a client with a
// fresh token for a signed-in request, and is h itself for an anonymous one.
func (h *handler) authenticate(ctx context.Context, r *http.Request) (*handler, error) {
	s, err := h.session(r)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return h, nil
	}
	c, err := h.sessionClient(ctx, s)
	if err != nil {
		return nil, err
	}
	signedIn := *h
	signedIn.client, signedIn.signedIn = c, true
	return &signedIn, nil
}

// sessionClient exchanges s for a read token and returns a client that uses it.
// It returns errSession if storage refuses the session.
func (h *handler) sessionClient(ctx context.Context, s *session) (*client.Client, error) {
	tok, err := h.auth.Sessions.Token(ctx, s.id, s.digest)
	if statusCode(err) == http.StatusUnauthorized {
		return nil, errSession
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnavailable, err)
	}
	return h.client.WithToken(tok), nil
}

// csrfToken returns the form token of a session.
func (a *Auth) csrfToken(s *session) string {
	m := hmac.New(sha512.New384, a.CSRFKey[:])
	m.Write([]byte(s.cookie()))
	return base64url.EncodeToString(m.Sum(nil))
}

// validToken reports whether got is the form token of s.
func (a *Auth) validToken(s *session, got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.csrfToken(s))) == 1
}

func (a *Auth) loginAEAD() (cipher.AEAD, error) {
	block, err := aes.NewCipher(a.LoginKey[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (a *Auth) sealLogin(ls loginState) (string, error) {
	aead, err := a.loginAEAD()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(ls)
	if err != nil {
		return "", err
	}
	return base64url.EncodeToString(aead.Seal(nil, nil, b, []byte(loginCookie))), nil // #nosec G407 -- NewGCMWithRandomNonce generates the nonce and requires nil here.
}

// openLogin returns the login of the request's cookie, or false when the
// cookie is missing, malformed, repeated, forged or expired.
func (a *Auth) openLogin(r *http.Request) (loginState, bool) {
	value, err := cookieValue(r, loginCookie)
	if err != nil || len(value) > maxLoginCookie {
		return loginState{}, false
	}
	sealed, err := base64url.DecodeString(value)
	if err != nil {
		return loginState{}, false
	}
	aead, err := a.loginAEAD()
	if err != nil {
		return loginState{}, false
	}
	b, err := aead.Open(nil, nil, sealed, []byte(loginCookie))
	if err != nil {
		return loginState{}, false
	}
	var ls loginState
	if err := json.Unmarshal(b, &ls); err != nil {
		return loginState{}, false
	}
	ok := ls.State != "" && ls.Nonce != "" && ls.Verifier != "" && a.Now().Before(time.Unix(ls.Expires, 0))
	return ls, ok
}

// setCookie sets a cookie, and deletes it when maxAge is negative.
func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func redirect(w http.ResponseWriter, target string) {
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusSeeOther)
}

// login starts the authorization code flow. Its state is in a sealed cookie,
// so any pod can serve the callback.
func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	ls := loginState{
		State: randomString(), Nonce: randomString(), Verifier: randomString(),
		Expires: h.auth.Now().Add(loginLifetime).Unix(),
	}
	if to := r.URL.Query()["to"]; len(to) == 1 {
		ls.To = signInTarget(to[0])
	}
	v, err := h.auth.sealLogin(ls)
	if err == nil && len(v) > maxLoginCookie {
		ls.To = ""
		v, err = h.auth.sealLogin(ls)
	}
	if err != nil {
		h.fail(w, r, fmt.Errorf("%w: seal login: %w", errUnavailable, err))
		return
	}
	setCookie(w, loginCookie, v, int(loginLifetime.Seconds()))
	redirect(w, h.auth.AuthCodeURL(ls.State, ls.Nonce, ls.Verifier))
}

// callback ends the authorization code flow and starts a session.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	ls, ok := h.auth.openLogin(r)
	q := r.URL.Query()

	// A mismatch leaves the cookie, so a stray request can't cancel a login.
	if !ok || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(ls.State)) != 1 {
		h.fail(w, r, fmt.Errorf("%w: no login matches the callback", ErrSignInRefused))
		return
	}
	setCookie(w, loginCookie, "", -1)
	if q.Has("error") || q.Get("code") == "" {
		h.fail(w, r, fmt.Errorf("%w: the identity provider sent no code", ErrSignInRefused))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), apiTimeout)
	defer cancel()
	s, maxAge, err := h.createSession(ctx, q.Get("code"), ls)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	setCookie(w, sessionCookie, s.cookie(), maxAge)
	redirect(w, cmp.Or(ls.To, "/"))
}

// signInTarget returns to if a sign-in can lead back there, and "" otherwise. It must be
// a page of this host that only shows something. The path is checked as the router sees
// it, and one that a browser or the router would change is refused.
func signInTarget(to string) string {
	// A browser ends the path at a #, and ParseRequestURI doesn't. The cookie holds only
	// valid UTF-8.
	if len(to) > maxLoginCookie || localPath(to) != to || strings.Contains(to, "#") || !utf8.ValidString(to) {
		return ""
	}
	u, err := url.ParseRequestURI(to)
	if err != nil || to == "/" {
		return ""
	}
	// The router splits the escaped path and then decodes each segment. A proxy can decode
	// the path first.
	decoded, routed := strings.Split(u.Path[1:], "/"), strings.Split(u.EscapedPath()[1:], "/")
	for i, s := range routed {
		if routed[i], err = url.PathUnescape(s); err != nil {
			return ""
		}
	}
	for i, s := range decoded {
		// A path in a repository ends with a slash at its root.
		if s == "." || s == ".." || s == "" && i < len(decoded)-1 {
			return ""
		}
	}
	for _, s := range [][]string{decoded, routed} {
		// /{org}/{repo}/pulls/{id}/merge/{continuation} continues a merge.
		if s[0] == "-" && u.EscapedPath() != "/-/profile" || len(s) > 4 && s[2] == "pulls" && s[4] == "merge" {
			return ""
		}
	}
	return to
}

// loginURL returns the link to sign in from the page of r, which leads back there if it
// can.
func loginURL(r *http.Request) string {
	if r.Method == http.MethodGet {
		if to := signInTarget(r.URL.RequestURI()); to != "" {
			return "/-/login?" + url.Values{"to": {to}}.Encode()
		}
	}
	return "/-/login"
}

// createSession redeems code, starts a session and assigns the user's profile.
// It returns the session and its remaining lifetime in seconds.
func (h *handler) createSession(ctx context.Context, code string, ls loginState) (*session, int, error) {
	idToken, identity, err := h.auth.Redeem(ctx, code, ls.Nonce, ls.Verifier)
	if errors.Is(err, ErrSignInRefused) {
		return nil, 0, err
	}
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errUnavailable, err)
	}

	secret := randomString()
	digest, err := secretDigest(secret)
	if err != nil {
		return nil, 0, err
	}
	// A failed create is never sent again, because it may have taken effect.
	create := h.auth.Sessions.Create
	if h.auth.AddComment != nil {
		create = h.auth.Sessions.CreateWithWrite
	}
	id, expires, err := create(ctx, idToken, ls.Nonce, digest)
	if errors.Is(err, client.ErrSignInRefused) {
		return nil, 0, errNoAccess
	}
	if statusCode(err) == http.StatusUnauthorized {
		return nil, 0, fmt.Errorf("%w: storage refused the ID token", ErrSignInRefused)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("%w: create session: %w", errUnavailable, err)
	}
	s, err := newSession(id, secret)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: storage answered with an unusable session", errUnavailable)
	}

	// After a refusal the session is unusable, because its secret is dropped here.
	if err := h.signInProfile(ctx, s, identity); err != nil {
		return nil, 0, err
	}

	// The profile step takes time, so the lifetime is measured after it.
	maxAge := int(expires.Sub(h.auth.Now()).Seconds())
	if maxAge <= 0 {
		return nil, 0, fmt.Errorf("%w: the new session has expired", errUnavailable)
	}
	return s, maxAge, nil
}

// logout ends the session in storage, and only then clears the cookie. A
// failure leaves the cookie, so the visitor can try again.
func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	if !h.auth.sameOrigin(r) {
		h.fail(w, r, errForbidden)
		return
	}
	s, err := h.session(r)
	if err == nil && s == nil {
		redirect(w, "/") // Already signed out, for example by a double click.
		return
	}
	if err != nil {
		h.fail(w, r, errForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxLogoutBody)
	if err := r.ParseForm(); err != nil {
		h.fail(w, r, errForbidden)
		return
	}
	// PostForm leaves out the query, where a token could reach a log.
	got := r.PostForm["csrf"]
	if len(got) != 1 || !h.auth.validToken(s, got[0]) {
		h.fail(w, r, errForbidden)
		return
	}

	// A visitor who closes the page still wants to be signed out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), apiTimeout)
	defer cancel()
	if err := h.auth.Sessions.End(ctx, s.id, s.digest); err != nil {
		h.fail(w, r, fmt.Errorf("%w: %w", errLogout, err))
		return
	}
	setCookie(w, sessionCookie, "", -1)
	redirect(w, "/")
}

// sameOriginSite is the Sec-Fetch-Site header of a request from the forge's own page.
const sameOriginSite = "same-origin"

// sameOrigin reports whether a page of the forge sent r. The pages' referrer
// policy makes browsers send a null Origin with their own forms, which counts
// only together with Fetch Metadata.
func (a *Auth) sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	for _, o := range origins {
		if o != "null" && o != a.Origin {
			return false
		}
	}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 {
		return len(site) == 1 && site[0] == sameOriginSite
	}
	return len(origins) == 1 && origins[0] == a.Origin
}

// failAuth returns the status and the page for an error of sign-in, sign-out,
// a session, a page that needs one, or the profile or organizations page, and false for any
// other error.
func failAuth(err error) (int, *view, bool) {
	v := &view{Template: errorPage}
	switch {
	case errors.Is(err, errSession):
		v.Title, v.Message, v.OfferSignIn = "Session ended", "Your session has expired or is no longer valid. Sign in again to continue.", true
		return http.StatusUnauthorized, v, true
	case errors.Is(err, errSignIn):
		// The header of an anonymous visitor's page has the sign-in link.
		v.Title, v.Message = signInRequired, "Sign in to see this page. Pull requests and reviewer listings are shown only to signed-in users, also for public repositories."
		return http.StatusUnauthorized, v, true
	case errors.Is(err, ErrSignInRefused):
		v.Title, v.Message, v.OfferSignIn = "Sign-in failed", "You aren't signed in. Start the sign-in again.", true
		return http.StatusBadRequest, v, true
	case errors.Is(err, errNoAccess):
		v.Title, v.Message = "Access refused", "Your identity was confirmed, but you can't sign in to this site right now. Contact an administrator if you need access."
		return http.StatusForbidden, v, true
	case errors.Is(err, errForbidden):
		v.Title, v.Message = "Sign-out refused", "The request didn't come from a current page of this site. Reload a page and sign out from there."
		return http.StatusForbidden, v, true
	case errors.Is(err, errLogout):
		v.Title, v.Message = "Sign-out not confirmed", "You may still be signed in. Use Sign out to try again."
		if statusCode(err) == http.StatusUnauthorized {
			v.Message = "Storage rejected this session. Sign in again to continue. Contact an administrator if you need to confirm sign-out."
			v.OfferSignIn = true
		}
		return http.StatusServiceUnavailable, v, true
	case errors.Is(err, errUnavailable):
		v.Title, v.Message = "Sign-in unavailable", "Your sign-in can't be checked right now. Try again in a few seconds."
		return http.StatusServiceUnavailable, v, true
	case errors.Is(err, errProfileDenied):
		v.Title, v.Message = "Access denied", "You aren't allowed to read your profile."
		return http.StatusForbidden, v, true
	case errors.Is(err, errNoProfile):
		v.Title, v.Message = "No profile", "You have no profile. Contact an administrator if you expected one."
		return http.StatusNotFound, v, true
	case errors.Is(err, errProfileUnavailable):
		v.Title, v.Message = "Profile unavailable", "Your profile can't be read right now. Try again in a few seconds."
		return http.StatusServiceUnavailable, v, true
	case errors.Is(err, errOrganizationsSignIn):
		// As for errSignIn, the header has the sign-in link.
		v.Title, v.Message = signInRequired, "Sign in to see your organizations and teams."
		return http.StatusUnauthorized, v, true
	case errors.Is(err, errOrganizationsDenied):
		v.Title, v.Message = "Access denied", "You aren't allowed to read your organization memberships."
		return http.StatusForbidden, v, true
	case errors.Is(err, errOrganizationsUnavailable):
		v.Title, v.Message = "Organizations unavailable", "Your organization memberships can't be read right now. Try again in a few seconds."
		return http.StatusServiceUnavailable, v, true
	}
	return 0, nil, false
}
