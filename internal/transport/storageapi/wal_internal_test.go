package storageapi

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The IDs were computed outside margit, with Python's hashlib. Stored cursors hold
// such IDs, so a change that breaks one needs a new version and an ADR.
func TestEntryID(t *testing.T) {
	for name, tc := range map[string]struct {
		values []string
		want   string
	}{
		"two signatures":    {[]string{"first", "second"}, "dd165dcaee866a5585f59822fe6de0f07d6430df056865a679071e91d6db4d4999247264fe6a903cb3c971795ea89741"},
		"reordered":         {[]string{"second", "first"}, "b78eb61cf470613dac3408b08e8361f9ea3a9222d083b6bee1f2e410f14ca4f0fa63bf6cd52249151a6653c32e65ea2f"},
		"moved boundary":    {[]string{"firsts", "econd"}, "32cf868806190bacee4a5d2a7669efd63061645d43eec6faddbc2ac43e6b453b2b7c6cbd64f537f6941468c5f0c035d5"},
		"empty third value": {[]string{"first", "second", ""}, "f6e30808062ca787cec356b78a3b16877a5599275788d68f44a14609fa403aa28bbcb918d4c4d1adfc61c3310f2af4f4"},
		"two-byte length":   {[]string{strings.Repeat("a", 300), "b"}, "dc33be9d417c0c1eb6ea5f106146ec6ff28746e3c20d979e14b116dd93170247e3037638549e96c07a8723ea0c712796"},
	} {
		// The payload, algorithm and key ID aren't part of the ID.
		se := &margitv1.SignedEntry{Entry: []byte(name)}
		for _, v := range tc.values {
			se.Signatures = append(se.Signatures, &margitv1.Signature{Algorithm: name, KeyId: name, Value: []byte(v)})
		}
		if got := entryID(se); got != "v1:"+tc.want {
			t.Errorf("%s: %s, want v1:%s", name, got, tc.want)
		}
	}
}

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
	if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, []string{"actor", "actor_token_id", "entry_id", "key_ids", "repository_id", "request_id", "seq", "time"}) {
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

// A reader of the repository sees the same ref updates with or without a
// certificate. Hold the entry ID fixed to compare the two projections.
func TestPushCertificateWALEntry(t *testing.T) {
	p := &margitv1.Push{Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: strings.Repeat("a", 40)}}}
	e := &margitv1.Entry{Seq: 3, ActorAccountId: "01ARYZ6S41TSV4RRFFQ69G5FA0", Body: &margitv1.Entry_Push{Push: p}}
	se := &margitv1.SignedEntry{}
	want, err := json.Marshal(toWALEntry(se, e))
	if err != nil {
		t.Fatal(err)
	}
	p.Certificate = &margitv1.PushCertificate{Fingerprint: []byte(strings.Repeat("x", 32)), SignatureFormat: "ssh-mldsa44-ed25519"}
	got, err := json.Marshal(toWALEntry(se, e))
	if err != nil || string(got) != string(want) {
		t.Fatalf("with certificate = %s, %v, want %s", got, err, want)
	}
}
