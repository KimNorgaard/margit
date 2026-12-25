package reviewindex_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	oid2 = "89abcdef0123456789abcdef0123456789abcdef"
	oid3 = "fedcba9876543210fedcba9876543210fedcba98"
)

func subject(sub string) string { return authn.HumanSubject("https://issuer.example", sub) }

func pullRequest() *margitv1.ReviewPullRequest {
	return &margitv1.ReviewPullRequest{
		OpenerAccountId: idA,
		OpenerSubject:   subject("alice"),
		SourceRef:       []byte("refs/heads/topic"),
		TargetRef:       []byte("refs/heads/main"),
		FirstVersionId:  idB,
	}
}

func version() *margitv1.ReviewVersion {
	return &margitv1.ReviewVersion{
		AuthorAccountId: idA,
		AuthorSubject:   subject("alice"),
		SourceOid:       oid,
		TargetOid:       oid2,
		MergeBase:       oid3,
	}
}

// branchOf returns a branch name of n bytes.
func branchOf(n int, last string) []byte {
	return []byte("refs/heads/" + strings.Repeat("b", n-len("refs/heads/")-len(last)) + last)
}

func marshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func pullRequestRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x03" + idC), UncheckedValue: b}
}

func versionRecord(b []byte) reviewindex.Record {
	return reviewindex.Record{Key: []byte("\x04" + idC + idB), Seq: 1, UncheckedValue: b}
}

// The bytes are stored, so they never change.
func TestRegistrationBytes(t *testing.T) {
	field := func(num byte, s string) string { return string([]byte{num<<3 | 2, byte(len(s))}) + s }

	r, err := reviewindex.PullRequestRecord(idC, pullRequest())
	want := field(1, idA) + field(2, subject("alice")) + field(3, "refs/heads/topic") + field(4, "refs/heads/main") + field(5, idB)
	if err != nil || string(r.Key) != "\x03"+idC || r.Seq != 0 || string(r.UncheckedValue) != want {
		t.Errorf("PullRequestRecord = %+v, %v, want value %q", r, err, want)
	}

	r, err = reviewindex.VersionRecord(idC, idB, 7, version())
	want = field(1, idA) + field(2, subject("alice")) + field(3, oid) + field(4, oid2) + field(5, oid3)
	if err != nil || string(r.Key) != "\x04"+idC+idB || r.Seq != 7 || string(r.UncheckedValue) != want {
		t.Errorf("VersionRecord = %+v, %v, want value %q", r, err, want)
	}
}

// The largest values pass through a node, and one byte more is refused.
func TestRegistrationLimits(t *testing.T) {
	longest := subject(strings.Repeat("s", accounts.MaxSubjectSize))
	p := pullRequest()
	p.OpenerSubject, p.SourceRef, p.TargetRef = longest, branchOf(1000, "x"), branchOf(1000, "y")
	v := version()
	v.AuthorSubject = longest

	pr, err := reviewindex.PullRequestRecord(idC, p)
	if err != nil || len(pr.UncheckedValue) != 2358 {
		t.Fatalf("PullRequestRecord = %d bytes, %v, want 2358", len(pr.UncheckedValue), err)
	}
	ver, err := reviewindex.VersionRecord(idC, idB, math.MaxUint64, v)
	if err != nil || len(ver.UncheckedValue) != 450 {
		t.Fatalf("VersionRecord = %d bytes, %v, want 450", len(ver.UncheckedValue), err)
	}

	n := reviewindex.NewRoot(idA)
	n.Records = []reviewindex.Record{pr, ver}
	parts, err := n.Pack()
	if err != nil || len(parts) != 1 {
		t.Fatalf("Pack = %d parts, %v", len(parts), err)
	}
	n, err = reviewindex.DecodeRoot(parts[0].Bytes, idA)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reviewindex.DecodePullRequest(n.Records[0]); err != nil || !proto.Equal(got, p) {
		t.Errorf("DecodePullRequest = %v, %v", got, err)
	}
	if got, err := reviewindex.DecodeVersion(n.Records[1]); err != nil || !proto.Equal(got, v) {
		t.Errorf("DecodeVersion = %v, %v", got, err)
	}

	// Decoding keeps the last value of a field that occurs twice, so the
	// padding shows that the size is that of the stored record.
	for _, tt := range []struct {
		size int
		ok   bool
	}{{4096, true}, {4097, false}} {
		valid := marshal(t, pullRequest())
		pad := tt.size - proto.Size(&margitv1.ReviewRecord{Key: pr.Key, Value: make([]byte, 1000)}) + 1000 - len(valid) - 3
		b := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), make([]byte, pad))
		r := pullRequestRecord(append(b, valid...))
		if got := proto.Size(&margitv1.ReviewRecord{Key: r.Key, Value: r.UncheckedValue}); got != tt.size {
			t.Fatalf("record has %d bytes, want %d", got, tt.size)
		}
		if _, err := reviewindex.DecodePullRequest(r); (err == nil) != tt.ok || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("record of %d bytes: %v", tt.size, err)
		}
	}
}

