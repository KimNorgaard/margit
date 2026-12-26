package reviewdigest_test

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The values of the test vectors in docs/spec/13-storage-api.md, section 17.3.
const (
	operationID   = "01KDA000000000000000000001"
	marker        = "initial-01KDA000000000000000000002"
	repoID        = "01KDA000000000000000000003"
	pullRequestID = "01KDA000000000000000000004"
	versionID     = "01KDA000000000000000000005"
	accountID     = "01KDA000000000000000000006"
	otherID       = "01KDA000000000000000000007"
	subject       = "oidc-0123456789abcdef0123456789abcdef:alice"
	sourceRef     = "refs/heads/caf\xe9"
	targetRef     = "refs/heads/main"
)

var (
	sourceOID = strings.Repeat("1", 40)
	targetOID = strings.Repeat("2", 40)
	mergeBase = strings.Repeat("3", 40)
)

func binding() *margitv1.MergeBinding {
	return &margitv1.MergeBinding{
		OperationId:    operationID,
		Marker:         marker,
		ForgeClientId:  "forge-1",
		RepoId:         repoID,
		PullRequestId:  pullRequestID,
		VersionId:      versionID,
		SourceRef:      []byte(sourceRef),
		TargetRef:      []byte(targetRef),
		SourceOid:      sourceOID,
		TargetOid:      targetOID,
		MergeBase:      mergeBase,
		ActorAccountId: accountID,
		ActorSubject:   subject,
	}
}

func approval(withdrawalSeq uint64) *reviewdigest.Approval {
	return &reviewdigest.Approval{
		OperationID:   operationID,
		Marker:        marker,
		RepoID:        repoID,
		PullRequestID: pullRequestID,
		VersionID:     versionID,
		AccountID:     accountID,
		Subject:       subject,
		SourceRef:     []byte(sourceRef),
		TargetRef:     []byte(targetRef),
		SourceOID:     sourceOID,
		TargetOID:     targetOID,
		MergeBase:     mergeBase,
		WithdrawalSeq: withdrawalSeq,
	}
}

func withdrawal(reviewerID string) *reviewdigest.Withdrawal {
	return &reviewdigest.Withdrawal{
		OperationID:       operationID,
		Marker:            marker,
		RepoID:            repoID,
		PullRequestID:     pullRequestID,
		VersionID:         versionID,
		AccountID:         accountID,
		Subject:           subject,
		ReviewerAccountID: reviewerID,
	}
}

// Receipts will hold these digests, so they never change.
func TestVectors(t *testing.T) {
	for name, tt := range map[string]struct {
		got  []byte
		want string
	}{
		"merge": {
			reviewdigest.Merge(binding()),
			"33d400e8c7e718de92102830317976b6c02d7451f326ab261c11b4e87821964a31d4d96d20f21ab5ea5e05f651a439f0",
		},
		"approve": {
			reviewdigest.Approve(*approval(0)),
			"bbf9801a7c82da6732b00354031a97a390fb9aa31c2b15b0cce2c0c6664641cc1c510ee268e3b3b7d71fb92973f04a4b",
		},
		"approve after a withdrawal": {
			reviewdigest.Approve(*approval(42)),
			"5fe546a7ac6afd8a6b68dbe86385e5a337220ad34bd97999523d7d7c93ab49cfe37f0f7dc545478aa7f616d8b8992be4",
		},
		"withdraw own": {
			reviewdigest.Withdraw(*withdrawal(accountID)),
			"4404b4db5e85f9298f516a7f74f4932765a11457795ce58d12dbb96fbb03a002a5cb0bab191bdf9ad4c635f997eab391",
		},
		"withdraw as admin": {
			reviewdigest.Withdraw(*withdrawal(otherID)),
			"b0f8421c02d5a1d0d290d60b4dc7ab54621fb887ef7d7db2dba89cdee08953cb28f59db85b7eb69b69f374b7825924a7",
		},
	} {
		if got := hex.EncodeToString(tt.got); got != tt.want {
			t.Errorf("%s: digest = %s, want %s", name, got, tt.want)
		}
	}
}

// Every field counts, including one that a later change adds, and so does the
// place of each byte.
func TestDigestCoversFields(t *testing.T) {
	// Each entry returns a new request and a function that computes its digest.
	for name, request := range map[string]func() (any, func() []byte){
		"merge": func() (any, func() []byte) {
			b := binding()
			return b, func() []byte { return reviewdigest.Merge(b) }
		},
		"approve": func() (any, func() []byte) {
			a := approval(42)
			return a, func() []byte { return reviewdigest.Approve(*a) }
		},
		"withdraw": func() (any, func() []byte) {
			w := withdrawal(otherID)
			return w, func() []byte { return reviewdigest.Withdraw(*w) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			original, digest := request()
			seen := map[string]string{string(digest()): "no change"}
			check := func(change string, digest func() []byte) {
				t.Helper()
				d := string(digest())
				if other, ok := seen[d]; ok {
					t.Errorf("%s gives the same digest as %s", change, other)
				}
				seen[d] = change
			}

			previous := ""
			for _, f := range reflect.VisibleFields(reflect.TypeOf(original).Elem()) {
				if !f.IsExported() || f.Name == "RequestDigest" {
					continue
				}
				r, digest := request()
				v := reflect.ValueOf(r).Elem().FieldByIndex(f.Index)
				if v.Kind() == reflect.Uint64 {
					v.SetUint(v.Uint() + 1)
					check("another "+f.Name, digest)
					continue
				}
				value := text(v)
				setText(v, value+"x")
				check("a longer "+f.Name, digest)

				if previous != "" {
					before := reflect.ValueOf(r).Elem().FieldByName(previous)
					moved := text(before)
					setText(before, moved[:len(moved)-1])
					setText(v, moved[len(moved)-1:]+value)
					check("a byte moved from "+previous+" to "+f.Name, digest)
				}
				previous = f.Name
			}
		})
	}
}

// The digest can't cover itself, and storage computes it from a binding that
// already holds the forge's.
func TestMergeIgnoresRequestDigest(t *testing.T) {
	b := binding()
	b.RequestDigest = reviewdigest.Merge(b)
	if got := reviewdigest.Merge(b); string(got) != string(b.GetRequestDigest()) {
		t.Errorf("digest = %x with a request digest, %x without", got, b.GetRequestDigest())
	}
}

// text returns a string or byte slice field.
func text(v reflect.Value) string {
	if v.Kind() == reflect.String {
		return v.String()
	}
	return string(v.Bytes())
}

func setText(v reflect.Value, s string) {
	if v.Kind() == reflect.String {
		v.SetString(s)
		return
	}
	v.SetBytes([]byte(s))
}
