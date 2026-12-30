package pulls_test

import (
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	reviewToken     = "mgt_Yg"
	renewedToken    = "mgt_Yw"
	otherLoginToken = "mgt_ZA"
)

type approvalPod struct {
	*api
	db   *sql.DB
	pr   pulls.PullRequest
	body string
}

func newApprovalPod(t *testing.T, db *sql.DB, pr pulls.PullRequest) *approvalPod {
	t.Helper()
	a := newAPI(t, db)
	a.forge = forgeCredential
	a.useKey(db, csrfKey)
	for _, tok := range []string{reviewToken, renewedToken, otherLoginToken} {
		a.callers[tok], a.writers[tok] = a.callers["mgt_bob"], true
	}
	a.callers[otherLoginToken] = map[string]any{"kind": "human", "subject": issuer + "other", "account_id": bob}
	a.registrations = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request to %s", r.URL.Path) })
	v := pr.Version
	raw := base64.StdEncoding.EncodeToString
	body := fmt.Sprintf(`{"version_id":%q,"repository_id":%q,"marker":%q,"source_ref_raw":%q,"target_ref_raw":%q,"source_oid":%q,"target_oid":%q,"merge_base":%q,"latest_withdrawal_seq":3}`,
		v.ID, repo, marker, raw([]byte(v.SourceRef)), raw([]byte(v.TargetRef)), v.SourceOID, v.TargetOID, v.MergeBaseOID)
	return &approvalPod{a, db, pr, body}
}

func (a *approvalPod) post(token, body string) *http.Request {
	r := a.request(token, pullsPath+"/"+a.pr.ID+"/approvals", body)
	r.Header.Del("Margit-Write-Intent")
	r.Header.Set("Idempotency-Key", "approve")
	return r
}

// A second connection must see the reserved ID before storage receives it.
func (a *approvalPod) answer(token string, respond func(http.ResponseWriter, map[string]any)) {
	a.registrations = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := reviewPath + "/" + a.pr.ID + "/versions/" + a.pr.Version.ID + "/approvals"
		if r.Method != http.MethodPost || r.URL.RequestURI() != path || r.Header.Get("Authorization") != "Bearer "+token ||
			r.Header.Get("Cookie") != "" || r.Header.Get("Margit-Forge-Client") != "" || r.Header.Get("Margit-Reviewer-Client") != "" {
			a.t.Errorf("wrong route or credentials on %s %s", r.Method, r.URL.Path)
		}
		var id string
		err := a.db.QueryRowContext(r.Context(), `
SELECT approval_operation_id FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = 'approve'`, repo, bob).Scan(&id)
		if err != nil || id == "" {
			a.t.Errorf("missing reservation: %v", err)
			return
		}
		var got, want map[string]any
		if err := json.Unmarshal([]byte(a.body), &want); err != nil {
			a.t.Error(err)
			return
		}
		delete(want, "version_id")
		want["operation_id"] = id
		if err := json.UnmarshalRead(r.Body, &got); err != nil || !maps.Equal(got, want) {
			a.t.Errorf("storage got %v, %v, want %v", got, err, want)
		}
		respond(w, map[string]any{
			"operation_id": id, "repository_id": repo, "marker": marker, "reviewer_account_id": bob,
			"pull_request_id": a.pr.ID, "version_id": a.pr.Version.ID, "seq": 9,
		})
	})
}

func TestHandlerApprove(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := newApprovalPod(t, db, pr)
	a.answer(reviewToken, func(w http.ResponseWriter, receipt map[string]any) { reply(w, http.StatusOK, receipt) })
	r := a.post(reviewToken, a.body)
	r.AddCookie(&http.Cookie{Name: "__Host-margit-forge-session", Value: "sentinel"})
	got := a.want(r, http.StatusOK)
	want := map[string]any{"repository_id": repo, "pull_request_id": pr.ID, "version_id": pr.Version.ID, "seq": float64(9)}
	if !maps.Equal(got, want) {
		t.Errorf("receipt %v, want %v", got, want)
	}
	wantKeys(t, db, 2)
}

