package storageapi

import (
	"context"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// listWAL answers a page of the repository's WAL, newest first. The cursor is
// the sequence number to continue below.
func (h *handler) listWAL(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "limit must be an integer from 1 to 100")
		return
	}
	head := c.snap.Manifest.GetSeq()
	from := head
	if s := q.Get("cursor"); s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil || n < 1 || n > head {
			h.error(w, r, http.StatusUnprocessableEntity, "invalid cursor")
			return
		}
		from = n - 1
	}
	entries, err := h.walEntries(r.Context(), c, from, limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if n := len(entries); n > 0 && entries[n-1].Seq > 1 {
		setNext(w, r, limit, strconv.FormatUint(entries[n-1].Seq, 10), nil)
	}
	h.write(w, r, http.StatusOK, &storageapiv1.WALEntryList{Entries: entries})
}

// getWAL answers one entry.
func (h *handler) getWAL(w http.ResponseWriter, r *http.Request, c *call) {
	seq, err := strconv.ParseUint(r.PathValue("seq"), 10, 64)
	if err != nil || seq < 1 || seq > c.snap.Manifest.GetSeq() {
		h.error(w, r, http.StatusNotFound, "entry not found")
		return
	}
	entries, err := h.walEntries(r.Context(), c, seq, 1)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.write(w, r, http.StatusOK, &entries[0])
}

// walEntries reads up to n entries from seq from down, newest first. It stops
// early before an entry that would pass maxPage, but reads at least one. It
// walks the manifest's entries, then the checkpoint chain, from the head, so
// a gap above from fails the request too. A gap is damage, because every
// committed entry stays on the chain.
func (h *handler) walEntries(ctx context.Context, c *call, from uint64, n int) ([]storageapiv1.WALEntry, error) {
	var refs []*margitv1.ObjectRef
	descs := c.snap.Manifest.GetEntries()
	older := c.snap.Manifest.GetCheckpoint()
	for want := c.snap.Manifest.GetSeq(); want >= 1 && len(refs) < n; {
		for i := len(descs) - 1; i >= 0 && want >= 1 && len(refs) < n; i-- {
			seq, err := entrySeq(c.repoID, descs[i])
			if err != nil {
				return nil, err
			}
			if seq != want {
				return nil, fmt.Errorf("storageapi: %s: entry %d where %d belongs", c.repoID, seq, want)
			}
			if seq <= from {
				refs = append(refs, descs[i])
			}
			want--
		}
		if want < 1 || len(refs) == n {
			break
		}
		if older == nil {
			return nil, fmt.Errorf("storageapi: %s: the chain doesn't reach entry %d", c.repoID, want)
		}
		cp, err := checkpoint.Read(ctx, h.Store, c.repoID, older)
		if err != nil {
			return nil, err
		}
		descs, older = cp.GetEntries(), cp.GetPrevious()
	}
	out := make([]storageapiv1.WALEntry, 0, len(refs))
	var size uint64
	for _, ref := range refs {
		if size += ref.GetSize(); size > maxPage && len(out) > 0 {
			break
		}
		se, e, err := wal.Read(ctx, h.Store, h.Verifier, c.repoID, ref)
		if err != nil {
			return nil, err
		}
		if err := wal.CheckAutomaticVersion(c.snap.Manifest, e); err != nil {
			return nil, fmt.Errorf("storageapi: entry %s %w", ref.GetKey(), err)
		}
		out = append(out, toWALEntry(se, e))
	}
	return out, nil
}

// entrySeq returns the sequence number in an entry's key,
// repos/<id>/wal/<seq>-<ulid>. wal.Read checks it against the signed entry.
func entrySeq(repoID string, ref *margitv1.ObjectRef) (uint64, error) {
	rest, ok := strings.CutPrefix(ref.GetKey(), "repos/"+repoID+"/wal/")
	digits, _, ok2 := strings.Cut(rest, "-")
	seq, err := strconv.ParseUint(digits, 10, 64)
	// Sequence numbers start at 1.
	if !ok || !ok2 || err != nil || seq == 0 {
		return 0, fmt.Errorf("storageapi: entry key %q has no sequence number", ref.GetKey())
	}
	return seq, nil
}

