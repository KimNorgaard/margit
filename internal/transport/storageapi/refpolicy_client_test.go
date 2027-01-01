package storageapi_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// policyClient returns a client of e with token. A nil rt is the default transport.
func policyClient(e *env, token string, rt http.RoundTripper) *client.Client {
	return client.New(e.srv.URL, func(context.Context) (string, error) { return token, nil }, &http.Client{Transport: rt})
}

func approvalRule(ref string, approvals uint64) storageapiv1.RefPolicyRule {
	return storageapiv1.RefPolicyRule{RefRaw: []byte(ref), RequiredApprovals: &approvals}
}

func policyAt(revision string, rules ...storageapiv1.RefPolicyRule) storageapiv1.RefPolicy {
	return storageapiv1.RefPolicy{Revision: &revision, Rules: rules}
}

func clientGetPolicy(t *testing.T, c *client.Client) *storageapiv1.RefPolicy {
	t.Helper()
	p, err := c.GetRefPolicy(t.Context(), "acme", "app")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return p
}

// clientSetPolicy expects c to set p and returns the new revision.
func clientSetPolicy(t *testing.T, c *client.Client, p storageapiv1.RefPolicy) string {
	t.Helper()
	got, err := c.SetRefPolicy(t.Context(), "acme", "app", p)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	return *got.Revision
}

// clientRefused expects storage to refuse p from c with the status and code of want, without a write.
func (e *env) clientRefused(id, name string, c *client.Client, p storageapiv1.RefPolicy, want client.Error) {
	e.t.Helper()
	before := read(e.t, e, id).Version
	got, err := c.SetRefPolicy(e.t.Context(), "acme", "app", p)
	checkClientRefusal(e.t, name, err, want.Code)
	if ce, ok := errors.AsType[*client.Error](err); got != nil || !ok || ce.StatusCode != want.StatusCode {
		e.t.Errorf("%s: got %+v, %v, want status %d", name, got, err, want.StatusCode)
	}
	if read(e.t, e, id).Version != before {
		e.t.Errorf("%s: the refused request changed the manifest", name)
	}
}

// The reply to a change gets lost after storage commits. The same request then succeeds on
// another pod without a write, until another admin changes the rules. The pods share only
// the bucket and have no forge credentials, so the bucket and a scoped token are enough.
func TestClientRefPolicyLostReply(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	c := policyClient(e, "appadmin", nil)
	first := clientSetPolicy(t, c, policyAt("", approvalRule(main, 1)))

	sent := 0
	lossy := policyClient(e, "appadmin", transportFunc(func(r *http.Request) (*http.Response, error) {
		sent++
		res, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("storage answered %d, want 200", res.StatusCode)
		}
		return nil, errors.New("connection lost")
	}))
	change := policyAt(first, approvalRule(main, 2))
	if got, err := lossy.SetRefPolicy(t.Context(), "acme", "app", change); got != nil || !errors.Is(err, client.ErrOutcomeUnknown) {
		t.Fatalf("lost reply: got %+v, %v, want an unknown outcome", got, err)
	}
	if sent != 1 {
		t.Errorf("the client sent the change %d times, want once", sent)
	}
	committed := read(t, e, id)
	second := committed.Manifest.GetRefPolicy().GetRevision()
	if second == first {
		t.Fatal("the change didn't land")
	}

	pod := e.pod(func(cfg *storageapi.Config) {
		if cfg.ForgeClients != nil || cfg.ReviewerSecrets != nil {
			t.Error("the pod has forge credentials")
		}
	})
	c = policyClient(pod, "appadmin", nil)
	for range 2 {
		if again := clientSetPolicy(t, c, change); again != second {
			t.Errorf("retry: revision %q, want %q", again, second)
		}
	}
	if read(t, e, id).Version != committed.Version {
		t.Error("the retry changed the manifest")
	}
	if got := *clientGetPolicy(t, policyClient(pod, "appreader", nil)).Revision; got != second {
		t.Errorf("get after the retry: revision %q, want %q", got, second)
	}

	back := clientSetPolicy(t, c, policyAt(second, approvalRule(main, 1)))
	pod.clientRefused(id, "retry after another change", c, change, client.Error{StatusCode: http.StatusConflict})
	pod.checkPolicy(main+"=1", back)
}

