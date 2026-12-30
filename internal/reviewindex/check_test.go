package reviewindex_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func checkResult() *margitv1.ReviewCheckResult {
	return &margitv1.ReviewCheckResult{
		Context:         "ci/build",
		State:           margitv1.CheckState_CHECK_STATE_SUCCESS,
		Id:              idA,
		After:           6,
		Description:     "passed",
		TargetUrl:       "https://ci.example/1",
		ReporterSubject: "serviceaccount:ci",
		TokenId:         idB,
	}
}

// checkResultRecord returns a record with the key of checkResult and value b.
func checkResultRecord(tb testing.TB, b []byte) reviewindex.Record {
	tb.Helper()
	key, err := reviewindex.CheckResultKey(oid, "ci/build", "serviceaccount:ci")
	if err != nil {
		tb.Fatal(err)
	}
	return reviewindex.Record{Key: key, Seq: 7, UncheckedValue: b}
}

// The bytes are stored, so they never change.
func TestCheckResultBytes(t *testing.T) {
	field := func(num byte, s string) string { return string([]byte{num<<3 | 2, byte(len(s))}) + s }

	r, err := reviewindex.CheckResultRecord(oid, 7, checkResult())
	want := field(1, "ci/build") + "\x10\x02" + field(3, idA) + "\x20\x06" + field(5, "passed") +
		field(6, "https://ci.example/1") + field(7, "serviceaccount:ci") + field(8, idB)
	if err != nil || !bytes.Equal(r.Key, checkResultRecord(t, nil).Key) || r.Seq != 7 || string(r.UncheckedValue) != want {
		t.Errorf("CheckResultRecord = %+v, %v, want value %q", r, err, want)
	}
	for state, want := range map[margitv1.CheckState]int32{
		margitv1.CheckState_CHECK_STATE_PENDING: 1,
		margitv1.CheckState_CHECK_STATE_SUCCESS: 2,
		margitv1.CheckState_CHECK_STATE_FAILURE: 3,
		margitv1.CheckState_CHECK_STATE_ERROR:   4,
		margitv1.CheckState_CHECK_STATE_SKIPPED: 5,
	} {
		if int32(state) != want {
			t.Errorf("%v = %d, want %d", state, state, want)
		}
	}
}

// The largest value passes through a node, and a stored record can have up to
// 4,096 bytes.
func TestCheckResultLimits(t *testing.T) {
	c := &margitv1.ReviewCheckResult{
		Context:         strings.Repeat("c", 255),
		State:           margitv1.CheckState_CHECK_STATE_SKIPPED,
		Id:              idC,
		After:           math.MaxUint64 - 1,
		Description:     strings.Repeat("d", 255),
		TargetUrl:       "https://ci.example/" + strings.Repeat("u", 1024-19),
		ReporterSubject: "serviceaccount:" + strings.Repeat("s", 39),
		TokenId:         idC,
	}
	r, err := reviewindex.CheckResultRecord(oid, math.MaxUint64, c)
	if err != nil || len(r.UncheckedValue) != 1668 {
		t.Fatalf("CheckResultRecord = %d bytes, %v, want 1668", len(r.UncheckedValue), err)
	}

	n := reviewindex.NewRoot(idA)
	n.Records = []reviewindex.Record{r}
	parts, err := n.Pack()
	if err != nil || len(parts) != 1 {
		t.Fatalf("Pack = %d parts, %v", len(parts), err)
	}
	n, err = reviewindex.DecodeRoot(parts[0].Bytes, idA)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reviewindex.DecodeCheckResult(n.Records[0]); err != nil || !proto.Equal(got, c) {
		t.Errorf("DecodeCheckResult = %v, %v", got, err)
	}

	// Decoding keeps the last value of a string that occurs twice, so the
	// padding shows that the size is that of the stored record.
	for size, ok := range map[int]bool{4096: true, 4097: false} {
		stored := func(value []byte) int {
			r := checkResultRecord(t, value)
			return proto.Size(&margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: value})
		}
		value := marshal(t, checkResult())
		n := size - stored(make([]byte, 1000)) + 1000 - len(value) - 3
		b := protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), strings.Repeat("p", n))
		b = append(b, value...)
		if got := stored(b); got != size {
			t.Fatalf("record has %d bytes, want %d", got, size)
		}
		_, err := reviewindex.DecodeCheckResult(checkResultRecord(t, b))
		if ok != (err == nil) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%d bytes: %v", size, err)
		}
	}
}

