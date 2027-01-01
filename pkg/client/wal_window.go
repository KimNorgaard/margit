package client

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strconv"
)

// WALChange holds only the fields needed for the ref activity index.
// Entries without a push still advance the cursor.
type WALChange struct {
	WALPosition
	Updates []WALUpdate
}

// WALUpdate preserves the exact ref bytes, including names outside UTF-8.
// An empty old or new OID means creation or deletion respectively.
type WALUpdate struct {
	RefRaw []byte
	OldOID string
	NewOID string
}

var errWALWindow = errors.New("client: invalid WAL window")

// WALWindow asks for up to Limit entries ending at End, inclusive.
// Use Limit 1 for the captured head. Larger windows must end below the head
// because the list cursor is exclusive.
type WALWindow struct {
	RepositoryID string
	End          uint64
	Limit        uint64
}

// GetWALWindow returns entries in ascending sequence order. A byte-limited
// page contains only the newest part of the window. ADR 0138 requires retrying
// with a smaller window from the original start before advancing the cursor.
func (c *Client) GetWALWindow(ctx context.Context, org, repo string, q WALWindow) ([]WALChange, error) {
	if !ulidForm.MatchString(q.RepositoryID) || q.Limit < 1 || q.Limit > 100 || q.Limit > q.End || q.Limit > 1 && q.End == math.MaxUint64 {
		return nil, errWALWindow
	}
	suffix := "/" + strconv.FormatUint(q.End, 10)
	if q.Limit > 1 {
		suffix = "?cursor=" + strconv.FormatUint(q.End+1, 10) + "&limit=" + strconv.FormatUint(q.Limit, 10)
	}
	answer := walAnswer{q: q}
	if err := c.getWAL(ctx, org, repo, suffix, &answer); err != nil {
		return nil, err
	}
	slices.Reverse(answer.entries)
	return answer.entries, nil
}

type walAnswer struct {
	q       WALWindow
	entries []WALChange
}

func (a *walAnswer) UnmarshalJSONFrom(decoder *jsontext.Decoder) error {
	// Bound the number of items during decoding, even for an array of empty objects.
	var n uint64
	item := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, change *WALChange) error {
		if n >= a.q.Limit {
			return errWALWindow
		}
		var entry struct {
			WALPosition
			Push jsontext.Value `json:"push"`
		}
		if err := json.UnmarshalDecode(dec, &entry); err != nil {
			return err
		}
		if !entry.Valid() || entry.RepositoryID != a.q.RepositoryID || entry.Seq != a.q.End-n {
			return errWALWindow
		}
		n++
		change.WALPosition = entry.WALPosition
		if entry.Push != nil {
			return decodeWALPush(entry.Push, change)
		}
		return nil
	})
	opt := json.WithUnmarshalers(item)
	if a.q.Limit == 1 {
		a.entries = make([]WALChange, 1)
		return json.UnmarshalDecode(decoder, &a.entries[0], opt)
	}
	var page struct {
		Entries []WALChange `json:"entries"`
	}
	if err := json.UnmarshalDecode(decoder, &page, opt); err != nil {
		return err
	}
	if len(page.Entries) == 0 {
		return errWALWindow
	}
	a.entries = page.Entries
	return nil
}

func decodeWALPush(raw jsontext.Value, change *WALChange) error {
	item := json.UnmarshalFromFunc(func(dec *jsontext.Decoder, update *WALUpdate) error {
		// Missing OIDs must not turn a move into a creation or deletion.
		var u struct {
			RefRaw []byte  `json:"ref_raw"`
			OldOID *string `json:"old_oid"`
			NewOID *string `json:"new_oid"`
		}
		if err := json.UnmarshalDecode(dec, &u); err != nil {
			return err
		}
		if !bytes.HasPrefix(u.RefRaw, []byte("refs/")) || len(u.RefRaw) == len("refs/") || bytes.IndexByte(u.RefRaw, 0) >= 0 ||
			u.OldOID == nil || u.NewOID == nil || *u.OldOID == "" && *u.NewOID == "" ||
			*u.OldOID != "" && !validCheckCommit(*u.OldOID) || *u.NewOID != "" && !validCheckCommit(*u.NewOID) {
			return errWALWindow
		}
		*update = WALUpdate{RefRaw: u.RefRaw, OldOID: *u.OldOID, NewOID: *u.NewOID}
		return nil
	})
	var push struct {
		Updates []WALUpdate `json:"updates"`
	}
	if err := json.Unmarshal(raw, &push, json.WithUnmarshalers(item)); err != nil || len(push.Updates) == 0 {
		return errWALWindow
	}
	change.Updates = push.Updates
	return nil
}