func TestHandlerApprovalAccess(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := newApprovalPod(t, db, pr)
	cookie := a.post(reviewToken, a.body)
	cookie.Header.Del("Authorization")
	cookie.AddCookie(&http.Cookie{Name: "__Host-margit-forge-session", Value: "sentinel"})
	a.want(cookie, http.StatusUnauthorized)
	a.want(a.post("mgt_alice", a.body), http.StatusUnauthorized)
	a.callers[otherLoginToken] = a.callers["mgt_ci"]
	a.want(a.post(otherLoginToken, a.body), http.StatusForbidden)
	a.writers[renewedToken] = false
	a.want(a.post(renewedToken, a.body), http.StatusForbidden)
	keyless := a.post(reviewToken, a.body)
	keyless.Header.Del("Idempotency-Key")
	a.want(keyless, http.StatusBadRequest)
	a.want(a.post(reviewToken, strings.Replace(a.body, "{", `{"operation_id":"`+repo+`",`, 1)), http.StatusBadRequest)
	a.want(a.post(reviewToken, strings.Replace(a.body, `,"latest_withdrawal_seq":3`, "", 1)), http.StatusUnprocessableEntity)
	a.want(a.post(reviewToken, strings.Replace(a.body, pr.Version.ID, repo, 1)), http.StatusNotFound)
	for value, want := range map[string]string{repo: "repository ID mismatch", pr.Version.SourceOID: "approval does not match the recorded comparison"} {
		replacement := otherRepo
		if value != repo {
			replacement = strings.Repeat("a", 40)
		}
		if got := a.want(a.post(reviewToken, strings.Replace(a.body, value, replacement, 1)), http.StatusConflict); got["message"] != want {
			t.Errorf("got %v, want %s", got, want)
		}
	}
	wantKeys(t, db, 1)
}

// The first send commits and loses its reply. After withdrawal storage
// can only return the original receipt for the original operation.
func TestHandlerApprovalRetry(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := newApprovalPod(t, db, pr)
	recorded := make(chan map[string]any, 1)
	a.answer(reviewToken, func(_ http.ResponseWriter, receipt map[string]any) {
		select {
		case recorded <- receipt:
		default:
			t.Error("the forge repeated the send without a retry")
		}
		panic(http.ErrAbortHandler)
	})
	a.want(a.post(reviewToken, a.body), http.StatusServiceUnavailable)
	var receipt map[string]any
	select {
	case receipt = <-recorded:
	default:
		t.Fatal("storage received no approval")
	}
	mustClose(t, db, closing(mustRefresh(t, db, refreshing(pr))))

	b := newApprovalPod(t, db, pr)
	b.writers[renewedToken] = false
	b.want(b.post(renewedToken, b.body), http.StatusForbidden)
	b.writers[renewedToken] = true
	b.want(b.post(otherLoginToken, b.body), http.StatusConflict)
	b.want(b.post(renewedToken, strings.Replace(b.body, pr.Version.ID, repo, 1)), http.StatusConflict)
	b.answer(renewedToken, func(w http.ResponseWriter, retry map[string]any) {
		if !maps.Equal(receipt, retry) {
			t.Error("a retry after withdrawal sent another operation")
		}
		reply(w, http.StatusOK, receipt)
	})
	if got := b.want(b.post(renewedToken, b.body), http.StatusOK); got["seq"] != float64(9) {
		t.Errorf("retry: %v", got)
	}

	// After a restore storage refuses the old marker even with a receipt.
	b.registrations = refuse(http.StatusConflict, client.CodeDecisionRefused)
	b.want(b.post(renewedToken, b.body), http.StatusConflict)
	changed := b.post(renewedToken, strings.Replace(b.body, marker, "initial-"+otherRepo, 1))
	if got := b.want(changed, http.StatusConflict); got["message"] != reusedKey {
		t.Errorf("changed marker: %v, want a key conflict", got)
	}
}