func toWALEntry(se *margitv1.SignedEntry, e *margitv1.Entry) storageapiv1.WALEntry {
	out := storageapiv1.WALEntry{
		EntryId: entryID(se), RepositoryId: e.GetRepoId(),
		Seq: e.GetSeq(), Actor: e.GetActor(), ActorTokenId: e.GetActorTokenId(), RequestId: e.GetRequestId(),
		Time: timestamp(e.GetTime()), KeyIds: make([]string, 0, len(se.GetSignatures())),
	}
	for _, s := range se.GetSignatures() {
		out.KeyIds = append(out.KeyIds, s.GetKeyId())
	}
	switch b := e.GetBody().(type) {
	case *margitv1.Entry_Push:
		// A merge shows its ref update like any push, and never its binding.
		p := &storageapiv1.WALPush{Updates: make([]storageapiv1.WALRefUpdate, 0, len(b.Push.GetUpdates()))}
		for _, u := range b.Push.GetUpdates() {
			p.Updates = append(p.Updates, storageapiv1.WALRefUpdate{
				Ref: validUTF8(u.GetRef()), RefRaw: u.GetRef(), OldOid: u.GetOldOid(), NewOid: u.GetNewOid(),
			})
		}
		out.Push = p
	case *margitv1.Entry_CreateRepository:
		cr := b.CreateRepository
		out.CreateRepository = &storageapiv1.WALCreateRepository{
			Org: cr.GetOrg(), Name: cr.GetName(), DefaultBranch: validUTF8(cr.GetDefaultBranch()),
		}
	case *margitv1.Entry_SetDefaultBranch:
		out.SetDefaultBranch = &storageapiv1.WALSetDefaultBranch{
			Old: validUTF8(b.SetDefaultBranch.GetOld()), New: validUTF8(b.SetDefaultBranch.GetNew()),
		}
	case *margitv1.Entry_SetVisibility:
		out.SetVisibility = &storageapiv1.WALSetVisibility{
			Old: visibility(b.SetVisibility.GetOld()), New: visibility(b.SetVisibility.GetNew()),
		}
	case *margitv1.Entry_EnableReview:
		out.EnableReview = &storageapiv1.WALEnableReview{Marker: b.EnableReview.GetMarker()}
	case *margitv1.Entry_RegisterPullRequest, *margitv1.Entry_RegisterVersion,
		*margitv1.Entry_Approve, *margitv1.Entry_Withdraw:
		// No API may show a pending registration, and storage can't tell whether
		// the forge published one. Approvals and withdrawals name a registered
		// version too. See docs/adr/0090-browser-review-actions.md.
	case *margitv1.Entry_CancelMerge:
		// The signed actor holds the forge's client ID. See
		// docs/adr/0101-forge-cancellation-actor.md.
		out.Actor = "forge"
	case *margitv1.Entry_RegisterAutomaticVersion:
		// The body is a registration, and the signed actor holds the forge's client
		// ID. See docs/adr/0112-automatic-pull-request-versions.md.
		out.Actor = "forge"
	case *margitv1.Entry_ReportCheck:
		// The log doesn't compare markers, so a result from before a restore would
		// look current. See docs/adr/0098-required-status-checks.md.
	}
	return out
}

// entryID returns the ID that a projector stores with its cursor. It covers every
// signature, including those that Verify skips, so the trusted keys don't affect
// it. Stored cursors hold it, so the bytes behind v1 can't change. See
// docs/adr/0115-wal-entry-id.md.
func entryID(se *margitv1.SignedEntry) string {
	h := sha512.New384()
	for _, s := range se.GetSignatures() {
		v := s.GetValue()
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(v))) // #nosec G115 -- a protobuf field is below 2 GiB.
		h.Write(n[:])
		h.Write(v)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))
}

func visibility(v margitv1.Visibility) string {
	if manifest.Public(v) {
		return public
	}
	return private
}
