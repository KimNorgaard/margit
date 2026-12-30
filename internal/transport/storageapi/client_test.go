package storageapi_test

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// clientOf returns a client of e with carol's token, through an HTTPS proxy that
// answers a POST with status and body once e has answered it. A zero status passes
// the answer on.
func clientOf(t *testing.T, e *env, status int, body string) *client.Client {
	t.Helper()
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, e.srv.URL+r.URL.RequestURI(), r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		req.Header = r.Header
		res, err := noRedirect.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = res.Body.Close() }()
		if r.Method == http.MethodPost && status != 0 {
			if res.StatusCode != http.StatusOK {
				t.Errorf("storage answered %d, want 200", res.StatusCode)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		maps.Copy(w.Header(), res.Header)
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	t.Cleanup(proxy.Close)
	return client.New(proxy.URL, func(context.Context) (string, error) { return carolToken, nil }, proxy.Client())
}

// A proxy answers a registration that committed with a 409 that has no code. The
// client must not take that for a refusal, and finds the registration by its IDs
// or by sending the same request again.
func TestClientRegistrationReplacedAnswer(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(nil)
	const codeless = `{"message":"conflict","request_id":"01JF0000000000000000000001"}`
	proxied, direct := clientOf(t, e, http.StatusConflict, codeless), clientOf(t, e, 0, "")
	for _, w := range r.writes() {
		register := (*client.Client).RegisterVersion
		if w.name == "first" {
			register = (*client.Client).RegisterPullRequest
		}
		absent, ok := errors.AsType[*client.Error](direct.GetRegistration(t.Context(), "acme", "app", forgeCredential, w.want))
		if !ok || absent.Code != client.CodeNotRegistered {
			t.Errorf("%s: before, got %+v, want not_registered", w.name, absent)
		}

		err := register(proxied, t.Context(), "acme", "app", forgeCredential, w.want)
		if e, ok := errors.AsType[*client.Error](err); !errors.Is(err, client.ErrOutcomeUnknown) || !ok || e.StatusCode != http.StatusConflict || e.Code != "" {
			t.Errorf("%s: err %v, want an unknown outcome with the 409", w.name, err)
		}
		r.unchanged(w.name, func() {
			if err := direct.GetRegistration(t.Context(), "acme", "app", forgeCredential, w.want); err != nil {
				t.Errorf("%s: get: %v", w.name, err)
			}
			if err := register(direct, t.Context(), "acme", "app", forgeCredential, w.want); err != nil {
				t.Errorf("%s: again: %v", w.name, err)
			}
			other := w.want
			other.SourceOid = other.TargetOid
			if err := direct.GetRegistration(t.Context(), "acme", "app", forgeCredential, other); !errors.Is(err, client.ErrRegistrationMismatch) {
				t.Errorf("%s: get with another commit: %v, want ErrRegistrationMismatch", w.name, err)
			}
			checkClientRefusal(t, w.name, register(direct, t.Context(), "acme", "app", forgeCredential, other), client.CodeRegistrationMismatch)
		})
	}
}

// The client gets its forge's receipts by their bindings and lists them over two
// pages, also after a restore. The routes refuse every request with an Authorization
// header, so it sends none although it has a token.
func TestClientMergeReceipts(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	want := make([]storageapiv1.MergeReceipt, 0, 101)
	for op := range cap(want) {
		send, outcome := doCancel, outcomeCanceled
		if op == 0 {
			send, outcome = doMerge, "committed"
		}
		body := m.binding(op)
		want = append(want, m.settled(send.name, send.send(e, body), body, outcome))
	}
	check := func(name string, c *client.Client) {
		t.Helper()
		for _, w := range []storageapiv1.MergeReceipt{want[0], want[100]} {
			got, err := c.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, w.Binding)
			if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", w) {
				t.Errorf("%s: got %+v, %v, want %+v", name, got, err, w)
			}
		}
		list := make([]storageapiv1.MergeReceipt, 0, len(want))
		q := client.ReceiptQuery{RepositoryID: m.repoID}
		for _, n := range []int{100, 1} {
			page, err := c.ListMergeReceipts(t.Context(), "acme", "app", mergeCredential, q)
			if err != nil || len(page.Receipts) != n || (page.Next != "") != (n == 100) {
				t.Fatalf("%s: page %+v, %v, want %d receipts", name, page, err, n)
			}
			list, q.Cursor = append(list, page.Receipts...), page.Next
		}
		if fmt.Sprintf("%+v", list) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: list %+v, want %+v", name, list, want)
		}
	}
	c := clientOf(t, e, 0, "")
	m.unchanged("reads", func() {
		check("before", c)
		check("restored", clientOf(t, m.restoredPod(), 0, ""))

		other := m.binding(0).with("version_id", unknownID).signed()
		mismatch := want[0].Binding
		mismatch.VersionId, mismatch.RequestDigest = unknownID, fmt.Sprint(other["request_digest"])
		if _, err := c.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, mismatch); !errors.Is(err, client.ErrReceiptMismatch) {
			t.Errorf("another binding: err %v, want ErrReceiptMismatch", err)
		}
		missing := want[0].Binding
		missing.OperationId, missing.RequestDigest = unknownID, fmt.Sprint(m.binding(0).with("operation_id", unknownID).signed()["request_digest"])
		_, err := c.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, missing)
		checkClientRefusal(t, "no receipt", err, client.CodeReceiptNotFound)
	})
	for name, tt := range map[string]struct {
		credential, repo, repoID string
		status                   int
	}{
		"wrong secret":     {mergeClient + ":" + secret(3), "app", m.repoID, http.StatusUnauthorized},
		"another client":   {elsewhereCredential, "app", m.repoID, http.StatusForbidden},
		"never enabled":    {mergeCredential, "other", m.other, http.StatusConflict},
		"other repository": {mergeCredential, "app", m.other, http.StatusConflict},
	} {
		_, err := c.ListMergeReceipts(t.Context(), "acme", tt.repo, tt.credential, client.ReceiptQuery{RepositoryID: tt.repoID})
		if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != tt.status || e.Code != "" {
			t.Errorf("%s: err %v, want status %d", name, err, tt.status)
		}
	}
}