func TestHandlerApprovalRefused(t *testing.T) {
	db, _ := newDatabase(t)
	a := newApprovalPod(t, db, mustOpenRegistered(t, db))
	for _, code := range []string{client.CodeDecisionRefused, client.CodeDecisionConflict, client.CodeManifestTooLarge, client.CodeOperationReused} {
		a.registrations = refuse(http.StatusConflict, code)
		got := a.want(a.post(reviewToken, a.body), http.StatusConflict)
		if got["message"] != code+": storage refused this send, the outcome of an earlier send is unknown" {
			t.Errorf("%s: %v", code, got)
		}
	}
	for _, answer := range []http.HandlerFunc{
		refuse(http.StatusUnauthorized, ""), refuse(http.StatusForbidden, ""), refuse(http.StatusTooManyRequests, ""),
		refuse(http.StatusConflict, "other"), refuse(http.StatusServiceUnavailable, client.CodeDecisionRefused),
		func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/next") {
				t.Error("followed a redirect")
				return
			}
			http.Redirect(w, r, reviewPath+"/next", http.StatusTemporaryRedirect)
		},
	} {
		a.registrations = answer
		got := a.want(a.post(reviewToken, a.body), http.StatusServiceUnavailable)
		if got["message"] != "the approval outcome is unknown, retry with the same request and key" {
			t.Errorf("unknown: %v", got)
		}
		var line map[string]string
		err := json.Unmarshal(a.log.Bytes(), &line)
		a.log.Reset()
		if err != nil || len(line) != 3 || line["time"] == "" || line["level"] != "WARN" || line["msg"] != "submit approval: outcome unknown" {
			t.Error("want one warning without request or storage details")
		}
	}
	a.answer(reviewToken, func(w http.ResponseWriter, receipt map[string]any) {
		receipt["reviewer_account_id"] = alice
		reply(w, http.StatusOK, receipt)
	})
	a.want(a.post(reviewToken, a.body), http.StatusServiceUnavailable)
	wantKeys(t, db, 2)
}

func TestHandlerApprovalRecheck(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := newApprovalPod(t, db, pr)
	a.answers["active"] = func(w http.ResponseWriter, _ *http.Request) {
		a.answers["repo"] = refuse(http.StatusForbidden, "")
		reply(w, http.StatusOK, map[string]any{"repository_id": repo, "account_ids": []string{}})
	}
	a.want(a.post(reviewToken, strings.Replace(a.body, pr.Version.SourceOID, strings.Repeat("a", 40), 1)), http.StatusForbidden)
	delete(a.answers, "repo")
	a.registrations = refuse(http.StatusConflict, client.CodeDecisionRefused)
	a.want(a.post(reviewToken, a.body), http.StatusForbidden)
	delete(a.answers, "repo")
	a.answer(reviewToken, func(w http.ResponseWriter, receipt map[string]any) { reply(w, http.StatusOK, receipt) })
	a.want(a.post(reviewToken, a.body), http.StatusForbidden)
	wantKeys(t, db, 2)
}

func TestHandlerApprovalRace(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a, b := newApprovalPod(t, db, pr), newApprovalPod(t, db, pr)
	b.registrations = refuse(http.StatusConflict, client.CodeManifestTooLarge)
	// The second pod sees a refusal before the first send commits.
	a.answer(reviewToken, func(w http.ResponseWriter, receipt map[string]any) {
		got := httptest.NewRecorder()
		b.handler.ServeHTTP(got, b.post(renewedToken, b.body))
		if got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "earlier send is unknown") {
			t.Errorf("concurrent retry: %d %s", got.Code, got.Body)
		}
		reply(w, http.StatusOK, receipt)
	})
	a.want(a.post(reviewToken, a.body), http.StatusOK)
	wantKeys(t, db, 2)
}
