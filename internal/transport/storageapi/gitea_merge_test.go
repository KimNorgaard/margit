package storageapi_test

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/status"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// The older run and the failing run have the same reporter, commit and
// context. Only the native API can order the two results.
func TestGiteaStatusDoesNotSatisfyMerge(t *testing.T) {
	m := newMergeEnv(t)
	merger := m.merging(func(c *storageapi.Config) { c.GiteaStatus = true })
	ci := m.checking(func(c *storageapi.Config) {
		c.GiteaStatus = true
		p := reporters.tokens["ci"]
		p.Scopes = []string{"acme/app:check", "acme/app:read", "acme/app:status"}
		c.Authn = tokens{"ci": p}
	})
	m.setChecks(merger, "", "ci")
	body := m.binding(1)
	failure := m.report(2, 0, "failure").with("commit", m.source)
	failed := sendJSON(ci, checksPath, "ci", failure)
	m.recorded("native failure", failed, failure)
	var want storageapiv1.CheckResult
	failed.decode(t, http.StatusOK, &want)
	blocked := func(name string) {
		t.Helper()
		var got storageapiv1.CheckResultList
		ci.do("GET", checksOf(m.source, "repository_id="+m.repoID), "ci", "").decode(t, http.StatusOK, &got)
		if len(got.Results) != 1 || got.Results[0] != want {
			t.Fatalf("%s: results %+v, want only %+v", name, got.Results, want)
		}
		m.refusedCheck(merger, name, body, "ci")
	}
	blocked("native failure")

	m.unchanged("display statuses", func() {
		path := statusPath(m.source)
		var earlier storageapiv1.GiteaCommitStatus
		sendJSON(ci, path, "ci", fields{"context": "ci/build", "state": "failure"}).decode(t, http.StatusCreated, &earlier)
		key := "compat/statuses/" + m.repoID + "/" + m.source
		o, err := m.s.Get(t.Context(), key, "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = o.Body.Close() }()
		saved, err := io.ReadAll(o.Body)
		if err != nil {
			t.Fatal(err)
		}

		var current objectstore.Version
		for i, name := range []string{"delayed success", "duplicate after lost reply"} {
			// Discard the first reply. Retrying creates a second success row.
			res := sendJSON(ci, path, "ci", fields{"context": "ci/build", "state": "success"})
			if i > 0 && res.status != http.StatusCreated {
				t.Fatalf("%s: status %d, want 201", name, res.status)
			}
			s, err := status.Read(t.Context(), m.s, m.repoID, m.source)
			if err != nil {
				t.Fatal(err)
			}
			rows := s.Statuses.GetRows()
			if len(rows) != i+2 || rows[0].GetReporterSubject() != ciSubject || rows[0].GetContext() != want.Context || rows[0].GetState() != "success" {
				t.Fatalf("%s: unexpected display rows %v", name, rows)
			}
			current = s.Version
			blocked(name)
		}

		// Restore only the display object. The native failure must still hold.
		if _, err := m.s.Put(t.Context(), key, bytes.NewReader(saved), int64(len(saved)), objectstore.IfMatch(current)); err != nil {
			t.Fatal(err)
		}
		var listed []storageapiv1.GiteaCommitStatus
		ci.do("GET", "/api/v1/repos/acme/app/commits/"+m.source+"/statuses", "ci", "").decode(t, http.StatusOK, &listed)
		if len(listed) != 1 || listed[0] != earlier {
			t.Fatalf("restored statuses %+v, want only %+v", listed, earlier)
		}
		blocked("restored display")
	})

	pass := m.report(3, want.Seq, "success").with("commit", m.source)
	m.recorded("native success", sendJSON(ci, checksPath, "ci", pass), pass)
	m.settled("merge", doMerge.send(merger, body), body, "committed")
}