// bindingOf returns the binding that the body f holds.
func bindingOf(t *testing.T, f fields) (b storageapiv1.MergeBinding) {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

// The client cancels a merge that storage never got, and one that already committed
// gives its own receipt. A lost reply or a refusal gives none, and the same request
// or a get finds what storage recorded.
func TestClientCancelMerge(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	c := clientOf(t, e, 0, "")
	bound := func(f fields) storageapiv1.MergeBinding { return bindingOf(t, f) }
	cancel := func(name string, c *client.Client, body fields, want storageapiv1.MergeReceipt) {
		t.Helper()
		got, err := c.CancelMerge(t.Context(), "acme", "app", mergeCredential, bound(body))
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, want)
		}
	}

	// The proxy drops the receipt of a cancellation that committed.
	lost := m.binding(0)
	_, err := clientOf(t, e, http.StatusBadGateway, "").CancelMerge(t.Context(), "acme", "app", mergeCredential, bound(lost))
	if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != http.StatusBadGateway || e.Code != "" {
		t.Errorf("lost reply: err %v, want the 502", err)
	}
	m.unchanged("canceled", func() {
		receipt, err := c.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, bound(lost))
		if err != nil || string(receipt.Outcome) != outcomeCanceled {
			t.Fatalf("get: %+v, %v, want a cancellation", receipt, err)
		}
		cancel("again", c, lost, *receipt)
		m.settled("late merge", doMerge.send(e, lost), lost, outcomeCanceled, *receipt)

		reused := bound(lost.with("version_id", unknownID).signed())
		_, err = c.CancelMerge(t.Context(), "acme", "app", mergeCredential, reused)
		checkClientRefusal(t, "another binding", err, client.CodeOperationReused)
	})

	merged := m.binding(1)
	committed := m.settled("merge", doMerge.send(e, merged), merged, "committed")
	fresh := m.binding(2)
	m.unchanged("committed", func() {
		cancel("after the merge", c, merged, committed)

		// Storage refuses every cancellation after a restore, also one with a receipt,
		// which a get still finds.
		restored := clientOf(t, m.restoredPod(), 0, "")
		for name, body := range map[string]fields{"receipt": merged, "no receipt": fresh} {
			_, err := restored.CancelMerge(t.Context(), "acme", "app", mergeCredential, bound(body))
			checkClientRefusal(t, "restored, "+name, err, client.CodeMergeRefused)
		}
		got, err := restored.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, bound(merged))
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", committed) {
			t.Errorf("get after the refusal: got %+v, %v, want %+v", got, err, committed)
		}
	})
	m.fill()
	m.unchanged("full", func() {
		_, err := c.CancelMerge(t.Context(), "acme", "app", mergeCredential, bound(fresh))
		checkClientRefusal(t, "full manifest", err, client.CodeManifestTooLarge)
		cancel("receipt at the cap", c, merged, committed)
	})
}

