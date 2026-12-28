package storageapi

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The log shows that a forge registered a version, but not which forge or which
// version. No manifest version that a pod reads can have the entry, so no route
// returns it yet.
func TestAutomaticVersionWALEntry(t *testing.T) {
	const requestID = "01ARYZ6S41TSV4RRFFQ69G5FB2"
	v := &margitv1.ReviewAutomaticVersion{
		ForgeClientId: "client-7", PreviousVersionId: "01ARYZ6S41TSV4RRFFQ69G5FC1", SourceSeq: 987654,
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
	body := &margitv1.RegisterAutomaticVersion{
		PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FC2", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FC3", Version: v,
	}
	got := toWALEntry(
		&margitv1.SignedEntry{Signatures: []*margitv1.Signature{{KeyId: "key-1"}}},
		&margitv1.Entry{
			Seq: 987655, Actor: "forge:client-7", RequestId: requestID,
			Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: body},
		},
	)
	if got.Seq != 987655 || got.Actor != "forge" || got.ActorTokenId != "" || got.RequestId != requestID || !slices.Equal(got.KeyIds, []string{"key-1"}) {
		t.Errorf("entry = %+v, want its metadata and the actor forge", got)
	}

	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}

	// An exact set of fields, so a new one can't carry the body.
	if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, []string{"actor", "actor_token_id", "key_ids", "request_id", "seq", "time"}) {
		t.Errorf("fields %v, want no body", keys)
	}
	for _, hidden := range []string{
		v.GetForgeClientId(), v.GetPreviousVersionId(), "987654", v.GetSourceOid(), v.GetTargetOid(), v.GetMergeBase(),
		body.GetPullRequestId(), body.GetVersionId(),
	} {
		if strings.Contains(string(b), hidden) {
			t.Errorf("%s shows %q", b, hidden)
		}
	}
}