func TestCheckResultValues(t *testing.T) {
	at := func(u string) func(*margitv1.ReviewCheckResult) {
		return func(c *margitv1.ReviewCheckResult) { c.TargetUrl = u }
	}
	named := func(s string) func(*margitv1.ReviewCheckResult) {
		return func(c *margitv1.ReviewCheckResult) { c.Context = s }
	}
	by := func(s string) func(*margitv1.ReviewCheckResult) {
		return func(c *margitv1.ReviewCheckResult) { c.ReporterSubject = s }
	}
	in := func(s margitv1.CheckState) func(*margitv1.ReviewCheckResult) {
		return func(c *margitv1.ReviewCheckResult) { c.State = s }
	}
	for name, tt := range map[string]struct {
		change func(*margitv1.ReviewCheckResult)
		ok     bool
	}{
		"unchanged":              {func(*margitv1.ReviewCheckResult) {}, true},
		"context with spaces":    {named(" Build / \u00e6 "), true},
		"no context":             {named(""), false},
		"long context":           {named(strings.Repeat("c", 256)), false},
		"long context in runes":  {named(strings.Repeat("\u00e6", 128)), false},
		"context isn't UTF-8":    {named("\xff"), false},
		"newline in context":     {named("ci\n"), false},
		"DEL in context":         {named("ci\x7f"), false},
		"C1 control in context":  {named("ci\u0085"), false},
		"pending":                {in(1), true},
		"failure":                {in(3), true},
		"error":                  {in(4), true},
		"skipped":                {in(5), true},
		"no state":               {in(0), false},
		"unknown state":          {in(6), false},
		"negative state":         {in(-1), false},
		"no ID":                  {func(c *margitv1.ReviewCheckResult) { c.Id = "" }, false},
		"lowercase ID":           {func(c *margitv1.ReviewCheckResult) { c.Id = strings.ToLower(idA) }, false},
		"first result":           {func(c *margitv1.ReviewCheckResult) { c.After = 0 }, true},
		"after the creation":     {func(c *margitv1.ReviewCheckResult) { c.After = 1 }, false},
		"after sequence 2":       {func(c *margitv1.ReviewCheckResult) { c.After = 2 }, true},
		"after its own sequence": {func(c *margitv1.ReviewCheckResult) { c.After = 7 }, false},
		"after a later one":      {func(c *margitv1.ReviewCheckResult) { c.After = 8 }, false},
		"no description":         {func(c *margitv1.ReviewCheckResult) { c.Description = "" }, true},
		"longest description":    {func(c *margitv1.ReviewCheckResult) { c.Description = strings.Repeat("d", 255) }, true},
		"long description":       {func(c *margitv1.ReviewCheckResult) { c.Description = strings.Repeat("d", 256) }, false},
		"bytes as description":   {func(c *margitv1.ReviewCheckResult) { c.Description = "\xff" }, false},
		"no URL":                 {at(""), true},
		"http URL":               {at("http://ci:8080/run?id=1#log"), true},
		"longest URL":            {at("http://ci/" + strings.Repeat("u", 1014)), true},
		"long URL":               {at("http://ci/" + strings.Repeat("u", 1015)), false},
		"script URL":             {at("javascript:alert(1)"), false},
		"relative URL":           {at("/run/1"), false},
		"URL without a scheme":   {at("//ci.example/1"), false},
		"URL without a host":     {at("https:///1"), false},
		"opaque URL":             {at("https:ci.example"), false},
		"URL with a password":    {at("https://ci:password@ci.example/run/42"), false},
		"URL with a user":        {at("https://token@ci.example/run/42"), false},
		"URL with no user name":  {at("https://:password@ci.example/run/42"), false},
		"URL with empty user":    {at("https://@ci.example/run/42"), false},
		"at sign in URL path":    {at("https://ci.example/@team/run?by=a@b#c@d"), true},
		"newline in URL":         {at("https://ci.example/\n"), false},
		"newline in fragment":    {at("https://ci.example/run#log\nnext"), false},
		"DEL in fragment":        {at("https://ci.example/run#\x7f"), false},
		"C1 control in URL":      {at("https://ci.example/\u0085"), false},
		"escaped newline in URL": {at("https://ci.example/run#log%0Anext"), true},
		"no reporter":            {by(""), false},
		"human":                  {by(subject("alice")), false},
		"reporter without name":  {by("serviceaccount:"), false},
		"bad reporter name":      {by("serviceaccount:CI"), false},
		"long reporter name":     {by("serviceaccount:" + strings.Repeat("s", 40)), false},
		"no token":               {func(c *margitv1.ReviewCheckResult) { c.TokenId = "" }, false},
		"short token":            {func(c *margitv1.ReviewCheckResult) { c.TokenId = idB[:25] }, false},
		"unknown field":          {func(c *margitv1.ReviewCheckResult) { c.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01}) }, false},
		"wrong wire type":        {func(c *margitv1.ReviewCheckResult) { c.ProtoReflect().SetUnknown([]byte{0x08, 0x01}) }, false},
		"empty":                  {func(c *margitv1.ReviewCheckResult) { proto.Reset(c) }, false},
	} {
		c := checkResult()
		tt.change(c)
		r, err := reviewindex.CheckResultRecord(oid, 7, c)
		checkBuilt(t, name, r, err, tt.ok)

		// proto.Marshal refuses a string that isn't UTF-8.
		b, err := proto.Marshal(c)
		if err != nil {
			continue
		}
		stored := checkResultRecord(t, b)
		if key, err := reviewindex.CheckResultKey(oid, c.GetContext(), c.GetReporterSubject()); err == nil {
			stored.Key = key
		}
		got, err := reviewindex.DecodeCheckResult(stored)
		if tt.ok != (err == nil) || tt.ok != proto.Equal(got, c) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: DecodeCheckResult = %v, %v", name, got, err)
		}
	}
}

