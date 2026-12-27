package client

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// FuzzCompareForRegistration checks that a comparison gives a marker only if its
// review has exactly that one, null included, and a seq only if it has that one, that a
// refusal holds no text from the response, and that Compare never depends on the review.
func FuzzCompareForRegistration(f *testing.F) {
	const id = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	for _, member := range []string{
		``,
		`,"other":1`,
		`,"review":null`,
		`,"review":{}`,
		`,"review":[]`,
		`,"review":{"marker":null}`,
		`,"review":{"marker":"initial-` + id + `"}`,
		`,"review":{"marker":"restored-` + id + `"}`,
		`,"review":{"marker":"initial-` + id + `\n"}`,
		`,"review":{"marker":"\u0069nitial-` + id + `"}`,
		`,"review":{"Marker":null}`,
		`,"review":{"marker":null,"marker":null}`,
		`,"review":{"marker":null},"review":{"marker":null}`,
		`,"review":{"marker":null,"other":[{}]}`,
		`,"review":{"marker":nul`,
		`,"review":{"marker":"initial-` + id + `","source_seq":7,"target_seq":3}`,
		`,"review":{"marker":"initial-` + id + `","source_seq":null}`,
		`,"review":{"marker":null,"source_seq":0}`,
		`,"review":{"marker":null,"target_seq":"3"}`,
	} {
		f.Add(member)
	}
	oid := strings.Repeat("a", 40)

	f.Fuzz(func(t *testing.T, member string) {
		body := reviewBody(oid, member)
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1}, nil
		})})
		plain, plainErr := c.Compare(t.Context(), "acme", "app", oid, oid)
		if plainErr == nil && plain.Review != nil {
			t.Fatalf("Compare of %q gave the review %+v", body, plain.Review)
		}

		got, err := c.CompareForRegistration(t.Context(), "acme", "app", oid, oid)
		if err != nil {
			if got != nil {
				t.Fatalf("got %+v with the error %v", got, err)
			}
			if plainErr == nil && (!errors.Is(err, errReview) || err.Error() != "client: compare for registration: "+errReview.Error()) {
				t.Fatalf("%q gave %v, want only errReview", body, err)
			}
			return
		}
		if plainErr != nil {
			t.Fatalf("%q passed with review, but Compare gave %v", body, plainErr)
		}

		// Raw values, so that a member the client ignores can't fail the check.
		var sent struct {
			Review map[string]jsontext.Value `json:"review"`
		}
		if err := json.Unmarshal([]byte(body), &sent); err != nil {
			t.Fatalf("%q passed, but its review doesn't decode: %v", body, err)
		}
		raw, ok := sent.Review["marker"]
		if !ok || got.Review == nil {
			t.Fatalf("%q without a marker gave %+v", body, got.Review)
		}
		for name, seq := range map[string]*uint64{"source_seq": got.Review.SourceSeq, "target_seq": got.Review.TargetSeq} {
			want, ok := sent.Review[name]
			switch {
			case !ok || string(want) == "null":
				if seq != nil {
					t.Fatalf("%q without a %s gave %d", body, name, *seq)
				}
			case seq == nil || *seq == 0 || strconv.FormatUint(*seq, 10) != string(want):
				t.Fatalf("%q gave another %s", body, name)
			}
		}
		var marker *string
		if err := json.Unmarshal(raw, &marker); err != nil {
			t.Fatalf("%q passed, but its marker doesn't decode: %v", body, err)
		}
		if got.Review.Marker == nil {
			if marker != nil {
				t.Fatalf("%q gave a null marker", body)
			}
			return
		}
		sentID, ok := strings.CutPrefix(*got.Review.Marker, "initial-")
		if marker == nil || *marker != *got.Review.Marker || !ok || !ulidForm.MatchString(sentID) {
			t.Fatalf("%q gave the marker %q", body, *got.Review.Marker)
		}
	})
}
