package reviewers

import (
	"encoding/hex"
	"testing"
)

// The database holds digests in this encoding, so a retry of an older request
// must produce the same one.
func TestRemoveDigest(t *testing.T) {
	const want = "61712e7fe1b01cb4ef053846d38df3946b7ea3d865c221a4286775fed179e5f4e8eb8d55d2ffb8f4c3cbaac74a486e0d"
	r := RemoveRequest{PullRequestID: "01JP0000000000000000000000", Handle: "bob"}
	if got := hex.EncodeToString(r.digest()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