func TestCheckResultCredentialParams(t *testing.T) {
	for suffix, ok := range map[string]bool{
		"?access_token=s":               false,
		"?id=1&access_token=s":          false,
		"?id=1;access_token=s":          false,
		"?ACCESS_Token=s":               false,
		"?%61ccess%5Ftoken=s":           false,
		"?access_token=":                false,
		"?a=%zz&access_token=s":         false,
		"#access_token=s":               false,
		"#id=1&access%5ftoken=s":        false,
		"#/run?access_token=s":          false,
		"?id=1#%61ccess_token=s":        false,
		"?refresh_token=s":              false,
		"?id_token=s":                   false,
		"?private_token=s":              false,
		"?job_token=s":                  false,
		"?token=s":                      false,
		"?client_secret=s":              false,
		"?password=s":                   false,
		"?api_key=s":                    false,
		"?apikey=s":                     false,
		"?X-Amz-Signature=s":            false,
		"?X-Goog-Signature=s":           false,
		"?id=1&tab=log#step:2:10":       true,
		"?a=1;b=2":                      true,
		"?a=%zz":                        true,
		"#access_token":                 true,
		"?q=access_token":               true,
		"?q=a%26access_token%3Ds":       true,
		"?tokens=3&max_token=4":         true,
		"/access_token=s":               true,
		"?%2561ccess_token=s":           true,
		"?session=looks-like-a-secret#": true,
	} {
		c := checkResult()
		c.TargetUrl = "https://ci.example/run/42" + suffix
		if reviewindex.ValidTargetURL(c.GetTargetUrl()) != ok {
			t.Errorf("ValidTargetURL with %s: want %t", suffix, ok)
		}
		_, built := reviewindex.CheckResultRecord(oid, 7, c)
		_, decoded := reviewindex.DecodeCheckResult(checkResultRecord(t, marshal(t, c)))
		for _, err := range []error{built, decoded} {
			if ok != (err == nil) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
				t.Errorf("%s: %v, want success %t", suffix, err, ok)
			}
		}
	}
}