// The client merges as carol. After a lost reply it gets the receipt by the binding or
// by sending the same merge again, and a refusal leaves the repository as it was.
func TestClientSubmitMerge(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	c := clientOf(t, e, 0, "")
	bound := func(f fields) storageapiv1.MergeBinding { return bindingOf(t, f) }
	submit := func(c *client.Client, credential string, body fields) (*storageapiv1.MergeReceipt, error) {
		return c.SubmitMerge(t.Context(), "acme", "app", credential, bound(body))
	}
	receipt := func(name string, body fields, want storageapiv1.MergeReceipt) {
		t.Helper()
		got, err := submit(c, mergeCredential, body)
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, want)
		}
	}

	canceled := m.binding(0)
	cancellation := m.settled("cancel", doCancel.send(e, canceled), canceled, outcomeCanceled)
	merged := m.binding(1)
	m.unchanged("refused", func() {
		receipt("after the cancellation", canceled, cancellation)
		_, err := submit(c, mergeCredential, canceled.with("version_id", unknownID).signed())
		checkClientRefusal(t, "another binding", err, client.CodeOperationReused)
		_, err = submit(c, mergeCredential, merged.with("source_oid", m.second.SourceOid).signed())
		checkClientRefusal(t, "another commit", err, client.CodeMergeRefused)
		_, err = submit(clientOf(t, m.restoredPod(), 0, ""), mergeCredential, merged)
		checkClientRefusal(t, "restored", err, client.CodeMergeRefused)

		// These answers come before the commit, but a proxy could send the same.
		for name, tt := range map[string]struct {
			credential, code string
			body             fields
			status           int
		}{
			"wrong secret":   {mergeClient + ":" + secret(3), client.CodeInvalidForgeClient, merged, http.StatusForbidden},
			"another person": {mergeCredential, "", merged.with("actor_account_id", aliceID).with("actor_subject", alice).signed(), http.StatusUnprocessableEntity},
			"wrong digest":   {mergeCredential, "", merged.with("request_digest", strings.Repeat("0", 96)), http.StatusUnprocessableEntity},
		} {
			_, err := submit(c, tt.credential, tt.body)
			if e, ok := errors.AsType[*client.Error](err); !errors.Is(err, client.ErrOutcomeUnknown) || !ok || e.StatusCode != tt.status || e.Code != tt.code {
				t.Errorf("%s: err %v, want an unknown outcome with status %d and code %q", name, err, tt.status, tt.code)
			}
		}
	})

	// The proxy replaces the receipt of a merge that committed.
	const codeless = `{"message":"conflict","request_id":"01JF0000000000000000000001"}`
	_, err := submit(clientOf(t, e, http.StatusConflict, codeless), mergeCredential, merged)
	if e, ok := errors.AsType[*client.Error](err); !errors.Is(err, client.ErrOutcomeUnknown) || !ok || e.StatusCode != http.StatusConflict || e.Code != "" {
		t.Errorf("lost reply: err %v, want an unknown outcome with the 409", err)
	}
	if got := m.release(); got != m.source {
		t.Errorf("the target is at %s, want %s", got, m.source)
	}
	if entry := lastEntry(t, m.s, m.repoID); entry.GetPush().GetMerge().GetOperationId() != operation(1) || entry.GetActor() != carol {
		t.Errorf("entry %v, want a merge by carol", entry)
	}
	m.unchanged("committed", func() {
		found, err := c.GetMergeReceipt(t.Context(), "acme", "app", mergeCredential, bound(merged))
		if err != nil || found.Outcome != storageapiv1.Committed {
			t.Fatalf("get: %+v, %v, want a committed merge", found, err)
		}
		receipt("again", merged, *found)
	})
}

// A full manifest refuses a merge, and the target doesn't move.
func TestClientSubmitMergeFull(t *testing.T) {
	m := newMergeEnv(t)
	c := clientOf(t, m.merging(nil), 0, "")
	m.fill()
	m.unchanged("full", func() {
		_, err := c.SubmitMerge(t.Context(), "acme", "app", mergeCredential, bindingOf(t, m.binding(0)))
		checkClientRefusal(t, "full manifest", err, client.CodeManifestTooLarge)
	})
}

// The client gets a ticket with the values of the reservation, and the same one again
// after a lost reply, without carol's token. A refusal gives none.
func TestClientIssueMergeTicket(t *testing.T) {
	m := newMergeEnv(t)
	e, k := m.ticketing(nil)
	binding, deadline := bindingOf(t, m.binding(1)), ticketNow.Add(15*time.Minute+time.Microsecond)
	issue := func(c *client.Client, credential string, deadline time.Time) (string, error) {
		return c.IssueMergeTicket(t.Context(), "acme", "app", credential, storageapiv1.MergeTicketRequest{Binding: binding, Deadline: deadline})
	}
	refused := func(name string, c *client.Client, credential string, deadline time.Time, status int, code string) {
		t.Helper()
		got, err := issue(c, credential, deadline)
		if e, ok := errors.AsType[*client.Error](err); !ok || got != "" || e.StatusCode != status || e.Code != code {
			t.Errorf("%s: got %q, %v, want status %d with code %q", name, got, err, status, code)
		}
	}
	c := clientOf(t, e, 0, "")
	m.unchanged("tickets", func() {
		refused("lost reply", clientOf(t, e, http.StatusBadGateway, ""), mergeCredential, deadline, http.StatusBadGateway, "")
		ticket, err := issue(c, mergeCredential, deadline)
		if err != nil {
			t.Fatal(err)
		}
		got, err := token.OpenMergeTicket(token.Keys{k.ID: k}, ticket, ticketNow)
		if err != nil || got.GetRepoId() != m.repoID || got.GetOperationId() != binding.OperationId || got.GetForgeClientId() != mergeClient ||
			hex.EncodeToString(got.GetRequestDigest()) != binding.RequestDigest || !got.GetDeadline().AsTime().Equal(deadline) {
			t.Errorf("ticket %v, %v, want one for %+v until %v", got, err, binding, deadline)
		}

		refused("wrong secret", c, mergeClient+":"+secret(3), deadline, http.StatusUnauthorized, "")
		refused("late", c, mergeCredential, ticketNow, http.StatusUnprocessableEntity, "")
		refused("browser merges off", clientOf(t, m.merging(nil), 0, ""), mergeCredential, deadline, http.StatusNotImplemented, "")
		restored, _ := m.ticketing(func(c *storageapi.Config) {
			c.WAL = c.WAL.WithReviewMarkers(map[string]string{m.repoID: restoredMarker})
		})
		refused("restored", clientOf(t, restored, 0, ""), mergeCredential, deadline, http.StatusConflict, client.CodeMergeRefused)
	})
}

