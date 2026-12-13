package storageapi

import (
	"net/http"

	"github.com/KimNorgaard/margit/internal/manifest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// usage answers what the repository's manifest records, with one read.
func (h *handler) usage(w http.ResponseWriter, r *http.Request, c *call) {
	repoID, ok := h.claimed(w, r, c)
	if !ok {
		return
	}
	snap, err := manifest.Read(r.Context(), h.Store, repoID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	m := snap.Manifest
	var packBytes, indexBytes uint64
	for _, p := range m.GetPacks() {
		packBytes += p.GetData().GetSize()
		indexBytes += p.GetIndex().GetSize()
	}
	h.write(w, r, http.StatusOK, &storageapiv1.Usage{
		Seq: decimal(m.GetSeq()), Refs: decimal(uint64(len(m.GetRefs()))), Packs: decimal(uint64(len(m.GetPacks()))),
		PackBytes: decimal(packBytes), IndexBytes: decimal(indexBytes),
		PendingEntries: decimal(uint64(len(m.GetEntries()))), Checkpointed: m.GetCheckpoint() != nil,
	})
}
