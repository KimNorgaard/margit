package token

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha512"
	"errors"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	obsRepo   = "01JF0000000000000000000001"
	obsID     = "01JF0000000000000000000002"
	obsMarker = "initial-01JF0000000000000000000003"
	obsRoot   = "repos/" + obsRepo + "/review/01JF0000000000000000000004"

	otherULID = "01JF0000000000000000000009"
)

func observation() *margitv1.ReviewObservation {
	return &margitv1.ReviewObservation{
		SchemaVersion: 1, RepoId: obsRepo, Id: obsID,
		Review: &margitv1.ReviewState{
			Marker: obsMarker, ThroughSeq: 7,
			Root: &margitv1.ObjectRef{Key: obsRoot, Size: 300, Sha384: bytes.Repeat([]byte{5}, 48)},
		},
	}
}

// observationRecord returns body with a valid MAC by k, whatever body holds.
func observationRecord(tb testing.TB, k Key, body []byte) []byte {
	tb.Helper()
	return marshal(tb, &margitv1.SignedToken{
		Token: body, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: k.ID, Value: k.macWith(observationPrefix, body)},
	})
}

func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// unknown is an encoded field that no message here has.
func unknown() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 1000, protowire.VarintType), 1)
}

func TestObservation(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	want := observation().GetReview()
	b, err := SealObservation(old, obsRepo, obsID, obsMarker, want)
	if err != nil {
		t.Fatal(err)
	}

	// An observation outlives a rotation to the next key while the old one stays.
	got, err := OpenObservation(Keys{old.ID: old, next.ID: next}, obsRepo, obsID, obsMarker, b)
	if err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}

	// The largest values still fit the size limit.
	want.ThroughSeq, want.Root.Size = math.MaxUint64, 16<<10
	b, err = SealObservation(old, obsRepo, obsID, obsMarker, want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenObservation(Keys{old.ID: old}, obsRepo, obsID, obsMarker, b); err != nil || !proto.Equal(got, want) {
		t.Errorf("largest: got %v, %v, want %v", got, err, want)
	}
}

// The field numbers, the MAC domain and the algorithm are stored in buckets, so
// this record is built without the message types and constants that define them.
func TestObservationFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	k := key(t, 1)
	root := str(num(str(nil, 1, obsRoot), 2, 300), 3, strings.Repeat("\x05", 48))
	review := str(num(str(nil, 1, obsMarker), 2, 7), 3, string(root))
	body := str(str(str(num(nil, 1, 1), 2, obsRepo), 3, obsID), 4, string(review))
	h := hmac.New(sha512.New384, bytes.Repeat([]byte{1}, 48))
	h.Write([]byte("margit.v1.ReviewObservation\x00"))
	h.Write(body)
	mac := str(str(str(nil, 1, "HMAC-SHA-384"), 2, k.ID), 3, string(h.Sum(nil)))
	record := str(str(nil, 1, string(body)), 2, string(mac))

	want := observation().GetReview()
	if got, err := OpenObservation(Keys{k.ID: k}, obsRepo, obsID, obsMarker, record); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
}