// Protobuf keeps the low 32 bits of the state, which here say success.
func TestCheckResultStateTruncated(t *testing.T) {
	valid := marshal(t, checkResult())
	for state, ok := range map[uint64]bool{2: true, 1<<32 + 2: false, 1<<63 + 2: false} {
		b := protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), state)
		for name, b := range map[string][]byte{
			"last":  append(valid[:len(valid):len(valid)], b...),
			"first": append(b[:len(b):len(b)], valid...),
		} {
			got, err := reviewindex.DecodeCheckResult(checkResultRecord(t, b))
			if ok != (err == nil) || ok != proto.Equal(got, checkResult()) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
				t.Errorf("state %d %s: DecodeCheckResult = %v, %v", state, name, got, err)
			}
			if err := reviewindex.CheckStoredState(b); ok != (err == nil) {
				t.Errorf("state %d %s: CheckStoredState = %v, want success %t", state, name, err, ok)
			}
		}
	}
}

func TestCheckResultRefused(t *testing.T) {
	for _, bad := range []string{"", strings.Repeat("0", 40), strings.ToUpper(oid)} {
		if r, err := reviewindex.CheckResultRecord(bad, 7, checkResult()); !errors.Is(err, reviewindex.ErrKey) || r.Key != nil {
			t.Errorf("OID %q: %+v, %v, want ErrKey", bad, r, err)
		}
	}
	r, err := reviewindex.CheckResultRecord(oid, 7, nil)
	checkBuilt(t, "nil result", r, err, false)

	// Sequence 1 creates the repository, so 2 is the first that can hold a report.
	first := checkResult()
	first.After = 0
	for seq, ok := range map[uint64]bool{0: false, 1: false, 2: true} {
		r, err := reviewindex.CheckResultRecord(oid, seq, first)
		checkBuilt(t, fmt.Sprintf("built at sequence %d", seq), r, err, ok)
		stored := checkResultRecord(t, marshal(t, first))
		stored.Seq = seq
		c, err := reviewindex.DecodeCheckResult(stored)
		if ok != (err == nil) || ok != proto.Equal(c, first) || err != nil && !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("decoded at sequence %d: %v, %v, want success %t", seq, c, err, ok)
		}
	}

	key := func(checkContext, reporter string) []byte {
		k, err := reviewindex.CheckResultKey(oid, checkContext, reporter)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	b := marshal(t, checkResult())
	good := checkResultRecord(t, b)
	for name, r := range map[string]reviewindex.Record{
		"zero record":        {},
		"another context":    {Key: key("ci/test", "serviceaccount:ci"), Seq: 7, UncheckedValue: b},
		"another reporter":   {Key: key("ci/build", "serviceaccount:cd"), Seq: 7, UncheckedValue: b},
		"approval key":       approvalRecord(b),
		"malformed key":      {Key: good.Key[:88], Seq: 7, UncheckedValue: b},
		"without a sequence": {Key: good.Key, UncheckedValue: b},
		"no value":           checkResultRecord(t, nil),
		"truncated":          checkResultRecord(t, b[:len(b)-1]),
		"broken end":         checkResultRecord(t, append(b[:len(b):len(b)], 0x0a)),
		"approval value":     checkResultRecord(t, marshal(t, approval())),
	} {
		if c, err := reviewindex.DecodeCheckResult(r); c != nil || !errors.Is(err, reviewindex.ErrRecord) {
			t.Errorf("%s: %v, %v, want ErrRecord", name, c, err)
		}
	}
}

