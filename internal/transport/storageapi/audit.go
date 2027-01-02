package storageapi

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// listAudit answers a page of the audit log in key order, which for events
// is time order. The cursor is the key, without audit/, of the last object
// returned, and the next page lists after it.
func (h *handler) listAudit(w http.ResponseWriter, r *http.Request, _ *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "limit must be an integer from 1 to 100")
		return
	}
	// An object at audit/ itself, such as a folder marker, has no ID to page
	// past, so the list starts after it.
	after := audit.Prefix
	if s := q.Get("since"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			h.error(w, r, http.StatusUnprocessableEntity, "since must be an RFC 3339 time")
			return
		}
		// Every key of an event in t's millisecond or later sorts after the
		// ULID's time part alone.
		if t.UnixMilli() >= 0 {
			after = audit.Prefix + ulid.New(t)[:10]
		}
	}
	if c := q.Get("cursor"); c != "" {
		after = audit.Prefix + c
	}

	list := &storageapiv1.AuditEventList{}
	last := ""
	for e, err := range h.Store.ListAfter(r.Context(), audit.Prefix, after) {
		if err != nil {
			h.fail(w, r, err)
			return
		}
		ev, err := h.auditEvent(r.Context(), e.Key)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		list.Events = append(list.Events, *ev)
		last = e.Key[len(audit.Prefix):]
		if len(list.Events) == limit {
			break
		}
	}
	if len(list.Events) == limit {
		setNext(w, r, limit, last, nil)
	}
	h.write(w, r, http.StatusOK, list)
}

// getAudit answers one event. Only a ULID names one, so a corrupt object at
// another key shows only in the list.
func (h *handler) getAudit(w http.ResponseWriter, r *http.Request, _ *call) {
	id := r.PathValue("id")
	if !ulid.Valid(id) {
		h.error(w, r, http.StatusNotFound, "event not found")
		return
	}
	ev, err := h.auditEvent(r.Context(), audit.Prefix+id)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
		h.error(w, r, http.StatusNotFound, "event not found")
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusOK, ev)
	}
}

