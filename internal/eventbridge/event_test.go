package eventbridge

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const (
	oidA = "1111111111111111111111111111111111111111"
	oidB = "2222222222222222222222222222222222222222"
)

var repo = Repo{
	ID:            "01JF8Z5Y6Q3W2V1T0S9R8P7N6M",
	Org:           "acme",
	Name:          "app",
	DefaultBranch: []byte("refs/heads/main"),
	Private:       true,
	PublicURL:     "https://git.example.com",
}

func TestPayload(t *testing.T) {
	for name, u := range map[string]*margitv1.RefUpdate{
		"update":  {Ref: []byte("refs/heads/main"), OldOid: oidA, NewOid: oidB},
		"created": {Ref: []byte("refs/tags/v1.0.0"), NewOid: oidB},
		"deleted": {Ref: []byte("refs/heads/topic"), OldOid: oidA},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Payload(repo, u)
			if err != nil {
				t.Fatal(err)
			}
			golden := filepath.Join("testdata", name+".json")
			if *update {
				if err := os.WriteFile(golden, append(got, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if string(got)+"\n" != string(want) {
				t.Fatalf("payload\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestPayloadInvalidUTF8(t *testing.T) {
	r := repo
	r.DefaultBranch = []byte("refs/heads/caf\xe9")
	got, err := Payload(r, &margitv1.RefUpdate{Ref: []byte("refs/heads/caf\xe9"), OldOid: oidA, NewOid: oidB})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "\"ref\":\"refs/heads/caf\ufffd\"") || !strings.Contains(string(got), "\"default_branch\":\"caf\ufffd\"") {
		t.Fatalf("payload %s, want U+FFFD for the invalid byte", got)
	}
}

var uuidV8 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestEventID(t *testing.T) {
	ref := []byte("refs/heads/main")
	// Computed by hand from the definition in ADR 0024. Receivers dedupe on
	// the ID, so a release that changes it delivers every event again.
	const want = "b6358fcc-4801-8229-aa53-fed81a96fa4c"
	id := EventID(repo.ID, 12, ref)
	if id != want {
		t.Fatalf("EventID = %s, want %s", id, want)
	}
	seen := map[string]string{id: "base"}
	for name, other := range map[string]string{
		"repository": EventID("01JF8Z5Y6Q3W2V1T0S9R8P7N6N", 12, ref),
		"sequence":   EventID(repo.ID, 13, ref),
		"ref":        EventID(repo.ID, 12, []byte("refs/heads/topic")),
		// The zero byte after each part keeps these apart.
		"boundary": EventID(repo.ID+"1", 2, ref),
	} {
		if prev, dup := seen[other]; dup {
			t.Errorf("%s gives the same ID as %s", name, prev)
		}
		seen[other] = name
	}
	for i := range uint64(256) {
		if id := EventID(repo.ID, i, ref); !uuidV8.MatchString(id) {
			t.Fatalf("EventID = %s, not an RFC 9562 version 8 UUID", id)
		}
	}
}

// TestSignature checks the example from GitHub's "Validating webhook
// deliveries" documentation.
func TestSignature(t *testing.T) {
	const want = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got := signature([]byte("It's a Secret to Everybody"), []byte("Hello, World!")); got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}