// A proxy loses the answer after storage commits. A second pod can learn the
// comparison with the same request, without another write or a person's token.
func TestClientRegisterAutomaticVersion(t *testing.T) {
	m := newMergeEnv(t)
	req := storageapiv1.RegisterAutomaticVersionRequest{
		RepositoryId: m.repoID, Marker: reviewMarker, VersionId: thirdVersionID,
		PreviousVersionId: firstVersionID, SourceSeq: m.enabledSeq + 3,
	}
	send := func(c *client.Client) (*storageapiv1.AutomaticVersion, error) {
		return c.RegisterAutomaticVersion(t.Context(), "acme", "app", mergeCredential, pullRequestID, req)
	}
	if got, err := send(clientOf(t, m.moving(nil), http.StatusBadGateway, "")); got != nil || !errors.Is(err, client.ErrOutcomeUnknown) {
		t.Fatalf("lost reply: got %+v, %v, want unknown outcome", got, err)
	}
	c := clientOf(t, m.moving(nil), 0, "")
	m.unchanged("automatic version replay", func() {
		want := storageapiv1.AutomaticVersion{
			RepositoryId: req.RepositoryId, Marker: req.Marker, PullRequestId: pullRequestID, VersionId: req.VersionId,
			PreviousVersionId: req.PreviousVersionId, SourceSeq: req.SourceSeq,
			SourceOid: m.second.SourceOid, TargetOid: m.second.TargetOid, MergeBase: m.second.MergeBase,
		}
		if got, err := send(c); err != nil || got == nil || *got != want {
			t.Fatalf("replay: got %+v, %v, want %+v", got, err, want)
		}
		req.VersionId = unknownID
		got, err := send(c)
		if e, ok := errors.AsType[*client.Error](err); got != nil || !ok || e.StatusCode != http.StatusConflict || e.Code != "superseded" || errors.Is(err, client.ErrOutcomeUnknown) {
			t.Errorf("another ID for this move: got %+v, %v, want a final superseded refusal", got, err)
		}
	})
}

// The client asks about moved versions without its token, which the route refuses, and
// takes the route's own answer.
func TestClientGetMovedVersions(t *testing.T) {
	m := newMergeEnv(t)
	e := m.moving(nil)
	c := clientOf(t, e, 0, "")
	req := storageapiv1.MovedVersionsRequest{RepositoryId: m.repoID, Marker: reviewMarker, Versions: []storageapiv1.RegisteredVersion{
		{PullRequestId: pullRequestID, VersionId: secondVersionID}, {PullRequestId: pullRequestID, VersionId: firstVersionID},
	}}
	pushed := m.enabledSeq + 3
	want := storageapiv1.MovedVersions{RepositoryId: m.repoID, Marker: reviewMarker, Versions: []storageapiv1.MovedVersion{
		{PullRequestId: pullRequestID, VersionId: secondVersionID, SourceSeq: pushed, TargetSeq: m.enabledSeq},
		{PullRequestId: pullRequestID, VersionId: firstVersionID, SourceMoved: true, SourceSeq: pushed, TargetSeq: m.enabledSeq},
	}}
	refused := func(name string, c *client.Client, credential string, req storageapiv1.MovedVersionsRequest, status int, code string) {
		t.Helper()
		got, err := c.GetMovedVersions(t.Context(), "acme", "app", credential, req)
		if e, ok := errors.AsType[*client.Error](err); !ok || got != nil || e.StatusCode != status || e.Code != code {
			t.Errorf("%s: got %+v, %v, want status %d with code %q", name, got, err, status, code)
		}
	}
	m.unchanged("moved versions", func() {
		refused("lost reply", clientOf(t, e, http.StatusBadGateway, ""), mergeCredential, req, http.StatusBadGateway, "")
		got, err := c.GetMovedVersions(t.Context(), "acme", "app", mergeCredential, req)
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
			t.Errorf("got %+v, %v, want %+v", got, err, want)
		}

		refused("wrong secret", c, mergeClient+":"+secret(3), req, http.StatusUnauthorized, "")
		refused("no permission", clientOf(t, m.merging(nil), 0, ""), mergeCredential, req, http.StatusForbidden, "")
		unknown := req
		unknown.Versions = []storageapiv1.RegisteredVersion{req.Versions[0], {PullRequestId: pullRequestID, VersionId: unknownID}}
		refused("unregistered version", c, mergeCredential, unknown, http.StatusNotFound, client.CodeNotRegistered)
		restored := m.moving(func(c *storageapi.Config) {
			c.WAL = c.WAL.WithReviewMarkers(map[string]string{m.repoID: restoredMarker})
		})
		refused("restored", clientOf(t, restored, 0, ""), mergeCredential, req, http.StatusConflict, "")
	})
}