// person holds cases for the account and subject of either value.
var person = map[string]struct {
	account, subject string
	ok               bool
}{
	"longest subject":    {idA, subject(strings.Repeat("s", accounts.MaxSubjectSize)), true},
	"any character":      {idA, subject("a\x00\n\u00e6"), true},
	"no account":         {"", subject("alice"), false},
	"unattributed":       {reviewindex.Unattributed, subject("alice"), false},
	"lowercase account":  {strings.ToLower(idA), subject("alice"), false},
	"no subject":         {idA, "", false},
	"service account":    {idA, "serviceaccount:ci", false},
	"no issuer":          {idA, "oidc:alice", false},
	"empty sub":          {idA, subject(""), false},
	"subject too long":   {idA, subject(strings.Repeat("s", accounts.MaxSubjectSize+1)), false},
	"subject isn't UTF8": {idA, subject("\xff"), false},
}

func TestPullRequestValues(t *testing.T) {
	type test struct {
		change func(*margitv1.ReviewPullRequest)
		ok     bool
	}
	tests := map[string]test{
		"ref isn't UTF-8": {func(p *margitv1.ReviewPullRequest) { p.SourceRef = []byte("refs/heads/\xff") }, true},
		"no source":       {func(p *margitv1.ReviewPullRequest) { p.SourceRef = nil }, false},
		"no target":       {func(p *margitv1.ReviewPullRequest) { p.TargetRef = nil }, false},
		"tag":             {func(p *margitv1.ReviewPullRequest) { p.SourceRef = []byte("refs/tags/v1") }, false},
		"short name":      {func(p *margitv1.ReviewPullRequest) { p.TargetRef = []byte("main") }, false},
		"only the prefix": {func(p *margitv1.ReviewPullRequest) { p.TargetRef = []byte("refs/heads/") }, false},
		"malformed ref":   {func(p *margitv1.ReviewPullRequest) { p.SourceRef = []byte("refs/heads/a..b") }, false},
		"source too long": {func(p *margitv1.ReviewPullRequest) { p.SourceRef = branchOf(1001, "") }, false},
		"target too long": {func(p *margitv1.ReviewPullRequest) { p.TargetRef = branchOf(1001, "") }, false},
		"same ref":        {func(p *margitv1.ReviewPullRequest) { p.TargetRef = p.GetSourceRef() }, false},
		"no version":      {func(p *margitv1.ReviewPullRequest) { p.FirstVersionId = "" }, false},
		"bad version":     {func(p *margitv1.ReviewPullRequest) { p.FirstVersionId = "8" + idA[1:] }, false},
		"unknown field":   {func(p *margitv1.ReviewPullRequest) { p.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type": {func(p *margitv1.ReviewPullRequest) { p.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":           {func(p *margitv1.ReviewPullRequest) { proto.Reset(p) }, false},
	}
	for name, c := range person {
		tests[name] = test{func(p *margitv1.ReviewPullRequest) { p.OpenerAccountId, p.OpenerSubject = c.account, c.subject }, c.ok}
	}
	for name, tt := range tests {
		p := pullRequest()
		tt.change(p)
		r, err := reviewindex.PullRequestRecord(idC, p)
		checkBuilt(t, name, r, err, tt.ok)

		// proto.Marshal refuses a string that isn't UTF-8.
		b, err := proto.Marshal(p)
		if err != nil {
			continue
		}
		got, err := reviewindex.DecodePullRequest(pullRequestRecord(b))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, p) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodePullRequest = %v, %v", name, got, err)
		}
	}
}

func TestVersionValues(t *testing.T) {
	type test struct {
		change func(*margitv1.ReviewVersion)
		ok     bool
	}
	tests := map[string]test{
		"equal OIDs":      {func(v *margitv1.ReviewVersion) { v.TargetOid, v.MergeBase = oid, oid }, true},
		"no source":       {func(v *margitv1.ReviewVersion) { v.SourceOid = "" }, false},
		"no target":       {func(v *margitv1.ReviewVersion) { v.TargetOid = "" }, false},
		"no merge base":   {func(v *margitv1.ReviewVersion) { v.MergeBase = "" }, false},
		"zero source":     {func(v *margitv1.ReviewVersion) { v.SourceOid = strings.Repeat("0", 40) }, false},
		"uppercase":       {func(v *margitv1.ReviewVersion) { v.TargetOid = strings.ToUpper(oid2) }, false},
		"short OID":       {func(v *margitv1.ReviewVersion) { v.MergeBase = oid3[1:] }, false},
		"SHA-256 OID":     {func(v *margitv1.ReviewVersion) { v.SourceOid = strings.Repeat("a", 64) }, false},
		"unknown field":   {func(v *margitv1.ReviewVersion) { v.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type": {func(v *margitv1.ReviewVersion) { v.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":           {func(v *margitv1.ReviewVersion) { proto.Reset(v) }, false},
	}
	for name, c := range person {
		tests[name] = test{func(v *margitv1.ReviewVersion) { v.AuthorAccountId, v.AuthorSubject = c.account, c.subject }, c.ok}
	}
	for name, tt := range tests {
		v := version()
		tt.change(v)
		r, err := reviewindex.VersionRecord(idC, idB, 1, v)
		checkBuilt(t, name, r, err, tt.ok)

		// proto.Marshal refuses a string that isn't UTF-8.
		b, err := proto.Marshal(v)
		if err != nil {
			continue
		}
		got, err := reviewindex.DecodeVersion(versionRecord(b))
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, v) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeVersion = %v, %v", name, got, err)
		}
	}
}

