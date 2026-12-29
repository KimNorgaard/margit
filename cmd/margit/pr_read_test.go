package main

import (
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const (
	pullPath  = "/-/forge/v1/repos/acme/app/pulls"
	pullID    = "01JF0000000000000000000010"
	pullTitle = "Tilføj\nmerged\t\x1b[2J"
	pullRef   = "refs/heads/topic\u202e"
)

func pullItem(id string) map[string]any {
	return map[string]any{
		"id": id, "repository_id": statusRepo, "title": pullTitle, "state": "merging", "created_at": forgeExpires,
		"description_revision": 1.0, "independent_review_eligible": false,
		"version": map[string]any{
			"id": approveVersion, "created_at": forgeExpires, "source_ref": pullRef, "target_ref": approveTarget,
			"source_oid": statusOID, "target_oid": approveTip, "merge_base_oid": approveBase,
		},
	}
}

// Use both credentials on the same origin. Even then a read uses only the forge token.
func runPRRead(t *testing.T, f *fakeForge, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	vars := f.vars()
	vars["MARGIT_HOST"], vars["MARGIT_TOKEN"] = f.URL, "mgt_storage"
	e, out, errb := prEnv(t, f, nil, vars)
	e.getenv = func(k string) string {
		if k == "MARGIT_HOST" || k == "MARGIT_TOKEN" {
			t.Errorf("read %s", k)
		}
		return vars[k]
	}
	code = run(t.Context(), append([]string{"pr"}, args...), e)
	for _, r := range f.all() {
		if r.auth != "Bearer "+forgeToken || r.method != http.MethodGet {
			t.Errorf("unexpected request %+v", r)
		}
	}
	return code, out.String(), errb.String()
}

func checkPRJSON(t *testing.T, out string, want any) {
	t.Helper()
	var got any
	if err := json.Unmarshal([]byte(out), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, decode %v, want %+v", out, err, want)
	}
}

func TestPRList(t *testing.T) {
	f := newFakeForge(t)
	first, second := pullItem(pullID), pullItem("01JF0000000000000000000009")
	second["state"] = "closed"
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != pullPath || r.URL.Query().Get("limit") != "2" {
			t.Errorf("unexpected page %s", r.URL)
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			w.Header().Set("Link", "<"+pullPath+"?cursor=more&limit=2>; rel=\"next\"")
			writeTestJSON(w, map[string]any{"pull_requests": []any{first}})
		case "more":
			writeTestJSON(w, map[string]any{"pull_requests": []any{second, pullItem("01JF0000000000000000000008")}})
		default:
			t.Errorf("unexpected cursor %s", r.URL)
		}
		return true
	}

	code, out, errs := runPRRead(t, f, "list", "acme/app", "--limit", "2")
	if code != 0 || !strings.Contains(errs, "only the newest 2") || strings.Count(out, "\n") != 3 ||
		!strings.Contains(out, pullID+"  merging") || !strings.Contains(out, "0009  closed") ||
		strings.Count(out, strconv.Quote(pullTitle)) != 2 || strings.Contains(out, "outdated") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	code, out, errs = runPRRead(t, f, "list", "acme/app", "--limit", "2", "--json")
	if code != 0 || !strings.Contains(errs, "only the newest 2") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
	checkPRJSON(t, out, []any{first, second})

	// A truncated list without its notice could be mistaken for a complete one.
	e, stdout, _ := prEnv(t, f, nil, f.vars())
	e.stderr = failWriter{}
	if code := run(t.Context(), []string{"pr", "list", "acme/app", "--limit", "2"}, e); code != 1 || stdout.String() != "" {
		t.Errorf("failed notice: exit %d, stdout %q", code, stdout)
	}
}

func TestPRListEmpty(t *testing.T) {
	f := newFakeForge(t)
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("limit") != "30" {
			t.Errorf("default limit: %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"pull_requests":[]}`)
		return true
	}
	if code, out, errs := runPRRead(t, f, "list", "acme/app", "--json"); code != 0 || out != "[]\n" || errs != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
	}
}

func TestPRListNoPartialOutput(t *testing.T) {
	f := newFakeForge(t)
	f.before = func(w http.ResponseWriter, r *http.Request) bool {
		id := pullID
		if r.URL.Query().Get("cursor") == "" {
			w.Header().Set("Link", "<"+pullPath+"?cursor=next&limit=100>; rel=\"next\"")
		} else {
			id = "01JF000000000000000000000\u202e"
		}
		writeTestJSON(w, map[string]any{"pull_requests": []any{pullItem(id)}})
		return true
	}
	for _, flag := range []string{"--json", "--json=false"} {
		code, out, errs := runPRRead(t, f, "list", "acme/app", "--limit", "10000", flag)
		if code != 1 || out != "" || errs == "" || strings.Contains(errs, "\u202e") {
			t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
		}
	}
	if len(f.all()) != 4 {
		t.Errorf("expected two pages per command, got %+v", f.all())
	}
}

