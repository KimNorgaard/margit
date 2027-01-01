package projector_test

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestReplayNext(t *testing.T) {
	pos := func(seq uint64) client.WALPosition {
		return client.WALPosition{RepositoryID: repo, Seq: seq, EntryID: applied}
	}
	body := func(seq uint64, id string) string {
		return fmt.Sprintf(`{"repository_id":%q,"seq":%d,"entry_id":%q}`, repo, seq, id)
	}
	page := projector.Replay{RepositoryID: repo, Cursor: cursor, Target: pos(12)}
	last := projector.Replay{RepositoryID: repo, Cursor: cursor, Target: pos(8)}
	for name, tc := range map[string]struct {
		r           projector.Replay
		pageSize    int
		changed     uint64
		refusal     int
		unavailable uint64
		want        projector.Status
		count       int
	}{
		"cursor unavailable":                     {page, 100, 0, 0, 7, projector.Undecided, 0},
		"target unavailable":                     {page, 100, 0, 0, 12, projector.Undecided, 0},
		"cursor unavailable and target replaced": {page, 100, 12, 0, 7, projector.Mismatch, 0},
		"full":                                   {page, 100, 0, 0, 0, projector.Continue, 4},
		"short twice":                            {page, 1, 0, 0, 0, projector.Continue, 1},
		"short then changed cursor":              {page, 1, 7, 0, 0, projector.Mismatch, 0},
		"target replaced":                        {page, 100, 12, 0, 0, projector.Mismatch, 0},
		"target changed during fetch":            {last, 100, 8, 0, 0, projector.Mismatch, 0},
		"missing then shorter":                   {page, 100, 0, 404, 0, projector.Rewind, 0},
		"refusal then changed":                   {page, 100, 12, 422, 0, projector.Mismatch, 0},
		"ambiguous":                              {page, 100, 0, 503, 0, projector.Undecided, 0},
		"max sequence":                           {projector.Replay{RepositoryID: repo, Target: pos(math.MaxUint64)}, 100, 0, 0, 0, projector.Continue, 100},
		"invalid repository":                     {projector.Replay{RepositoryID: otherRepo, Target: cursor}, 100, 0, 0, 0, projector.Undecided, 0},
		"past target":                            {projector.Replay{RepositoryID: repo, Cursor: cursor, Target: pos(6)}, 100, 0, 0, 0, projector.Undecided, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var transient atomic.Bool
			mux := http.NewServeMux()
			const path = "GET /-/api/v1/repos/acme/app/wal"
			mux.HandleFunc(path+"/{seq}", func(w http.ResponseWriter, r *http.Request) {
				seq, _ := strconv.ParseUint(r.PathValue("seq"), 10, 64)
				if seq == tc.unavailable {
					w.WriteHeader(503)
					return
				}
				if tc.refusal == 404 && seq > 7 {
					w.WriteHeader(404)
					return
				}
				id := applied
				if seq == tc.changed && (tc.r != last || !transient.Swap(true)) {
					id = another
				}
				_, _ = io.WriteString(w, body(seq, id))
			})
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("cursor") == "" {
					_, _ = io.WriteString(w, list(body(7, applied)))
					return
				}
				if tc.refusal != 0 {
					w.WriteHeader(tc.refusal)
					return
				}
				end, _ := strconv.ParseUint(q.Get("cursor"), 10, 64)
				limit, _ := strconv.Atoi(q.Get("limit"))
				var entries []string
				for i := range min(limit, tc.pageSize) {
					entries = append(entries, body(end-1-uint64(i), applied))
				}
				_, _ = io.WriteString(w, list(entries...))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			got, status, err := tc.r.Next(t.Context(), client.New(srv.URL, nil, srv.Client()), "acme", "app")
			if status != tc.want || (err != nil) != (status == projector.Undecided) || len(got) != tc.count || tc.count == 0 && got != nil {
				t.Fatalf("%v %v %v", got, status, err)
			}
			for j, v := range got {
				if v.WALPosition != pos(tc.r.Cursor.Seq+uint64(j)+1) {
					t.Fatalf("entry %d: %+v", j, v)
				}
			}
		})
	}
}