func checkBuilt(t *testing.T, name string, r reviewindex.Record, err error, ok bool) {
	t.Helper()
	if ok != (err == nil) || err != nil && (!errors.Is(err, reviewindex.ErrRecord) || r.Key != nil || r.UncheckedValue != nil) {
		t.Errorf("%s: record = %+v, %v", name, r, err)
	}
}

func TestRegistrationRefused(t *testing.T) {
	_, badID := reviewindex.PullRequestRecord("", pullRequest())
	_, badVersionID := reviewindex.VersionRecord(idC, "", 1, version())
	for name, err := range map[string]error{"pull request ID": badID, "version ID": badVersionID} {
		if !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: %v, want ErrKey", name, err)
		}
	}
	_, nilPullRequest := reviewindex.PullRequestRecord(idC, nil)
	_, nilVersion := reviewindex.VersionRecord(idC, idB, 1, nil)
	zeroRecord, noSeq := reviewindex.VersionRecord(idC, idB, 0, version())
	if zeroRecord.Key != nil {
		t.Errorf("version without a sequence: record = %+v", zeroRecord)
	}
	refused := map[string]error{"nil pull request": nilPullRequest, "nil version": nilVersion, "version without a sequence": noSeq}

	pr, ver := marshal(t, pullRequest()), marshal(t, version())
	for name, r := range map[string]reviewindex.Record{
		"zero record":     {},
		"version key":     {Key: versionRecord(nil).Key, Seq: 1, UncheckedValue: pr},
		"with a sequence": {Key: pullRequestRecord(nil).Key, Seq: 1, UncheckedValue: pr},
		"malformed key":   {Key: []byte("\x03"), UncheckedValue: pr},
		"no value":        pullRequestRecord(nil),
		"truncated":       pullRequestRecord(pr[:len(pr)-1]),
		"broken end":      pullRequestRecord(append(pr[:len(pr):len(pr)], 0x0a)),
		"version value":   pullRequestRecord(ver),
	} {
		_, refused["decode pull request, "+name] = reviewindex.DecodePullRequest(r)
	}
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"approval key":       {Key: []byte("\x05" + idC + idB + idA), Seq: 1, UncheckedValue: ver},
		"without a sequence": {Key: versionRecord(nil).Key, UncheckedValue: ver},
		"malformed key":      {Key: []byte("\x04" + idC), Seq: 1, UncheckedValue: ver},
		"no value":           versionRecord(nil),
		"truncated":          versionRecord(ver[:len(ver)-1]),
		"broken end":         versionRecord(append(ver[:len(ver):len(ver)], 0x0a)),
		"pull request value": versionRecord(pr),
	} {
		_, refused["decode version, "+name] = reviewindex.DecodeVersion(r)
	}
	for name, err := range refused {
		if !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: %v, want ErrRecord", name, err)
		}
	}
}

// Whatever a decoder accepts, the writer accepts too and encodes to a value that
// decodes to the same message.
func FuzzDecodeRegistration(f *testing.F) {
	unknown := version()
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	pr, ver := marshal(f, pullRequest()), marshal(f, version())
	for _, b := range [][]byte{nil, {0xff}, pr, ver, append(pr[:len(pr):len(pr)], pr...), pr[:len(pr)-1], marshal(f, unknown), make([]byte, 5000)} {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := reviewindex.DecodePullRequest(pullRequestRecord(b))
		if err != nil {
			if p != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodePullRequest = %v, %v, want ErrRecord", p, err)
			}
		} else {
			r, err := reviewindex.PullRequestRecord(idC, p)
			if err != nil {
				t.Fatalf("PullRequestRecord refuses a decoded value: %v", err)
			}
			if again, err := reviewindex.DecodePullRequest(r); err != nil || !proto.Equal(again, p) || len(r.UncheckedValue) > 2358 {
				t.Fatalf("second decoding = %v, %v, want %v", again, err, p)
			}
		}

		v, err := reviewindex.DecodeVersion(versionRecord(b))
		if err != nil {
			if v != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeVersion = %v, %v, want ErrRecord", v, err)
			}
			return
		}
		r, err := reviewindex.VersionRecord(idC, idB, 1, v)
		if err != nil {
			t.Fatalf("VersionRecord refuses a decoded value: %v", err)
		}
		if again, err := reviewindex.DecodeVersion(r); err != nil || !proto.Equal(again, v) || len(r.UncheckedValue) > 450 {
			t.Fatalf("second decoding = %v, %v, want %v", again, err, v)
		}
	})
}
