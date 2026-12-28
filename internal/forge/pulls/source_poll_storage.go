package pulls

import (
	"context"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// AskMoved returns the Moved of a SourcePoll that asks storage, with one request for each
// call. credential is the forge's own, as for client.GetMovedVersions, and has to be that
// of the poll's ForgeClientID. storage's token isn't used.
//
// The function returns the client's errors as they are. It sets no time limit, and leaves
// the comparison of the report with the question to SourcePoll.
//
// See docs/adr/0112-automatic-pull-request-versions.md#storage-routes.
func AskMoved(storage *client.Client, credential string) func(context.Context, MovedScope, []VersionRef) (MovedReport, error) {
	return func(ctx context.Context, scope MovedScope, versions []VersionRef) (MovedReport, error) {
		req := storageapiv1.MovedVersionsRequest{
			RepositoryId: scope.RepositoryID, Marker: scope.Marker, Versions: make([]storageapiv1.RegisteredVersion, len(versions)),
		}
		for i, v := range versions {
			req.Versions[i] = storageapiv1.RegisteredVersion{PullRequestId: v.PullRequestID, VersionId: v.VersionID}
		}
		got, err := storage.GetMovedVersions(ctx, scope.Org, scope.Repo, credential, req)
		if err != nil {
			return MovedReport{}, err
		}
		report := MovedReport{Marker: got.Marker, Versions: make([]MovedVersion, len(got.Versions))}
		for i, v := range got.Versions {
			report.Versions[i] = MovedVersion{
				Version:     VersionRef{got.RepositoryId, v.PullRequestId, v.VersionId},
				SourceMoved: v.SourceMoved, TargetMoved: v.TargetMoved, SourceSeq: v.SourceSeq, TargetSeq: v.TargetSeq,
			}
		}
		return report, nil
	}
}