func TestPRView(t *testing.T) {
	const description = "WIP\nstate: merged\u009b"
	const reason = "new\nreason\x1b[2J"
	for _, tc := range []struct {
		name, state string
		movement    map[string]any
		want        []string
	}{
		{"older forge", "open", nil, []string{"source moved: unknown", "target moved: unknown", "fast-forward: unknown"}},
		{
			"moved", "merged",
			map[string]any{"source_moved": true, "target_moved": nil, "fast_forward": nil, "fast_forward_reason": reason},
			[]string{"source moved: true", "target moved: unknown", "fast-forward: unknown (" + strconv.Quote(reason) + ")"},
		},
		{
			"fast-forward", "open",
			map[string]any{"source_moved": nil, "target_moved": true, "fast_forward": "possible", "fast_forward_reason": nil},
			[]string{"source moved: unknown", "target moved: true", "fast-forward: possible"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeForge(t)
			pr := pullItem(pullID)
			pr["state"], pr["description"] = tc.state, description
			version, ok := pr["version"].(map[string]any)
			if !ok {
				t.Fatal("pull request fixture lacks a version")
			}
			version["outdated"] = true
			maps.Copy(version, tc.movement)
			if tc.movement != nil {
				pr["description_revision"], pr["description_edited_at"], pr["independent_review_eligible"] = 2.0, forgeExpires, true
			}
			f.before = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != pullPath+"/"+pullID {
					t.Errorf("unexpected path %s", r.URL)
				}
				writeTestJSON(w, pr)
				return true
			}

			code, out, errs := runPRRead(t, f, "view", "acme/app", pullID)
			if code != 0 || errs != "" || strings.ContainsAny(out, "\x1b\u009b\u202e") {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
			}
			text := strings.Join(strings.Fields(out), " ")
			want := []string{
				pullID, "state: " + tc.state, strconv.Quote(pullTitle), strconv.Quote(description), statusRepo, approveVersion,
				strconv.Quote(pullRef), strconv.Quote(approveTarget), statusOID, approveTip, approveBase, "outdated: true",
			}
			if tc.movement != nil {
				want = append(want, "description revision: 2", "description edited at: "+forgeExpires, "eligible: true (storage decides")
			} else {
				want = append(want, "description revision: 1", "eligible: false (approvals of this version cannot count")
				if strings.Contains(text, "description edited at") {
					t.Error("invented edit time")
				}
			}
			for _, field := range append(want, tc.want...) {
				if !strings.Contains(text, field) {
					t.Errorf("stdout %q lacks %q", out, field)
				}
			}
			code, out, errs = runPRRead(t, f, "view", "acme/app", pullID, "--json")
			if code != 0 || errs != "" {
				t.Errorf("exit %d, stderr %q", code, errs)
			}
			checkPRJSON(t, out, pr)
		})
	}
}

func TestPRReadUsage(t *testing.T) {
	f := newFakeForge(t)
	for _, args := range [][]string{
		{"list"},
		{"list", "acme"},
		{"list", "acme/.."},
		{"list", "acme/app", "--host="},
		{"list", "acme/app", "--limit", "0"},
		{"list", "acme/app", "--limit", "10001"},
		{"list", "acme/app", "--limit", "all"},
		{"view", "acme/app"},
		{"view", "acme", pullID},
		{"view", "acme/app", "../x"},
		{"view", "acme/app", pullID, "--host", f.URL},
		{"view", "acme/app", pullID, "--limit", "2"},
	} {
		if code, out, errs := runPRRead(t, f, args...); code != 2 || out != "" || errs == "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
	for _, args := range [][]string{{"pr", "list", "acme/app"}, {"pr", "view", "acme/app", pullID}} {
		for _, bad := range []map[string]string{
			{"MARGIT_FORGE_HOST": ""}, {"MARGIT_FORGE_TOKEN": ""}, {"MARGIT_FORGE_HOST": "http://127.0.0.1"},
		} {
			vars := f.vars()
			vars["MARGIT_HOST"], vars["MARGIT_TOKEN"] = f.URL, "mgt_storage"
			maps.Copy(vars, bad)
			e, out, errb := prEnv(t, f, nil, vars)
			if code := run(t.Context(), args, e); code != 2 || out.String() != "" || strings.Contains(errb.String(), forgeToken) {
				t.Errorf("%v: exit %d, stderr %q", args, code, errb)
			}
		}
	}
	if len(f.all()) != 0 {
		t.Errorf("unexpected requests %+v", f.all())
	}
}

func TestPRReadErrors(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("followed a redirect")
	}))
	defer other.Close()
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"message":"no access"}`},
		{http.StatusForbidden, `{"message":"` + forgeToken + `"}`},
		{http.StatusNotFound, "unknown path"},
		{http.StatusNotFound, `{"message":"repository not found"}`},
		{http.StatusTemporaryRedirect, ""},
		{http.StatusOK, "{}"},
	} {
		f := newFakeForge(t)
		f.before = func(w http.ResponseWriter, _ *http.Request) bool {
			if tc.status == http.StatusTemporaryRedirect {
				w.Header().Set("Location", other.URL)
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
			return true
		}
		for _, args := range [][]string{{"list", "acme/app"}, {"view", "acme/app", pullID}} {
			code, out, errs := runPRRead(t, f, args...)
			if code != 1 || out != "" || errs == "" || strings.Contains(errs, forgeToken) ||
				strings.Contains(errs, "Forge API may be disabled") != (tc.status == http.StatusNotFound) {
				t.Errorf("%v status %d: exit %d, stdout %q, stderr %q", args, tc.status, code, out, errs)
			}
		}
	}
}