// A refused reporter must not cost memory in proportion to its size.
func TestCheckResultKeyAllocs(t *testing.T) {
	reporter := "serviceaccount:" + strings.Repeat("x", 1<<20)
	got := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		for b.Loop() {
			_, _ = reviewindex.CheckResultKey(oid, "ci", reporter)
		}
	})
	if got.AllocedBytesPerOp() > 1<<10 {
		t.Errorf("refusing the reporter allocated %d bytes, want at most 1024", got.AllocedBytesPerOp())
	}
}

// Errors must not repeat what the record holds.
func TestCheckResultErrorsOmitInput(t *testing.T) {
	const secret = "S3CRET"
	for name, change := range map[string]func(*margitv1.ReviewCheckResult){
		"context":     func(c *margitv1.ReviewCheckResult) { c.Context = secret + "\n" },
		"ID":          func(c *margitv1.ReviewCheckResult) { c.Id = secret },
		"description": func(c *margitv1.ReviewCheckResult) { c.Description = strings.Repeat(secret, 50) },
		"URL":         func(c *margitv1.ReviewCheckResult) { c.TargetUrl = "https://" + secret + "\n" },
		"password":    func(c *margitv1.ReviewCheckResult) { c.TargetUrl = "https://ci:" + secret + "@ci.example/" },
		"parameter":   func(c *margitv1.ReviewCheckResult) { c.TargetUrl = "https://ci.example/?access_token=" + secret },
		"reporter":    func(c *margitv1.ReviewCheckResult) { c.ReporterSubject = "serviceaccount:" + secret },
		"token":       func(c *margitv1.ReviewCheckResult) { c.TokenId = secret },
	} {
		c := checkResult()
		change(c)
		_, built := reviewindex.CheckResultRecord(oid, 7, c)
		_, decoded := reviewindex.DecodeCheckResult(checkResultRecord(t, marshal(t, c)))
		for _, err := range []error{built, decoded} {
			if !errors.Is(err, reviewindex.ErrRecord) || strings.Contains(err.Error(), secret) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

// Whatever the decoder accepts, the writer accepts too and encodes to a value
// that decodes to the same message.
func FuzzDecodeCheckResult(f *testing.F) {
	unknown := checkResult()
	unknown.ProtoReflect().SetUnknown([]byte{0x98, 0x06, 0x01})
	b := marshal(f, checkResult())
	truncated := protowire.AppendVarint([]byte{0x10}, 1<<32+2)
	for _, seed := range [][]byte{
		nil,
		{0xff},
		b, append(b[:len(b):len(b)], b...), b[:len(b)-1], append(b[:len(b):len(b)], truncated...),
		marshal(f, unknown), marshal(f, approval()), make([]byte, 5000),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		// The key follows the value where it can, so that the fuzzer gets past
		// the comparison of the two.
		stored := checkResultRecord(t, b)
		raw := &margitv1.ReviewCheckResult{}
		if proto.Unmarshal(b, raw) == nil {
			if key, err := reviewindex.CheckResultKey(oid, raw.GetContext(), raw.GetReporterSubject()); err == nil {
				stored.Key = key
			}
		}
		c, err := reviewindex.DecodeCheckResult(stored)
		if err != nil {
			if c != nil || !errors.Is(err, reviewindex.ErrRecord) {
				t.Fatalf("DecodeCheckResult = %v, %v, want ErrRecord", c, err)
			}
			return
		}
		r, err := reviewindex.CheckResultRecord(oid, 7, c)
		if err != nil {
			t.Fatalf("CheckResultRecord refuses a decoded value: %v", err)
		}
		if !bytes.Equal(r.Key, stored.Key) || len(r.UncheckedValue) > 1668 {
			t.Fatalf("CheckResultRecord = %+v, want key %q", r, stored.Key)
		}
		if again, err := reviewindex.DecodeCheckResult(r); err != nil || !proto.Equal(again, c) {
			t.Fatalf("second decoding = %v, %v, want %v", again, err, c)
		}
	})
}
