package pulls

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

// One wrong value anywhere in a report discards all of it, also the moves before it.
func TestSourcePollReport(t *testing.T) {
	scope := MovedScope{RepositoryID: "repo", Org: "acme", Repo: "app", Marker: "marker"}
	asked := []VersionRef{{"repo", "pull-2", "version-2"}, {"repo", "pull-1", "version-1"}}
	valid := func() MovedReport {
		return MovedReport{Marker: "marker", Versions: []MovedVersion{
			{Version: asked[0], SourceMoved: true, SourceSeq: 7, TargetSeq: 2},
			{Version: asked[1], TargetMoved: true, SourceSeq: 2, TargetSeq: 8},
		}}
	}
	poll := func(r MovedReport) ([]SourceMove, error) {
		p := SourcePoll{ForgeClientID: "forge-1", Moved: func(context.Context, MovedScope, []VersionRef) (MovedReport, error) { return r, nil }}
		return p.moves(t.Context(), scope, asked)
	}
	want := []SourceMove{{Version: asked[0], Marker: "marker", ForgeClientID: "forge-1", SourceSeq: 7}}
	if got, err := poll(valid()); err != nil || !slices.Equal(got, want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}

	for name, change := range map[string]func(*MovedReport){
		"other marker":       func(r *MovedReport) { r.Marker = "other" },
		"no versions":        func(r *MovedReport) { r.Versions = nil },
		"missing version":    func(r *MovedReport) { r.Versions = r.Versions[:1] },
		"extra version":      func(r *MovedReport) { r.Versions = append(r.Versions, r.Versions[1]) },
		"other order":        func(r *MovedReport) { slices.Reverse(r.Versions) },
		"repeated version":   func(r *MovedReport) { r.Versions[1] = r.Versions[0] },
		"other repository":   func(r *MovedReport) { r.Versions[1].Version.RepositoryID = "other" },
		"other pull request": func(r *MovedReport) { r.Versions[1].Version.PullRequestID = "other" },
		"other version":      func(r *MovedReport) { r.Versions[1].Version.VersionID = "other" },
		"no source sequence": func(r *MovedReport) { r.Versions[1].SourceSeq = 0 },
		"creation as target": func(r *MovedReport) { r.Versions[1].TargetSeq = 1 },
	} {
		r := valid()
		change(&r)
		if got, err := poll(r); !errors.Is(err, errMovedReport) || got != nil {
			t.Errorf("%s: got %+v, %v, want only %v", name, got, err, errMovedReport)
		}
	}
}

func TestSourcePollStorageError(t *testing.T) {
	const secret = "01JP-secret"
	for want, err := range map[string]error{
		"pulls: storage answered the moved versions request with status 403": &client.Error{StatusCode: http.StatusForbidden, Message: secret, Code: secret},
		"pulls: no valid answer from storage on the moved versions request":  errors.New(secret),
		"pulls: storage took too long on the moved versions request":         context.DeadlineExceeded,
	} {
		p := SourcePoll{Moved: func(context.Context, MovedScope, []VersionRef) (MovedReport, error) { return MovedReport{}, err }}
		if _, got := p.moves(t.Context(), MovedScope{}, nil); got == nil || got.Error() != want || strings.Contains(got.Error(), secret) {
			t.Errorf("got %v, want %s", got, want)
		}
	}
}