func TestOpenObservationRefused(t *testing.T) {
	k, other := key(t, 1), key(t, 2)
	body := marshal(t, observation())
	good := observationRecord(t, k, body)
	with := func(f func(*margitv1.ReviewObservation)) []byte {
		o := observation()
		f(o)
		return observationRecord(t, k, marshal(t, o))
	}
	enveloped := func(f func(*margitv1.SignedToken)) []byte {
		var signed margitv1.SignedToken
		if err := proto.Unmarshal(good, &signed); err != nil {
			t.Fatal(err)
		}
		f(&signed)
		return marshal(t, &signed)
	}

	for name, tc := range map[string]struct {
		record []byte
		want   string
	}{
		"empty":          {nil, "algorithm"},
		"not a protobuf": {[]byte{0xff}, "proto"},
		"cut short":      {good[:len(good)-1], "proto"},
		"too large":      {append(bytes.Clone(good), make([]byte, maxObservation)...), "over 1024 bytes"},
		"unknown key":    {observationRecord(t, other, body), "unknown key ID"},
		"flipped MAC":    {enveloped(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }), "MAC"},
		"short MAC":      {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = s.GetMac().GetValue()[:47] }), "MAC"},
		"no MAC":         {enveloped(func(s *margitv1.SignedToken) { s.Mac = nil }), "algorithm"},
		"algorithm":      {enveloped(func(s *margitv1.SignedToken) { s.Mac.Algorithm = "HMAC-SHA-256" }), "algorithm"},
		"changed body": {enveloped(func(s *margitv1.SignedToken) {
			o := observation()
			o.Review.ThroughSeq++
			s.Token = marshal(t, o)
		}), "MAC"},
		"access token MAC":          {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.mac(body) }), "MAC"},
		"session MAC":               {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.macWith(sessionPrefix, body) }), "MAC"},
		"login state MAC":           {enveloped(func(s *margitv1.SignedToken) { s.Mac.Value = k.macWith(loginPrefix, body) }), "MAC"},
		"unknown field in envelope": {enveloped(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in MAC":      {enveloped(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},

		"body not a protobuf": {observationRecord(t, k, []byte{0xff}), "proto"},
		"empty body":          {observationRecord(t, k, nil), "schema version 0"},
		"schema version":      {with(func(o *margitv1.ReviewObservation) { o.SchemaVersion = 2 }), "schema version 2"},

		// A uint32 field would read this version as 1.
		"schema version over 32 bits": {with(func(o *margitv1.ReviewObservation) { o.SchemaVersion = 1<<32 + 1 }), "schema version 4294967297"},

		"unknown field":           {with(func(o *margitv1.ReviewObservation) { o.ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in review": {with(func(o *margitv1.ReviewObservation) { o.GetReview().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"unknown field in root":   {with(func(o *margitv1.ReviewObservation) { o.GetReview().GetRoot().ProtoReflect().SetUnknown(unknown()) }), "unknown field"},
		"another repository":      {with(func(o *margitv1.ReviewObservation) { o.RepoId = otherULID }), "another repository"},
		"another ID":              {with(func(o *margitv1.ReviewObservation) { o.Id = otherULID }), "its ID"},
		"another marker":          {with(func(o *margitv1.ReviewObservation) { o.Review.Marker = "initial-" + otherULID }), "its marker"},
		"no review":               {with(func(o *margitv1.ReviewObservation) { o.Review = nil }), "its marker"},
		"no through_seq":          {with(func(o *margitv1.ReviewObservation) { o.Review.ThroughSeq = 0 }), "through_seq"},
		"no root":                 {with(func(o *margitv1.ReviewObservation) { o.Review.Root = nil }), "root"},
		"root of another repository": {with(func(o *margitv1.ReviewObservation) {
			o.Review.Root.Key = "repos/" + otherULID + "/review/" + obsID
		}), "root"},
		"large root":   {with(func(o *margitv1.ReviewObservation) { o.Review.Root.Size = 16<<10 + 1 }), "root"},
		"short digest": {with(func(o *margitv1.ReviewObservation) { o.Review.Root.Sha384 = make([]byte, 47) }), "root"},
	} {
		got, err := OpenObservation(Keys{k.ID: k}, obsRepo, obsID, obsMarker, tc.record)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	zero := Key{ID: k.ID}
	if _, err := OpenObservation(Keys{k.ID: zero}, obsRepo, obsID, obsMarker, observationRecord(t, zero, body)); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
}

// What the caller expects is refused if it is invalid, even if the record says
// the same. SealObservation refuses it too, so GC never stores such a record.
func TestObservationExpected(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct{ repoID, id, marker string }{
		"no repository":        {"", obsID, obsMarker},
		"lowercase repository": {strings.ToLower(obsRepo), obsID, obsMarker},
		"no ID":                {obsRepo, "", obsMarker},
		"lowercase ID":         {obsRepo, strings.ToLower(obsID), obsMarker},
		"no marker":            {obsRepo, obsID, ""},
		"restored marker":      {obsRepo, obsID, "restored-" + otherULID},
		"marker without ULID":  {obsRepo, obsID, "initial-"},
	} {
		o := observation()
		o.RepoId, o.Id, o.Review.Marker = tc.repoID, tc.id, tc.marker
		o.Review.Root.Key = "repos/" + tc.repoID + "/review/" + otherULID
		record := observationRecord(t, k, marshal(t, o))
		if got, err := OpenObservation(Keys{k.ID: k}, tc.repoID, tc.id, tc.marker, record); got != nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: OpenObservation = %v, %v, want ErrInvalid", name, got, err)
		}
		if b, err := SealObservation(k, tc.repoID, tc.id, tc.marker, o.GetReview()); b != nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: SealObservation = %x, %v, want ErrInvalid", name, b, err)
		}
	}

	if _, err := SealObservation(k, obsRepo, obsID, obsMarker, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no review: %v, want ErrInvalid", err)
	}
	if _, err := SealObservation(Key{ID: k.ID}, obsRepo, obsID, obsMarker, observation().GetReview()); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
}

// The configured marker decides, not the one in the review state. After a
// restore the manifest still holds its initial marker, and the pod doesn't.
func TestObservationConfiguredMarker(t *testing.T) {
	k := key(t, 1)
	review := observation().GetReview()
	record := observationRecord(t, k, marshal(t, observation()))
	for name, marker := range map[string]string{
		"restored":                    "restored-" + otherULID,
		"restored with the same ULID": "restored-" + strings.TrimPrefix(obsMarker, "initial-"),
		"another initial":             "initial-" + otherULID,
		"none":                        "",
	} {
		if b, err := SealObservation(k, obsRepo, obsID, marker, review); b != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "its marker") {
			t.Errorf("%s: SealObservation = %x, %v, want ErrInvalid for the marker", name, b, err)
		}
		if got, err := OpenObservation(Keys{k.ID: k}, obsRepo, obsID, marker, record); got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "its marker") {
			t.Errorf("%s: OpenObservation = %v, %v, want ErrInvalid for the marker", name, got, err)
		}
	}
}

