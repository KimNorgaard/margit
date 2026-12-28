package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	unsupported       = "automatic versions aren't supported"
	previousVersionID = "01ARYZ6S41TSV4RRFFQ69G5FC1"
)

func registerAutomatic() *margitv1.Entry {
	return &margitv1.Entry{
		Seq: 12, RepoId: "01JF0000000000000000000000", Actor: "forge:client-7", RequestId: requestID,
		Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
			PullRequestId: pullRequestID, VersionId: versionID,
			Version: &margitv1.ReviewAutomaticVersion{
				ForgeClientId: "client-7", PreviousVersionId: previousVersionID, SourceSeq: 11,
				SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
			},
		}},
	}
}

// The entry will be stored, so its field numbers never change.
func TestRegisterAutomaticBytes(t *testing.T) {
	str := func(s string) []byte { return []byte(s) }
	version := slices.Concat(
		bytesField(1, str("client-7")), bytesField(2, str(previousVersionID)), []byte{3 << 3, 11},
		bytesField(4, str(strings.Repeat("a", 40))), bytesField(5, str(strings.Repeat("b", 40))), bytesField(6, str(strings.Repeat("c", 40))),
	)
	body := slices.Concat(bytesField(1, str(pullRequestID)), bytesField(2, str(versionID)), bytesField(3, version))
	if got, want := marshal(t, registerAutomatic()), bytesField(28, body); !bytes.HasSuffix(got, want) {
		t.Errorf("entry = %x, want it to end in %x", got, want)
	}
}

// Encode checks the values before it refuses the body, so its error shows which
// rule an entry breaks. A valid entry breaks none and is still refused. The rules
// for the version itself are tested in internal/reviewindex.
func TestRegisterAutomaticRefused(t *testing.T) {
	type body = margitv1.RegisterAutomaticVersion
	for name, tc := range map[string]struct {
		edit func(e *margitv1.Entry, r *body)
		want string
	}{
		"valid":                {func(*margitv1.Entry, *body) {}, unsupported},
		"later body field":     {func(_ *margitv1.Entry, r *body) { r.ProtoReflect().SetUnknown(field(99)) }, unsupported},
		"no pull request":      {func(_ *margitv1.Entry, r *body) { r.PullRequestId = "" }, "invalid key"},
		"bad pull request":     {func(_ *margitv1.Entry, r *body) { r.PullRequestId = strings.ToLower(pullRequestID) }, "invalid key"},
		"no version ID":        {func(_ *margitv1.Entry, r *body) { r.VersionId = "" }, "invalid key"},
		"no version":           {func(_ *margitv1.Entry, r *body) { r.Version = nil }, "invalid forge client ID"},
		"follows itself":       {func(_ *margitv1.Entry, r *body) { r.Version.PreviousVersionId = versionID }, "follows itself"},
		"move at commit":       {func(e *margitv1.Entry, r *body) { r.Version.SourceSeq = e.GetSeq() }, "earlier commit"},
		"unknown field":        {func(_ *margitv1.Entry, r *body) { r.GetVersion().ProtoReflect().SetUnknown(field(99)) }, "unknown field"},
		"creation":             {func(e *margitv1.Entry, _ *body) { e.Seq = 1 }, "body other than a creation"},
		"no sequence":          {func(e *margitv1.Entry, _ *body) { e.Seq = 0 }, "body other than a creation"},
		"no actor":             {func(e *margitv1.Entry, _ *body) { e.Actor = "" }, "the entry's actor isn't"},
		"actor without client": {func(e *margitv1.Entry, _ *body) { e.Actor = "forge:" }, "the entry's actor isn't"},
		"actor without prefix": {func(e *margitv1.Entry, _ *body) { e.Actor = "client-7" }, "the entry's actor isn't"},
		"another client":       {func(e *margitv1.Entry, _ *body) { e.Actor = "forge:client-8" }, "the entry's actor isn't"},
		"person":               {func(e *margitv1.Entry, _ *body) { e.Actor = alice }, "the entry's actor isn't"},
		"token ID":             {func(e *margitv1.Entry, _ *body) { e.ActorTokenId = accountID }, "has neither"},
		"account ID":           {func(e *margitv1.Entry, _ *body) { e.ActorAccountId = accountID }, "has neither"},
		"no request ID":        {func(e *margitv1.Entry, _ *body) { e.RequestId = "" }, "invalid request ID"},
		"bad request ID":       {func(e *margitv1.Entry, _ *body) { e.RequestId = strings.ToLower(requestID) }, "invalid request ID"},
	} {
		e := registerAutomatic()
		tc.edit(e, e.GetRegisterAutomaticVersion())
		b, encErr := wal.Encode(e, noSigner{t})
		if b != nil || encErr == nil || !strings.Contains(encErr.Error(), tc.want) {
			t.Errorf("%s: Encode = %x, %v, want %q", name, b, encErr, tc.want)
		}
		_, got, decErr := wal.Decode(signedBytes(t, marshal(t, e)))
		if got != nil || !errors.Is(decErr, wal.ErrCorrupt) || !strings.Contains(decErr.Error(), unsupported) {
			t.Errorf("%s: Decode = %v, %v, want ErrCorrupt and %q", name, got, decErr, unsupported)
		}

		// These errors reach logs and verify reports.
		if text := fmt.Sprint(encErr, decErr); strings.Contains(text, "client-") {
			t.Errorf("%s: errors %q show the client ID", name, text)
		}
	}
}

// Protobuf encodes a nil body as no body, so signing one would lose the version.
func TestEncodeRegisterAutomaticNil(t *testing.T) {
	for name, body := range map[string]*margitv1.Entry_RegisterAutomaticVersion{"wrapper": nil, "message": {}} {
		e := registerAutomatic()
		e.Body = body
		if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
			t.Errorf("nil %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}

// Decoding would hide an automatic version that has another wire type or that a
// later body replaces, and the entry would pass for another one.
func TestRegisterAutomaticStored(t *testing.T) {
	automatic, other := marshal(t, registerAutomatic()), marshal(t, push())
	for name, stored := range map[string][]byte{
		"replaced by a push":          slices.Concat(bytesField(28, nil), other),
		"valid, replaced by a push":   slices.Concat(automatic, other),
		"over a push":                 slices.Concat(other, automatic),
		"empty body":                  slices.Concat(other, bytesField(28, nil)),
		"body that isn't a message":   slices.Concat(other, bytesField(28, []byte{0xff})),
		"another wire type":           slices.Concat(other, varintField(28)),
		"another wire type, no body":  slices.Concat([]byte{1 << 3, 8}, varintField(28)),
		"another wire type, replaced": slices.Concat(varintField(28), other),
	} {
		_, got, err := wal.Decode(signedBytes(t, stored))
		if got != nil || !errors.Is(err, wal.ErrCorrupt) || !strings.Contains(err.Error(), unsupported) {
			t.Errorf("%s: Decode = %v, %v, want ErrCorrupt and %q", name, got, err, unsupported)
		}
	}

	// Encoding writes unknown fields last, where a decoder takes them over the
	// body that Encode checked.
	for name, e := range map[string]*margitv1.Entry{"push": push(), "cancellation": cancelMerge()} {
		e.ProtoReflect().SetUnknown(marshal(t, &margitv1.Entry{Body: registerAutomatic().GetBody()}))
		if b, err := wal.Encode(e, noSigner{t}); b != nil || err == nil {
			t.Errorf("unknown field over a %s: Encode = %x, %v, want an error", name, b, err)
		}
	}
}
