package wal_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const previousVersionID = "01ARYZ6S41TSV4RRFFQ69G5FC1"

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

// Encode signs a valid entry and Decode accepts it, and both refuse any other for the
// same rule. The rules for the version itself are tested in internal/reviewindex.
func TestRegisterAutomatic(t *testing.T) {
	type body = margitv1.RegisterAutomaticVersion
	for name, tc := range map[string]struct {
		edit func(e *margitv1.Entry, r *body)
		want string
	}{
		"valid":                {func(*margitv1.Entry, *body) {}, ""},
		"later body field":     {func(_ *margitv1.Entry, r *body) { r.ProtoReflect().SetUnknown(field(99)) }, ""},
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
		if tc.want == "" {
			b, err := wal.Encode(e, signingtest.Signer())
			if err != nil {
				t.Errorf("%s: Encode: %v", name, err)
				continue
			}
			if _, got, err := wal.Decode(b); err != nil || !proto.Equal(got, e) {
				t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, e)
			}
			continue
		}
		b, encErr := wal.Encode(e, noSigner{t})
		if b != nil || encErr == nil || !strings.Contains(encErr.Error(), tc.want) {
			t.Errorf("%s: Encode = %x, %v, want %q", name, b, encErr, tc.want)
		}
		_, got, decErr := wal.Decode(signedBytes(t, marshal(t, e)))
		if got != nil || !errors.Is(decErr, wal.ErrCorrupt) || !strings.Contains(decErr.Error(), tc.want) {
			t.Errorf("%s: Decode = %v, %v, want ErrCorrupt and %q", name, got, decErr, tc.want)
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
	const twoBodies, wireType = "more than one body", "wrong wire type"
	for name, tc := range map[string]struct {
		stored []byte
		want   string
	}{
		"replaced by a push":           {slices.Concat(bytesField(28, nil), other), twoBodies},
		"valid, replaced by a push":    {slices.Concat(automatic, other), twoBodies},
		"over a push":                  {slices.Concat(other, automatic), twoBodies},
		"over a malformed push":        {slices.Concat(varintField(16), automatic), twoBodies},
		"twice":                        {slices.Concat(automatic, bytesField(28, nil)), twoBodies},
		"empty body over a push":       {slices.Concat(other, bytesField(28, nil)), twoBodies},
		"empty body":                   {slices.Concat([]byte{1 << 3, 8}, bytesField(28, nil)), "invalid key"},
		"body that isn't a message":    {slices.Concat([]byte{1 << 3, 8}, bytesField(28, []byte{0xff})), "decode entry"},
		"another wire type":            {slices.Concat(other, varintField(28)), wireType},
		"another wire type, no body":   {slices.Concat([]byte{1 << 3, 8}, varintField(28)), wireType},
		"another wire type, replaced":  {slices.Concat(varintField(28), other), wireType},
		"another wire type over valid": {slices.Concat(automatic, varintField(28)), wireType},
	} {
		_, got, err := wal.Decode(signedBytes(t, tc.stored))
		if got != nil || !errors.Is(err, wal.ErrCorrupt) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Decode = %v, %v, want ErrCorrupt and %q", name, got, err, tc.want)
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

// Only the index of a version 5 manifest can hold an automatic version.
func TestCheckAutomaticVersion(t *testing.T) {
	for version, ok := range map[uint32]bool{1: false, 2: false, 3: false, 4: false, 5: true} {
		m := &margitv1.Manifest{SchemaVersion: version}
		if err := wal.CheckAutomaticVersion(m, registerAutomatic()); (err == nil) != ok {
			t.Errorf("version %d: got %v, want accepted %t", version, err, ok)
		}
		if err := wal.CheckAutomaticVersion(m, push()); err != nil {
			t.Errorf("version %d, push: %v", version, err)
		}
	}
}