// The client takes storage's own refusals as proof that nothing was registered.
func TestClientRegistrationRefused(t *testing.T) {
	r := newRegistrationEnv(t)
	c := clientOf(t, r.registering(nil), 0, "")
	r.unchanged("refused", func() {
		for _, w := range r.writes() {
			stale := w.want
			stale.SourceOid = stale.MergeBase
			register := (*client.Client).RegisterVersion
			if w.name == "first" {
				register = (*client.Client).RegisterPullRequest
			}
			checkClientRefusal(t, w.name, register(c, t.Context(), "acme", "app", forgeCredential, stale), client.CodeRegistrationRefused)
		}
		unknown := r.writes()[1].want
		unknown.PullRequestId = latePull
		checkClientRefusal(t, "unknown pull request", c.RegisterVersion(t.Context(), "acme", "app", forgeCredential, unknown), client.CodeNotRegistered)
	})
}

// pkg/client can't import storage's checks and has its own. If it sent a value that
// storage refuses with 422, the registration would stay pending for good.
func TestClientRegistrationForms(t *testing.T) {
	type registration = storageapiv1.Registration
	changes := map[string]func(*registration){"unchanged": func(*registration) {}}
	for _, name := range []string{
		"main", "a/b", "@", "x@", "a/HEAD", "HEAD", "-x", "\xe9", "\u0085", "a.b", "a.lockx", "refs/heads/a", strings.Repeat("a", 989),
		"", ".", ".a", "a/.b", "a..b", "a.", "a./b", "a.lock", ".lock", "a.lock/b", "a/b.lock", "a/", "/a", "a//b", "@{", "a@{b", "a b", "a~", "a^", "a:",
		"a?", "a*", "a[", "a]", "a\\b", "a\x00", "a\x1f", "a\x7f", "a\n", "a.lock\n", strings.Repeat("a", 990),
	} {
		changes["branch "+name] = func(r *registration) { r.SourceRefRaw = []byte("refs/heads/" + name) }
	}
	for _, ref := range []string{"", "main", "refs/tags/v1", "refs/heads", "refs/headsx/a"} {
		changes["ref "+ref] = func(r *registration) { r.TargetRefRaw = []byte(ref) }
	}
	key := strings.TrimSuffix(carol, "carol")
	for _, subject := range []string{
		key + "a", key + "a\nb", key + "\n", key + "é", key + strings.Repeat("a", 255), key + strings.Repeat("a", 256), key + strings.Repeat("é", 128),
		key, key + "\xe9", "carol", "", "x" + carol, strings.ToUpper(carol), "serviceaccount:ci", "forge:x",
	} {
		changes["subject "+subject] = func(r *registration) { r.OpenerSubject, r.AuthorSubject = subject, subject }
	}
	for _, oid := range []string{strings.Repeat("0", 39) + "1", strings.Repeat("0", 40), strings.Repeat("A", 40), strings.Repeat("a", 39), strings.Repeat("a", 64), strings.Repeat("a", 40) + "\n", ""} {
		changes["source "+oid] = func(r *registration) { r.SourceOid = oid }
		changes["target "+oid] = func(r *registration) { r.TargetOid = oid }
		changes["merge base "+oid] = func(r *registration) { r.MergeBase = oid }
	}
	for _, id := range []string{"7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "8ZZZZZZZZZZZZZZZZZZZZZZZZZ", strings.ToLower(latePull), latePull + "\n", "unattributed", ""} {
		changes["pull request "+id] = func(r *registration) { r.PullRequestId = id }
		changes["version "+id] = func(r *registration) { r.VersionId, r.FirstVersionId = id, id }
		changes["account "+id] = func(r *registration) { r.OpenerAccountId, r.AuthorAccountId = id, id }
	}

	for name, change := range changes {
		r := registration{
			RepositoryId: latePull, Marker: reviewMarker, PullRequestId: latePull, VersionId: firstVersionID, FirstVersionId: firstVersionID,
			OpenerAccountId: carolID, OpenerSubject: carol, AuthorAccountId: carolID, AuthorSubject: carol,
			SourceRefRaw: []byte("refs/heads/feature"), TargetRefRaw: []byte("refs/heads/target"),
			SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
		}
		change(&r)
		_, pullErr := reviewindex.PullRequestRecord(r.PullRequestId, &margitv1.ReviewPullRequest{
			OpenerAccountId: r.OpenerAccountId, OpenerSubject: r.OpenerSubject, SourceRef: r.SourceRefRaw, TargetRef: r.TargetRefRaw, FirstVersionId: r.FirstVersionId,
		})
		_, versionErr := reviewindex.VersionRecord(r.PullRequestId, r.VersionId, 1, &margitv1.ReviewVersion{
			AuthorAccountId: r.AuthorAccountId, AuthorSubject: r.AuthorSubject, SourceOid: r.SourceOid, TargetOid: r.TargetOid, MergeBase: r.MergeBase,
		})

		sent := false
		c := client.New("https://git.example", func(context.Context) (string, error) { return carolToken, nil }, &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("sent")
		})})
		err := c.RegisterPullRequest(t.Context(), "acme", "app", forgeCredential, r)
		if accepted := pullErr == nil && versionErr == nil; sent != accepted || errors.Is(err, client.ErrRegistrationRequest) == accepted {
			t.Errorf("%q: sent %t with err %v, but storage's errors are %v and %v", name, sent, err, pullErr, versionErr)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func checkClientRefusal(t *testing.T, name string, err error, code string) {
	t.Helper()
	if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != code || errors.Is(err, client.ErrOutcomeUnknown) {
		t.Errorf("%s: err %v, want a refusal with the code %s", name, err, code)
	}
}

// The client sends a registration, a lookup or a merge exactly for the names that storage
// accepts, because a refused name would leave the outcome unknown.
func TestClientRegistrationNames(t *testing.T) {
	first := storageapiv1.Registration{
		RepositoryId: latePull, Marker: reviewMarker, PullRequestId: latePull, VersionId: firstVersionID, FirstVersionId: firstVersionID,
		OpenerAccountId: carolID, OpenerSubject: carol, AuthorAccountId: carolID, AuthorSubject: carol,
		SourceRefRaw: []byte("refs/heads/feature"), TargetRefRaw: []byte("refs/heads/target"),
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
	later := first
	later.VersionId = latePull
	clientID, secret, _ := strings.Cut(forgeCredential, ":")
	merge := storageapiv1.MergeBinding{
		OperationId: latePull, RequestDigest: strings.Repeat("0", 96), Marker: reviewMarker, ForgeClientId: clientID,
		RepositoryId: latePull, PullRequestId: latePull, VersionId: firstVersionID, SourceRefRaw: first.SourceRefRaw, TargetRefRaw: first.TargetRefRaw,
		SourceOid: first.SourceOid, TargetOid: first.TargetOid, MergeBase: first.TargetOid, ActorAccountId: carolID, ActorSubject: carol,
	}

	sent := false
	hc := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		sent = true
		return nil, errors.New("sent")
	})}
	c := client.New("https://git.example", func(context.Context) (string, error) { return carolToken, nil }, hc)
	s := client.NewSessions("https://git.example", secret, hc)
	calls := map[string]func(org, repo string) error{
		"get": func(org, repo string) error { return c.GetRegistration(t.Context(), org, repo, forgeCredential, first) },
		"open": func(org, repo string) error {
			return c.RegisterPullRequest(t.Context(), org, repo, forgeCredential, first)
		},
		"version": func(org, repo string) error { return c.RegisterVersion(t.Context(), org, repo, forgeCredential, later) },
		"merge": func(org, repo string) error {
			_, err := c.SubmitMerge(t.Context(), org, repo, forgeCredential, merge)
			return err
		},
		"session open": func(org, repo string) error {
			return s.RegisterPullRequest(t.Context(), client.SessionRegistration{ID: latePull, Digest: secret, Org: org, Repo: repo, Credential: forgeCredential}, first)
		},
		"session version": func(org, repo string) error {
			return s.RegisterVersion(t.Context(), client.SessionRegistration{ID: latePull, Digest: secret, Org: org, Repo: repo, Credential: forgeCredential}, later)
		},
	}
	for _, name := range []string{
		"a", "0", "a-b", "a--b", "apis", "api", "API", "Acme", "a-", "-a", "a.b", "a_b", "a.", "a_", ".a", "_a", "", ".", "..", "a/b", "a b", "a\n", "é",
		"a.git", ".git", "git", "a.gitx", "a.git.git", "a.GIT",
		strings.Repeat("a", 39), strings.Repeat("a", 40), strings.Repeat("a", 100), strings.Repeat("a", 101), strings.Repeat("a", 97) + ".git",
	} {
		for _, pair := range [][2]string{{name, "app"}, {"acme", name}} {
			accepted := names.CheckOrg(pair[0]) == nil && names.CheckRepo(pair[1]) == nil
			for method, call := range calls {
				sent = false
				err := call(pair[0], pair[1])
				if sent != accepted || errors.Is(err, client.ErrName) == accepted {
					t.Errorf("%s of %q: sent %t with err %v, but storage accepts the names: %t", method, pair, sent, err, accepted)
				}
				if !accepted && errors.Is(err, client.ErrOutcomeUnknown) {
					t.Errorf("%s of %q: unknown outcome though nothing was sent", method, pair)
				}
			}
		}
	}
}