// Two admins edit the same revision. The later one is refused, sees the other edit whole,
// and can then make the change on top of it.
func TestClientRefPolicyStale(t *testing.T) {
	const main, dev = "refs/heads/main", "refs/heads/dev"
	e, id := newPolicyEnv(t)
	c := policyClient(e, "appadmin", nil)
	clientSetPolicy(t, c, policyAt("", approvalRule(main, 1)))
	mine, theirs := clientGetPolicy(t, c), clientGetPolicy(t, c)

	theirs.Rules = append(theirs.Rules, approvalRule(dev, 3))
	competing, err := policyClient(e, "acmeadmin", nil).SetRefPolicy(t.Context(), "acme", "app", *theirs)
	if err != nil {
		t.Fatal(err)
	}
	*mine.Rules[0].RequiredApprovals = 2
	e.clientRefused(id, "stale", c, *mine, client.Error{StatusCode: http.StatusConflict})

	current := clientGetPolicy(t, c)
	if !reflect.DeepEqual(current, competing) {
		t.Errorf("after the refusal: got %+v, want the competing edit %+v", current, competing)
	}
	e.checkPolicy(dev+"=3 "+main+"=1", *competing.Revision)

	// Storage sorts dev first.
	*current.Rules[1].RequiredApprovals = 2
	merged := clientSetPolicy(t, c, *current)
	e.checkPolicy(dev+"=3 "+main+"=2", merged)
}

// A caller without admin on the repository can't set the policy, and one without read
// gets an error and no empty policy.
func TestClientRefPolicyAccess(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	revision := clientSetPolicy(t, policyClient(e, "appadmin", nil), policyAt("", approvalRule(main, 1)))
	for name, tc := range map[string]struct {
		token    string
		get, set int
	}{
		"anonymous":          {"", http.StatusUnauthorized, http.StatusUnauthorized},
		"unknown token":      {"nope", http.StatusUnauthorized, http.StatusUnauthorized},
		"read only":          {"appreader", http.StatusOK, http.StatusForbidden},
		"other organization": {"other", http.StatusForbidden, http.StatusForbidden},
		"host admin":         {"admin", http.StatusForbidden, http.StatusForbidden},
	} {
		c := policyClient(e, tc.token, nil)
		e.clientRefused(id, name, c, policyAt(revision, approvalRule(main, 0)), client.Error{StatusCode: tc.set})
		got, err := c.GetRefPolicy(t.Context(), "acme", "app")
		if tc.get == http.StatusOK {
			if err != nil || *got.Revision != revision {
				t.Errorf("%s: get: got %+v, %v, want revision %q", name, got, err, revision)
			}
		} else if ce, ok := errors.AsType[*client.Error](err); got != nil || !ok || ce.StatusCode != tc.get {
			t.Errorf("%s: get: got %+v, %v, want status %d", name, got, err, tc.get)
		}
	}
	e.checkPolicy(main+"=1", revision)
}

// A full manifest refuses a change with its own code and keeps the policy. A retry of the
// change that is already stored still succeeds, and the refused request does once there is
// room.
func TestClientRefPolicyManifestTooLarge(t *testing.T) {
	const main = "refs/heads/main"
	e, id := newPolicyEnv(t)
	c := policyClient(e, "appadmin", nil)
	stored := policyAt("", approvalRule(main, 1))
	first := clientSetPolicy(t, c, stored)
	e.fill(id)

	change := policyAt(first, approvalRule(main, 2))
	e.clientRefused(id, "full", c, change, client.Error{StatusCode: http.StatusConflict, Code: client.CodeManifestTooLarge})
	e.checkPolicy(main+"=1", first)
	if again := clientSetPolicy(t, c, stored); again != first {
		t.Errorf("replay: revision %q, want %q", again, first)
	}

	e.makeRoom(e.w, id)
	e.checkPolicy(main+"=2", clientSetPolicy(t, c, change))
}
