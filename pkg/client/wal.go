package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
)

// walEntryLimit is the size of the largest response with one WAL entry that the client
// accepts. It reads one more byte to detect a larger one. A push has at
// most 8 MiB of ref update lines (Spec 8), and JSON makes them up to 3.9 times as long,
// because it holds each name twice.
const walEntryLimit = 40 << 20

// walEntryID is the only form of an entry ID that the client can compare. The bytes
// behind v1 never change, and another derivation has another prefix.
var walEntryID = regexp.MustCompile(`^v1:[0-9a-f]{96}$`)

// errWALEntry has a fixed text, because a response can hold anything.
var errWALEntry = errors.New("client: WAL response without exactly the requested entry, or with a missing, malformed or unknown repository_id, seq or entry_id")

// WALPosition identifies one entry of a repository's WAL, also after a restore, when
// another entry can have the same Seq (docs/adr/0115-wal-entry-id.md).
type WALPosition struct {
	RepositoryID string `json:"repository_id"`
	Seq          uint64 `json:"seq"`
	EntryID      string `json:"entry_id"`
}

// Valid reports whether p has a repository ID, a sequence number and a v1 entry ID, all
// well-formed. Only two valid positions can be compared.
func (p WALPosition) Valid() bool {
	return ulidForm.MatchString(p.RepositoryID) && p.Seq > 0 && walEntryID.MatchString(p.EntryID)
}

// GetWALPosition reads the position of the entry at seq. The client's token must be that
// of a signed-in caller who may read the repository.
//
// It returns only a valid position with that seq, from a 200. Any other status is an
// *Error that nothing wraps, and a 404 doesn't tell a missing entry from a missing repository. An answer from
// a server that is too old for entry IDs is an error too.
func (c *Client) GetWALPosition(ctx context.Context, org, repo string, seq uint64) (*WALPosition, error) {
	var p WALPosition
	if err := c.getWAL(ctx, org, repo, "/"+strconv.FormatUint(seq, 10), &p); err != nil {
		return nil, err
	}
	if !p.Valid() || p.Seq != seq {
		return nil, errWALEntry
	}
	return &p, nil
}

// GetWALHead reads the position of the newest entry, with the token and the errors of
// GetWALPosition. A 404 means that the caller can't see such a repository.
func (c *Client) GetWALHead(ctx context.Context, org, repo string) (*WALPosition, error) {
	// An array refuses any other number of entries without keeping them.
	var list struct {
		Entries [1]WALPosition `json:"entries"`
	}
	if err := c.getWAL(ctx, org, repo, "?"+limitParam+"=1", &list); err != nil {
		return nil, err
	}
	if !list.Entries[0].Valid() {
		return nil, errWALEntry
	}
	return &list.Entries[0], nil
}

// getWAL reads a WAL route of the repository into out. The decoder skips the fields that
// out lacks, so the ref updates of a large push don't stay in memory.
func (c *Client) getWAL(ctx context.Context, org, repo, suffix string, out any) error {
	path, err := repoPath(org, repo, "/wal"+suffix)
	if err != nil {
		return err
	}
	resp, err := c.send(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	body := &io.LimitedReader{R: resp.Body, N: walEntryLimit + 1}
	err = json.UnmarshalRead(body, out)
	if body.N == 0 {
		return ErrTooLarge
	}
	if err != nil {
		return fmt.Errorf("client: decode GET %s: %w", path, err)
	}
	return nil
}
