package reviewers

import (
	"encoding/hex"
	"testing"
)

// The database holds digests in this encoding, so a retry of an older request
// must produce the same one.
func TestAssignDigest(t *testing.T) {
	const want = "21bad41262e30c04d06c09b289f51c5b3ea3c045bfb2778fc68ce1f1c0ee8c993787a9478760ccd0cc02935480ac39d9"
	r := AssignRequest{PullRequestID: "01JP0000000000000000000000", Handle: "bob"}
	if got := hex.EncodeToString(r.digest()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
