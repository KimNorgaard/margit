package storageapi

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/signerproof"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxSignerRequests bounds the requests about signer keys that run at once,
// because each can read an 8 MiB directory and an 8 MiB object of keys.
const maxSignerRequests = 4

// errProof means the caller didn't prove to hold the key.
var errProof = errors.New("storageapi: signer key proof refused")

// errForbidden means the caller may not change this signer key.
var errForbidden = errors.New("storageapi: forbidden")

// actorAccounts finds the account of a caller.
type actorAccounts interface {
	// ActorAccount returns the ID of the account of a human actor from the live
	// directory. It fails with accounts.ErrUnbound for an actor without one, and
	// with accounts.ErrActorRefused if the directory no longer accepts the actor's
	// credential.
	ActorAccount(ctx context.Context, a wal.Actor) (string, error)
}

// withSigner runs f with the caller's account ID, while it holds a slot of
// h.signers. It answers the request if the caller has no account, and if f fails.
func (h *handler) withSigner(w http.ResponseWriter, r *http.Request, c *call, f func(accountID string) error) {
	if h.ActorAccounts == nil {
		h.error(w, r, http.StatusNotImplemented, "accounts are not enabled on this server")
		return
	}
	timer := time.NewTimer(readWait)
	defer timer.Stop()
	select {
	case h.signers <- struct{}{}:
		defer func() { <-h.signers }()
	case <-timer.C:
		h.Log.WarnContext(r.Context(), "storage api: signer key request refused, no free slot", "route", r.Pattern)
		h.busy(w, r, "too many requests about signer keys on this server, try again later")
		return
	case <-r.Context().Done():
		return
	}
	id, err := h.ActorAccounts.ActorAccount(r.Context(), c.actor(r))
	if err == nil {
		err = f(id)
	}
	switch {
	case err == nil:
	case errors.Is(err, accounts.ErrActorRefused):
		h.refusals.Unauthenticated(r.Context(), r.Pattern, &authn.RefusedError{
			Subject: c.principal.Subject, TokenID: c.principal.TokenID, Reason: "refused by the account directory",
		})
		h.unauthorized(w, r)
	case errors.Is(err, accounts.ErrUnbound), errors.Is(err, errForbidden):
		h.refusals.Denied(r.Context(), r.Pattern, "", c.principal)
		h.error(w, r, http.StatusForbidden, "forbidden")
	case errors.Is(err, errProof):
		h.error(w, r, http.StatusUnprocessableEntity, "proof must be a signature by the key for this server's URL and your account ID")
	case errors.Is(err, signerkeys.ErrNotFound):
		h.error(w, r, http.StatusNotFound, "signer key not found")
	case errors.Is(err, signerkeys.ErrOwned):
		h.error(w, r, http.StatusConflict, "the key belongs to another account")
	case errors.Is(err, signerkeys.ErrLimit):
		h.error(w, r, http.StatusUnprocessableEntity, "the account or the server can hold no more signer keys")

	// An unknown outcome can wrap a failed read, so it comes first.
	case errors.Is(err, signerkeys.ErrUnknownOutcome):
		h.Log.WarnContext(r.Context(), "storage api: outcome unknown", "route", r.Pattern, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the server could not establish the outcome, so send the request again")
	case errors.Is(err, signerkeys.ErrUnavailable):
		h.Log.WarnContext(r.Context(), "storage api: signer keys unavailable", "route", r.Pattern, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "signer keys are unavailable")
	default:
		h.fail(w, r, err)
	}
}

// listSignerKeys answers the caller's own keys. See
// docs/adr/0104-ssh-commit-signatures.md.
func (h *handler) listSignerKeys(w http.ResponseWriter, r *http.Request, c *call) {
	h.withSigner(w, r, c, func(accountID string) error {
		keys, err := h.SignerKeys.ByAccount(r.Context(), accountID)
		if err != nil {
			return err
		}
		out := &storageapiv1.SignerKeyList{SignerKeys: make([]storageapiv1.SignerKey, 0, len(keys))}
		for _, k := range keys {
			out.SignerKeys = append(out.SignerKeys, *toSignerKey(k))
		}
		h.write(w, r, http.StatusOK, out)
		return nil
	})
}

// addSignerKey adds a key that the caller proves to hold.
func (h *handler) addSignerKey(w http.ResponseWriter, r *http.Request, c *call) {
	var req storageapiv1.AddSignerKeyRequest
	if !h.decode(w, r, &req) {
		return
	}
	key, err := sshsig.ParseKey(req.PublicKey)
	switch {
	case errors.Is(err, sshsig.ErrUnsupported):
		h.error(w, r, http.StatusUnprocessableEntity, "public_key has an algorithm or a size that margit doesn't accept")
		return
	case err != nil:
		h.error(w, r, http.StatusUnprocessableEntity, "public_key must be one SSH public key on one line")
		return
	case utf8.RuneCountInString(req.Title) > signerkeys.MaxTitle || !validTitle(req.Title):
		h.error(w, r, http.StatusUnprocessableEntity, "title must have at most 100 characters and no control characters")
		return
	}
	h.withSigner(w, r, c, func(accountID string) error {
		msg, err := signerproof.Message(h.PublicURL, accountID)
		if err != nil {
			return err
		}
		if by, err := sshsig.Verify([]byte(req.Proof), msg, signerproof.Namespace); err != nil || by != key {
			return errProof
		}
		k, added, err := h.SignerKeys.Add(r.Context(), c.actor(r), accountID, key, req.Title)
		if err != nil {
			return err
		}
		status := http.StatusOK
		if added {
			status = http.StatusCreated
		}
		h.write(w, r, status, toSignerKey(k))
		return nil
	})
}

// removeSignerKey removes the caller's own key, or anyone's for a host
// administrator. To anyone else, a key of another account doesn't exist.
func (h *handler) removeSignerKey(w http.ResponseWriter, r *http.Request, c *call) {
	own, err := h.Authz.Check(r.Context(), c.principal, c.accountID, authz.WriteSelf, authz.Resource{})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	admin, err := h.Authz.Check(r.Context(), c.principal, c.accountID, authz.HostAdmin, authz.Resource{})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !own && !admin {
		h.refusals.Denied(r.Context(), r.Pattern, "", c.principal)
		h.error(w, r, http.StatusForbidden, "forbidden")
		return
	}
	var f sshsig.Fingerprint
	b, err := base64.RawURLEncoding.Strict().DecodeString(r.PathValue("fingerprint"))
	if err != nil || len(b) != len(f) {
		h.error(w, r, http.StatusNotFound, "signer key not found")
		return
	}
	copy(f[:], b)
	h.withSigner(w, r, c, func(accountID string) error {
		k, _, err := h.SignerKeys.Remove(r.Context(), c.actor(r), f, func(owner string) (byAdmin bool, err error) {
			switch {
			case owner != accountID && !admin:
				return false, signerkeys.ErrNotFound
			case owner == accountID && !own:
				return false, errForbidden
			}
			return owner != accountID, nil
		})
		if err != nil {
			return err
		}
		h.write(w, r, http.StatusOK, toSignerKey(k))
		return nil
	})
}

// validTitle reports whether s has no control characters, and none that change the
// direction of the text around it.
func validTitle(s string) bool {
	return !slices.ContainsFunc([]rune(s), func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
	})
}