// A proxy replaces the reply after storage records the approval. Repeating the
// request must recover the original receipt without recording another approval.
func TestClientApproveVersion(t *testing.T) {
	d := newDecisionEnv(t)
	e := d.registering(nil)
	a := client.Approval{
		PullRequestID: decidedPull, VersionID: decidedVersion, ReviewerAccountID: carolID,
		Request: storageapiv1.ApproveRequest{
			RepositoryId: d.repoID, Marker: reviewMarker, OperationId: operation(1), LatestWithdrawalSeq: new(uint64),
			SourceRefRaw: []byte("refs/heads/proposal"), TargetRefRaw: []byte("refs/heads/release"),
			SourceOid: d.source, TargetOid: d.target, MergeBase: d.mergeBase,
		},
	}
	proxied := clientOf(t, e, http.StatusBadGateway, "")
	if got, err := proxied.ApproveVersion(t.Context(), "acme", "app", a); got != nil || !errors.Is(err, client.ErrOutcomeUnknown) {
		t.Fatalf("replaced answer: got %+v, %v, want an unknown outcome", got, err)
	}
	want := storageapiv1.ReviewReceipt{
		RepositoryId: d.repoID, Marker: reviewMarker, OperationId: operation(1),
		PullRequestId: decidedPull, VersionId: decidedVersion, ReviewerAccountId: carolID,
		Seq: read(t, d.env, d.repoID).Manifest.GetSeq(),
	}
	d.unchanged("again", func() {
		got, err := clientOf(t, e, 0, "").ApproveVersion(t.Context(), "acme", "app", a)
		if err != nil || got == nil || *got != want {
			t.Errorf("again: got %+v, %v, want %+v", got, err, want)
		}
	})
}

