package webui

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// signersTimeout bounds the lookup of the signers' handles, because a page is
	// useful without them.
	signersTimeout = time.Second

	// detailsTimeout bounds the wait for tags with their signatures and branches with
	// their commits. The page falls back to the refs, which need no git.
	detailsTimeout = 5 * time.Second
)

// signature is what a page says about the signature of a commit or a tag. See
// docs/adr/0104-ssh-commit-signatures.md.
type signature struct {
	// ID is the ID of the popover, and Kind is "commit" or "tag".
	ID, Kind string

	// Label is empty if the signature couldn't be checked, and Text says what the
	// check found.
	Label, Text string

	// Handle is the signer's, and only signed-in visitors see it.
	Handle, Fingerprint, Algorithm string

	account string
}

// signature returns what to show for the result s, or nil for an unsigned object
// and for storage that is too old to check.
func (v *view) signature(s *storageapiv1.SignatureResult, kind string) *signature {
	if s == nil || s.State == storageapiv1.SignatureResultStateNone {
		return nil
	}
	sig := &signature{ID: "signature-" + strconv.Itoa(len(v.signatures)), Kind: kind, Label: "Unverified"}
	switch s.State {
	case storageapiv1.SignatureResultStateVerified:
		sig.Label, sig.Text = "Signed", "The signature is valid, and its key is registered to an account."
	case storageapiv1.SignatureResultStateUnknownKey:
		sig.Text = "The signature is valid, but its key isn't registered to an account. It may have been removed."
	case storageapiv1.SignatureResultStateInvalid:
		sig.Text = "The signature isn't valid for this " + kind + "."
	case storageapiv1.SignatureResultStateUnsupported:
		sig.Text = "This kind of signature isn't supported."
	case storageapiv1.SignatureResultStateNone, storageapiv1.SignatureResultStateUnavailable:
		fallthrough
	default: // Also a state that this build doesn't know.
		sig.Label, sig.Text = "", "The signature couldn't be checked."
	}
	if s.Fingerprint != nil {
		sig.Fingerprint = v.plain(*s.Fingerprint)
	}
	if s.Algorithm != nil {
		sig.Algorithm = v.plain(*s.Algorithm)
	}
	if s.State == storageapiv1.SignatureResultStateVerified && s.AccountId != nil {
		sig.account = *s.AccountId
	}
	v.signatures = append(v.signatures, sig)
	return sig
}

// nameSigners adds the handles of the signers to the page. Storage names their
// accounts only to signed-in visitors.
func (h *handler) nameSigners(ctx context.Context, v *view) {
	if !h.signedIn || h.auth.LookupProfiles == nil {
		return
	}
	var accounts []string
	seen := map[string]bool{"": true}
	for _, s := range v.signatures {
		if !seen[s.account] {
			seen[s.account] = true
			accounts = append(accounts, s.account)
		}
	}
	if len(accounts) == 0 {
		return
	}
	lookupCtx, cancel := context.WithTimeout(ctx, signersTimeout)
	defer cancel()
	handles, err := h.auth.LookupProfiles(lookupCtx, accounts)
	if err != nil {
		// The browser may be gone, as in fail.
		if ctx.Err() == nil {
			h.log.WarnContext(ctx, "read the handles of signers", "error", err)
		}
		return
	}
	for _, s := range v.signatures {
		if handle := handles[s.account]; handle != "" {
			s.Label, s.Handle = "Verified", handle
		}
	}
}

// refList is a page of refs. signed holds the results for the signatures of tags and
// taggers the people who made them, by full name, and commits the commits at the tips of
// branches by ID.
type refList struct {
	*client.RefPage
	signed  map[string]storageapiv1.SignatureResult
	taggers map[string]storageapiv1.Signature
	commits map[string]storageapiv1.Commit
}

// listRefs reads a page of refs. It leaves out the signatures and the commits if
// storage is too old, too busy or too slow for them.
func (h *handler) listRefs(ctx context.Context, repo *storageapiv1.Repository, q client.RefQuery) (*refList, error) {
	detailsCtx, cancel := context.WithTimeout(ctx, detailsTimeout)
	defer cancel()
	var err error
	failure := "read commits of branches"
	if strings.HasPrefix(q.Prefix, "refs/tags/") {
		failure = "read signatures of tags"
		var tags *client.TagPage
		if tags, err = h.client.ListTags(detailsCtx, repo.Org, repo.Name, q); err == nil {
			list := &refList{RefPage: &client.RefPage{Next: tags.Next}, signed: make(map[string]storageapiv1.SignatureResult, len(tags.Tags)), taggers: map[string]storageapiv1.Signature{}}
			for _, t := range tags.Tags {
				list.Refs = append(list.Refs, storageapiv1.Ref{Name: t.Name, NameRaw: t.NameRaw, Oid: t.Oid})
				list.signed[string(t.NameRaw)] = t.Signature
				if t.Tagger != nil {
					list.taggers[string(t.NameRaw)] = *t.Tagger
				}
			}
			return list, nil
		}
	} else {
		var branches *client.BranchPage
		if branches, err = h.client.ListBranches(detailsCtx, repo.Org, repo.Name, q); err == nil {
			return &refList{RefPage: &client.RefPage{Refs: branches.Branches, Next: branches.Next}, commits: branches.Commits}, nil
		}
	}
	if statusCode(err) != http.StatusNotFound && ctx.Err() == nil {
		h.log.WarnContext(ctx, failure, "error", err)
	}
	page, err := h.client.ListRefs(ctx, repo.Org, repo.Name, q)
	return &refList{RefPage: page}, err
}