func toSignerKey(k *margitv1.SignerKey) *storageapiv1.SignerKey {
	return &storageapiv1.SignerKey{
		Fingerprint: fingerprint(k.GetFingerprint()), Algorithm: k.GetAlgorithm(), Title: k.GetTitle(),
		AddedAt: k.GetAddedAt().AsTime().UTC(), RemovedAt: timestamp(k.GetRemovedAt()),
	}
}

// fingerprint returns the digest b as ssh-keygen prints it.
func fingerprint(b []byte) string {
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(b)
}

// signerKeyEvent sets the body of out if e is about signer keys.
func signerKeyEvent(out *storageapiv1.AuditEvent, e *margitv1.AuditEvent) {
	change := func(k interface {
		GetFingerprint() []byte
		GetAlgorithm() string
		GetAccountId() string
		GetDirectoryId() string
		GetGeneration() uint64
	},
	) *storageapiv1.AuditSignerKeyChange {
		return &storageapiv1.AuditSignerKeyChange{
			Fingerprint: fingerprint(k.GetFingerprint()), Algorithm: k.GetAlgorithm(), AccountId: k.GetAccountId(),
			DirectoryId: k.GetDirectoryId(), Generation: k.GetGeneration(),
		}
	}
	switch b := e.GetBody().(type) {
	case *margitv1.AuditEvent_SignerKeyAdded:
		out.SignerKeyAdded = change(b.SignerKeyAdded)
	case *margitv1.AuditEvent_SignerKeyRemoved:
		out.SignerKeyRemoved = change(b.SignerKeyRemoved)
	case *margitv1.AuditEvent_SignerKeysInitialized:
		out.SignerKeysInitialized = &storageapiv1.AuditSignerKeysWrite{DirectoryId: b.SignerKeysInitialized.GetDirectoryId(), Generation: 1}
	case *margitv1.AuditEvent_SignerKeysSigned:
		out.SignerKeysSigned = &storageapiv1.AuditSignerKeysWrite{DirectoryId: b.SignerKeysSigned.GetDirectoryId(), Generation: b.SignerKeysSigned.GetGeneration()}
	case *margitv1.AuditEvent_SignerKeysRestored:
		s := b.SignerKeysRestored
		restored := &storageapiv1.AuditSignerKeysRestored{
			DirectoryId: s.GetDirectoryId(), Generation: s.GetGeneration(), CopySha256: hex.EncodeToString(s.GetCopySha256()),
			RemovedFingerprints: make([]string, 0, len(s.GetRemovedFingerprints())),
		}
		for _, f := range s.GetRemovedFingerprints() {
			restored.RemovedFingerprints = append(restored.RemovedFingerprints, fingerprint(f))
		}
		out.SignerKeysRestored = restored
	}
}
