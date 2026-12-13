package storageapi

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// listWAL answers a page of the repository's WAL, newest first. The cursor is
// the sequence number to continue below.
func (h *handler) listWAL(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q.Get("limit"))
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
	list := &storageapiv1.WALEntryList{Entries: []*storageapiv1.WALEntry{}}
	entries, err := h.walEntries(r.Context(), c, from, limit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	list.Entries = entries
	if n := len(entries); n == limit && entries[n-1].GetSeq() > 1 {
		setNext(w, r, limit, strconv.FormatUint(entries[n-1].GetSeq(), 10), nil)
	}
	h.write(w, r, http.StatusOK, list)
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
	h.write(w, r, http.StatusOK, entries[0])
}

// walEntries reads up to n entries from seq from down, newest first. It
// walks the manifest's entries, then the checkpoint chain, from the head, so
// a gap above from fails the request too. A gap is damage, because every
// committed entry stays on the chain.
func (h *handler) walEntries(ctx context.Context, c *call, from uint64, n int) ([]*storageapiv1.WALEntry, error) {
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
	out := make([]*storageapiv1.WALEntry, 0, len(refs))
	for _, ref := range refs {
		se, e, err := wal.Read(ctx, h.Store, h.Verifier, c.repoID, ref)
		if err != nil {
			return nil, err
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
	if !ok || !ok2 || err != nil {
		return 0, fmt.Errorf("storageapi: entry key %q has no sequence number", ref.GetKey())
	}
	return seq, nil
}

func toWALEntry(se *margitv1.SignedEntry, e *margitv1.Entry) *storageapiv1.WALEntry {
	out := &storageapiv1.WALEntry{
		Seq: e.GetSeq(), Actor: e.GetActor(), ActorTokenId: e.GetActorTokenId(), RequestId: e.GetRequestId(),
		KeyIds: make([]string, 0, len(se.GetSignatures())),
	}
	if e.GetTime() != nil {
		out.Time = timestamppb.New(e.GetTime().AsTime())
	}
	for _, s := range se.GetSignatures() {
		out.KeyIds = append(out.KeyIds, s.GetKeyId())
	}
	switch b := e.GetBody().(type) {
	case *margitv1.Entry_Push:
		p := &storageapiv1.WALPush{Updates: make([]*storageapiv1.WALRefUpdate, 0, len(b.Push.GetUpdates()))}
		for _, u := range b.Push.GetUpdates() {
			p.Updates = append(p.Updates, &storageapiv1.WALRefUpdate{
				Ref: validUTF8(u.GetRef()), RefRaw: u.GetRef(), OldOid: u.GetOldOid(), NewOid: u.GetNewOid(),
			})
		}
		out.Body = &storageapiv1.WALEntry_Push{Push: p}
	case *margitv1.Entry_CreateRepository:
		cr := b.CreateRepository
		out.Body = &storageapiv1.WALEntry_CreateRepository{CreateRepository: &storageapiv1.WALCreateRepository{
			Org: cr.GetOrg(), Name: cr.GetName(), DefaultBranch: validUTF8(cr.GetDefaultBranch()),
		}}
	case *margitv1.Entry_SetDefaultBranch:
		out.Body = &storageapiv1.WALEntry_SetDefaultBranch{SetDefaultBranch: &storageapiv1.WALSetDefaultBranch{
			Old: validUTF8(b.SetDefaultBranch.GetOld()), New: validUTF8(b.SetDefaultBranch.GetNew()),
		}}
	case *margitv1.Entry_SetVisibility:
		out.Body = &storageapiv1.WALEntry_SetVisibility{SetVisibility: &storageapiv1.WALSetVisibility{
			Old: visibility(b.SetVisibility.GetOld()), New: visibility(b.SetVisibility.GetNew()),
		}}
	}
	return out
}

func visibility(v margitv1.Visibility) string {
	if manifest.Public(v) {
		return public
	}
	return private
}
