//go:build e2e

package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// checkRequest returns a request by the service account ci, with a new access token, to
// the check routes of the pod at addr. It posts report, or lists the results of the
// seed's base if report is nil.
func (e *crashEnv) checkRequest(addr string, report *storageapiv1.CheckReport) *http.Request {
	e.Helper()
	method, path, b := http.MethodGet, "/"+e.seed.base+"?repository_id="+e.seed.repoID, []byte(nil)
	if report != nil {
		var err error
		method, path = http.MethodPost, ""
		if b, err = json.Marshal(report); err != nil {
			e.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(e.Context(), method, "http://"+addr+"/-/api/v1/repos/acme/widgets/review/checks"+path, bytes.NewReader(b))
	if err != nil {
		e.Fatal(err)
	}
	tok, _ := accountToken(e.T, "serviceaccount:ci", time.Now(), "acme/widgets:check", "acme/widgets:read")
	req.Header.Set("Authorization", "Bearer "+tok)
	if report != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// Two CI runs report one check through two pods, as in docs/adr/0098-required-status-checks.md.
// The first pod dies after the store applied the older run's pending, so the reply is lost,
// and the other pod answers the same report from the record. The older run's success is
// then on its way to the store when the newer run's pending commits, and is refused.
func TestReportCheckAcrossPods(t *testing.T) {
	isolate(t)
	seed := newCrashSeed(t).review(t)
	e := newCrashEnv(t, seed, "")
	e.startFilled()
	seq := e.manifest().Manifest.GetSeq()

	report := func(op int, after uint64, state storageapiv1.CheckState) (*storageapiv1.CheckReport, storageapiv1.CheckResult) {
		id := fmt.Sprintf("01JF00000000000000000000C%d", op)
		return &storageapiv1.CheckReport{
			RepositoryId: seed.repoID, Marker: crashMarker, Commit: seed.base, Context: "ci/build", State: state, Id: id, After: &after,
		}, storageapiv1.CheckResult{
			Context: "ci/build", Reporter: "serviceaccount:ci", State: state, Id: id, After: after,
		}
	}
	listed := func(want storageapiv1.CheckResult) {
		t.Helper()
		for _, addr := range []string{e.addr, e.second} {
			e.checkAnswer(e.checkRequest(addr, nil), storageapiv1.CheckResultList{Marker: crashMarker, Results: []storageapiv1.CheckResult{want}})
		}
	}

	older, olderResult := report(1, 0, storageapiv1.CheckStatePending)
	olderResult.Seq = seq + 1
	other := e.crashReview(reviewCrash{rule: manifestCAS, applied: true, landed: true}, e.checkRequest(e.addr, older), olderResult)
	e.clone(other, seed.base)
	replay := time.Now()
	e.checkAnswer(e.checkRequest(other, older), olderResult)
	e.checkNoWrites(replay)
	e.verify(seed.base)
	e.start()
	listed(olderResult)

	newer, newerResult := report(2, olderResult.Seq, storageapiv1.CheckStatePending)
	newerResult.Seq = seq + 2
	late, _ := report(3, olderResult.Seq, storageapiv1.CheckStateSuccess)
	type answer struct {
		status int
		body   []byte
		err    error
	}
	won, newerRequest := make(chan answer, 1), e.checkRequest(e.second, newer)
	cas := manifestCAS
	cas.Times, cas.Fault = 1, faultproxy.Delay(0)
	cas.Held = func() {
		status, b, err := roundTrip(newerRequest)
		won <- answer{status, b, err}
	}
	before := e.manifest().Manifest
	e.proxy.Add(cas)
	e.checkRefused(e.checkRequest(e.addr, late), http.StatusConflict, "check_conflict")
	select {
	case got := <-won:
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("the newer run's pending: %d %s, %v, want 200", got.status, got.body, got.err)
		}
		var result storageapiv1.CheckResult
		if err := json.Unmarshal(got.body, &result); err != nil || !reflect.DeepEqual(result, newerResult) {
			t.Fatalf("the newer run's pending = %+v, %v, want %+v", result, err, newerResult)
		}
	default:
		t.Fatal("the late success was refused before its CAS")
	}
	e.checkOneCommit(before)
	listed(newerResult)

	// Neither pod takes it once the newer pending is current.
	replay = time.Now()
	for _, addr := range []string{e.addr, e.second} {
		e.checkRefused(e.checkRequest(addr, late), http.StatusConflict, "check_conflict")
	}
	e.checkNoWrites(replay)

	done, doneResult := report(4, newerResult.Seq, storageapiv1.CheckStateSuccess)
	doneResult.Seq = seq + 3
	e.checkAnswer(e.checkRequest(e.addr, done), doneResult)
	listed(doneResult)
	e.verify(seed.base)
	e.resume(seed.base)
}