// auditEvent reads the object at key. An object that fails its checks is an
// event marked corrupt, so junk under audit/ can't stop audit reads. Any
// other error, such as a store error, fails, so a valid event is never shown
// as corrupt.
func (h *handler) auditEvent(ctx context.Context, key string) (*storageapiv1.AuditEvent, error) {
	se, e, err := audit.Read(ctx, h.Store, h.Verifier, key)
	if errors.Is(err, audit.ErrCorrupt) || errors.Is(err, signing.ErrSignature) {
		return &storageapiv1.AuditEvent{Id: key[len(audit.Prefix):], Corrupt: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return toAuditEvent(se, e), nil
}

func toAuditEvent(se *margitv1.SignedAuditEvent, e *margitv1.AuditEvent) *storageapiv1.AuditEvent {
	out := &storageapiv1.AuditEvent{
		Id: e.GetId(), Time: timestamp(e.GetTime()), Actor: e.GetActor(), ActorTokenId: e.GetActorTokenId(), RequestId: e.GetRequestId(),
		KeyIds: make([]string, 0, len(se.GetSignatures())),
	}
	for _, s := range se.GetSignatures() {
		out.KeyIds = append(out.KeyIds, s.GetKeyId())
	}
	switch b := e.GetBody().(type) {
	case *margitv1.AuditEvent_AccountDirectoryIntent:
		i := b.AccountDirectoryIntent
		intent := &storageapiv1.AuditAccountDirectoryIntent{
			DirectoryId: i.GetDirectoryId(), Epoch: i.GetEpoch(), Generation: i.GetGeneration(),
			WriterToken: hex.EncodeToString(i.GetWriterToken()), Mutation: i.GetMutation().String(),
		}
		m := i.GetMutation()
		bind := m == margitv1.AccountMutation_ACCOUNT_MUTATION_BIND
		if i != nil && bind {
			intent.Issuer, intent.Subject = &i.Issuer, &i.Subject
		}
		if i != nil && (bind || m == margitv1.AccountMutation_ACCOUNT_MUTATION_SUSPEND || m == margitv1.AccountMutation_ACCOUNT_MUTATION_REACTIVATE) {
			intent.AccountId = &i.AccountId
		}
		out.AccountDirectoryIntent = intent
	case *margitv1.AuditEvent_SessionGrant:
		g := b.SessionGrant
		out.SessionGrant = &storageapiv1.AuditSessionGrant{
			SessionId: g.GetSessionId(), Subject: g.GetSubject(), Scopes: g.GetScopes(), Writable: g.GetWritable(), Expires: timestamp(g.GetExpires()),
		}
	case *margitv1.AuditEvent_SessionEndRequested:
		end := b.SessionEndRequested
		out.SessionEndRequested = &storageapiv1.AuditSessionEndRequested{SessionId: end.GetSessionId(), Subject: end.GetSubject()}
	case *margitv1.AuditEvent_SshLoginKeysChanged:
		out.SshLoginKeysChanged = sshLoginChange(b.SshLoginKeysChanged)
	case *margitv1.AuditEvent_SshLoginIssued:
		g := b.SshLoginIssued
		out.SshLoginIssued = &storageapiv1.AuditSSHLoginIssued{
			TokenId: g.GetTokenId(), Subject: g.GetSubject(), Scopes: g.GetScopes(), Expires: timestamp(g.GetExpires()),
		}
	case *margitv1.AuditEvent_RefPolicyGrant:
		g := b.RefPolicyGrant
		out.RefPolicyGrant = &storageapiv1.AuditRefPolicyGrant{
			Subject: g.GetSubject(), AccountId: g.GetAccountId(), TokenId: g.GetTokenId(),
			Org: g.GetOrg(), Repo: g.GetRepo(), RepoId: g.GetRepoId(),
			IssuedAt: timestamp(g.GetIssuedAt()), Expires: timestamp(g.GetExpires()),
		}
	case *margitv1.AuditEvent_ReviewGrant:
		g := b.ReviewGrant
		out.ReviewGrant = &storageapiv1.AuditReviewGrant{
			TokenId: g.GetTokenId(), Subject: g.GetSubject(), Scopes: g.GetScopes(), Expires: timestamp(g.GetExpires()), Purpose: g.GetPurpose().String(),
		}
	case *margitv1.AuditEvent_TokenIssued:
		out.TokenIssued = &storageapiv1.AuditTokenIssued{
			TokenId: b.TokenIssued.GetTokenId(), Subject: b.TokenIssued.GetSubject(),
			Scopes: b.TokenIssued.GetScopes(), Expires: timestamp(b.TokenIssued.GetExpires()),
		}
	case *margitv1.AuditEvent_TokenRevoked:
		out.TokenRevoked = &storageapiv1.AuditTokenRevoked{
			TokenId: b.TokenRevoked.GetTokenId(), Subject: b.TokenRevoked.GetSubject(), Before: timestamp(b.TokenRevoked.GetBefore()),
		}
	case *margitv1.AuditEvent_SigningKeyAdded:
		out.SigningKeyAdded = &storageapiv1.AuditSigningKeyAdded{
			KeyId: b.SigningKeyAdded.GetKeyId(), Algorithm: b.SigningKeyAdded.GetAlgorithm(),
		}
	case *margitv1.AuditEvent_OrganizationCreated:
		out.OrganizationCreated = &storageapiv1.AuditOrganizationCreated{
			OrgId: b.OrganizationCreated.GetOrgId(), Name: b.OrganizationCreated.GetName(),
		}
	case *margitv1.AuditEvent_SigningKeyRevoked:
		out.SigningKeyRevoked = &storageapiv1.AuditSigningKeyRevoked{
			KeyIds: b.SigningKeyRevoked.GetKeyIds(), Before: timestamp(b.SigningKeyRevoked.GetBefore()),
		}
	default:
		signerKeyEvent(out, e)
	}
	return out
}

func sshLoginChange(c *margitv1.SSHLoginKeysChanged) *storageapiv1.AuditSSHLoginKeysChanged {
	change := &storageapiv1.AuditSSHLoginKeysChanged{
		Operation: c.GetOperation().String(), DirectoryId: c.GetDirectoryId(), Epoch: c.GetEpoch(),
		Generation: c.GetGeneration(), GrantExpires: timestamp(c.GetGrantExpires()), Scopes: c.GetScopes(),
	}
	if len(c.GetFingerprint()) != 0 {
		change.Fingerprint = new(fingerprint(c.GetFingerprint()))
	}
	if c.GetAlgorithm() != "" {
		change.Algorithm = &c.Algorithm
	}
	if c.GetAccountId() != "" {
		change.AccountId = &c.AccountId
	}
	if c.GetGrantTokenId() != "" {
		change.GrantTokenId = &c.GrantTokenId
	}
	return change
}