// FuzzOpenObservation opens each input as a record, and as the body of a record
// with a valid MAC, which no input could reach otherwise.
func FuzzOpenObservation(f *testing.F) {
	k, err := NewKey(bytes.Repeat([]byte{1}, 48))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(observationRecord(f, k, marshal(f, observation())))
	f.Add([]byte{})
	f.Add([]byte{0xff})
	for _, edit := range []func(*margitv1.ReviewObservation){
		func(*margitv1.ReviewObservation) {},

		// The rest are invalid.
		func(o *margitv1.ReviewObservation) { o.SchemaVersion = 1<<32 + 1 },
		func(o *margitv1.ReviewObservation) { o.RepoId = otherULID },
		func(o *margitv1.ReviewObservation) { o.Id = otherULID },
		func(o *margitv1.ReviewObservation) { o.Review = nil },
		func(o *margitv1.ReviewObservation) { o.Review.Marker = "restored-" + otherULID },
		func(o *margitv1.ReviewObservation) { o.Review.ThroughSeq = 0 },
		func(o *margitv1.ReviewObservation) { o.Review.Root = nil },
		func(o *margitv1.ReviewObservation) { o.ProtoReflect().SetUnknown(unknown()) },
		func(o *margitv1.ReviewObservation) { o.GetReview().GetRoot().ProtoReflect().SetUnknown(unknown()) },
	} {
		o := observation()
		edit(o)
		f.Add(marshal(f, o))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, record := range [][]byte{b, observationRecord(t, k, b)} {
			review, err := OpenObservation(Keys{k.ID: k}, obsRepo, obsID, obsMarker, record)
			if err != nil {
				if review != nil || !errors.Is(err, ErrInvalid) {
					t.Fatalf("%v, %v, want no review state and ErrInvalid", review, err)
				}
				continue
			}

			// Whatever opens is review state that can be sealed again.
			if _, err := SealObservation(k, obsRepo, obsID, obsMarker, review); err != nil {
				t.Fatalf("opened %v: %v", review, err)
			}
		}
	})
}