// A reporter whose reply a proxy replaced sends the same report again and gets its result.
// A newer run then keeps its late success out, and a list ends with the next commit.
func TestClientChecks(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(func(c *storageapi.Config) {
		c.Authn = accountTokens{tokens{carolToken: reporters.tokens["ci"]}, nil}
	})
	const codeless = `{"message":"replaced","request_id":"01JF0000000000000000000001"}`
	proxied, direct := clientOf(t, e, http.StatusBadGateway, codeless), clientOf(t, e, 0, "")
	q := client.CheckQuery{RepositoryID: r.repoID, Commit: r.second.SourceOid}
	page, err := direct.ListChecks(t.Context(), "acme", "app", q)
	if err != nil || page.Marker != reviewMarker || len(page.Results) != 0 || page.Next != "" {
		t.Fatalf("before: got %+v, %v, want the marker and no results", page, err)
	}

	report := func(op int, after uint64, state storageapiv1.CheckState) storageapiv1.CheckReport {
		link := "https://ci.example/run?id=1&x=<y>"
		return storageapiv1.CheckReport{
			RepositoryId: r.repoID, Marker: page.Marker, Commit: q.Commit, Context: "ci/b\u00fcild", State: state, Id: operation(op), After: &after, TargetUrl: &link,
		}
	}
	pending := report(1, 0, storageapiv1.CheckStatePending)
	if _, err := proxied.ReportCheck(t.Context(), "acme", "app", pending); !errors.Is(err, client.ErrOutcomeUnknown) {
		t.Errorf("replaced answer: err %v, want an unknown outcome", err)
	}
	var first *storageapiv1.CheckResult
	r.unchanged("again", func() {
		if first, err = direct.ReportCheck(t.Context(), "acme", "app", pending); err != nil {
			t.Fatalf("again: %v", err)
		}
	})

	// After a 409 without a code the caller has to stop, which it sees from the status.
	r.unchanged("replaced by a 409", func() {
		_, err := clientOf(t, e, http.StatusConflict, codeless).ReportCheck(t.Context(), "acme", "app", pending)
		if e, ok := errors.AsType[*client.Error](err); !errors.Is(err, client.ErrOutcomeUnknown) || !ok || e.StatusCode != http.StatusConflict || e.Code != "" {
			t.Errorf("replaced by a 409: err %v, want an unknown outcome with the 409", err)
		}
	})
	if first.Reporter != ciSubject {
		t.Errorf("reporter %q, want %q", first.Reporter, ciSubject)
	}
	newer, err := direct.ReportCheck(t.Context(), "acme", "app", report(2, first.Seq, storageapiv1.CheckStatePending))
	if err != nil {
		t.Fatal(err)
	}
	r.unchanged("late success", func() {
		_, err := direct.ReportCheck(t.Context(), "acme", "app", report(3, first.Seq, storageapiv1.CheckStateSuccess))
		checkClientRefusal(t, "late success", err, client.CodeCheckConflict)
		other := report(4, newer.Seq, storageapiv1.CheckStateSuccess)
		other.RepositoryId = latePull
		_, err = direct.ReportCheck(t.Context(), "acme", "app", other)
		checkClientRefusal(t, "another repository", err, client.CodeCheckRefused)
	})

	for i := range 100 {
		r.record(fmt.Sprintf("opt/%03d", i), nil)
	}
	seen := map[string]bool{}
	for _, n := range []int{100, 1} {
		page, err := direct.ListChecks(t.Context(), "acme", "app", q)
		if err != nil || len(page.Results) != n || (page.Next != "") != (n == 100) {
			t.Fatalf("page %+v, %v, want %d results", page, err, n)
		}
		for _, c := range page.Results {
			seen[c.Context] = true
			if c.Context == newer.Context && c != *newer {
				t.Errorf("listed %+v, want %+v", c, *newer)
			}
		}
		if page.Next != "" {
			q.Cursor = page.Next
		}
	}
	if len(seen) != 101 || !seen[newer.Context] {
		t.Errorf("%d checks, want 101", len(seen))
	}
	r.commit()
	if _, err := direct.ListChecks(t.Context(), "acme", "app", q); err == nil {
		t.Error("a cursor from before a commit still works")
	} else {
		checkClientRefusal(t, "changed list", err, client.CodeListChanged)
	}
}

// The client sends exactly the reports whose values storage accepts, because the 422 for
// any other one would leave the outcome unknown.
func TestClientCheckForms(t *testing.T) {
	changes := map[string]func(*wal.CheckReport){"unchanged": func(*wal.CheckReport) {}}
	for _, s := range []string{"", "a", "a b", "\x00", "a\n", "\x7f", "\u0085", "\xe9", "\u00e9", "\u2028", strings.Repeat("a", 255), strings.Repeat("a", 256), strings.Repeat("\u00e9", 128)} {
		changes[fmt.Sprintf("context %q", s)] = func(r *wal.CheckReport) { r.Context = s }

		// Protobuf refuses invalid UTF-8 only when it encodes the entry.
		if utf8.ValidString(s) {
			changes[fmt.Sprintf("description %q", s)] = func(r *wal.CheckReport) { r.Description = s }
		}
	}
	for _, s := range []string{
		"", "http://ci", "https://ci.example/run?id=1#log", "HTTPS://ci.example", "https://ci.example:8443/", "https://[::1]/", "https://ci.example/\u00e9",
		"ci.example", "/run", "//ci.example", "https://", "https:///run", "https://:443/", "javascript:alert(1)", "ftp://ci.example", "https://ci.example/%zz", "https://ci.example/#\n",
		"https://ci@ci.example", "https://@ci.example", "https://ci:pw@ci.example",
		"https://ci.example/?tokens=1", "https://ci.example/?token", "https://ci.example/?a=token", "https://ci.example/token=1", "https://ci.example/?%zz=1",
		"https://ci.example/" + strings.Repeat("a", 1005), "https://ci.example/" + strings.Repeat("a", 1006),
	} {
		changes[fmt.Sprintf("link %q", s)] = func(r *wal.CheckReport) { r.TargetURL = s }
	}
	for _, name := range []string{
		"access_token", "refresh_token", "id_token", "private_token", "job_token", "token", "client_secret", "password", "api_key", "apikey",
		"x-amz-signature", "X-Goog-Signature", "to%6ben", "secret", "sig",
	} {
		for _, before := range []string{"?", "#", "?a=1&", "?a=1;", "#/run?"} {
			link := "https://ci.example/" + before + name + "="
			changes["link "+link] = func(r *wal.CheckReport) { r.TargetURL = link }
		}
	}
	for _, oid := range []string{strings.Repeat("0", 39) + "1", strings.Repeat("0", 40), strings.Repeat("A", 40), strings.Repeat("a", 39), strings.Repeat("a", 64), strings.Repeat("a", 40) + "\n", "", "main"} {
		changes["commit "+oid] = func(r *wal.CheckReport) { r.Commit = oid }
	}
	for _, id := range []string{"7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "8ZZZZZZZZZZZZZZZZZZZZZZZZZ", strings.ToLower(latePull), latePull + "\n", ""} {
		changes["ID "+id] = func(r *wal.CheckReport) { r.ID = id }
	}

	sent := false
	c := client.New("https://git.example", func(context.Context) (string, error) { return carolToken, nil }, &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		sent = true
		return nil, errors.New("sent")
	})})
	actor := wal.Actor{Subject: ciSubject, TokenID: reporters.tokens["ci"].TokenID}
	accepted := 0
	for name, change := range changes {
		r := wal.CheckReport{Commit: strings.Repeat("a", 40), Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_SUCCESS, ID: latePull}
		change(&r)
		storageErr := r.Validate(actor)
		if storageErr == nil {
			accepted++
		}
		sent = false
		_, err := c.ReportCheck(t.Context(), "acme", "app", storageapiv1.CheckReport{
			RepositoryId: latePull, Marker: reviewMarker, Commit: r.Commit, Context: r.Context, State: storageapiv1.CheckStateSuccess,
			Id: r.ID, After: new(uint64), Description: &r.Description, TargetUrl: &r.TargetURL,
		})
		if sent != (storageErr == nil) || errors.Is(err, client.ErrCheckRequest) == sent {
			t.Errorf("%s: sent %t with err %v, but storage's error is %v", name, sent, err, storageErr)
		}
	}
	if accepted == 0 || accepted == len(changes) {
		t.Errorf("storage accepts %d of %d reports, want some of both", accepted, len(changes))
	}
}
