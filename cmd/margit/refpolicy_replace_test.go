package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const (
	staleRevision = "01JF0000000000000000000040"
	nextRevision  = "01JF0000000000000000000043"
	refusalID     = "01JF0000000000000000000044"
	policyRepoID  = "01JF0000000000000000000045"
)

// policyServer holds one repository and its ref policy as JSON.
type policyServer struct {
	mu     sync.Mutex
	policy string
	puts   []string

	// policyGets counts the reads of the policy.
	policyGets int

	// repo replaces the answer to a GET of the repository, if set.
	repo func(w http.ResponseWriter)

	// answer replaces the answer to a PUT, if set.
	answer func(w http.ResponseWriter)
}

func (s *policyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method + " " + r.URL.Path {
	case "GET /-/api/v1/repos/acme/app":
		if s.repo != nil {
			s.repo(w)
			return
		}
		_, _ = io.WriteString(w, repoJSON(policyRepoID))
		return
	case "GET /-/api/v1/repos/acme/app/ref-policy":
		s.policyGets++
	case "PUT /-/api/v1/repos/acme/app/ref-policy":
		b, _ := io.ReadAll(r.Body)
		s.puts = append(s.puts, string(b))
		if s.answer != nil {
			s.answer(w)
			return
		}
		s.policy = withRevision(string(b), nextRevision)

		// A response has the version only with pins.
		if !strings.Contains(s.policy, "required_ssh_signers") {
			s.policy = strings.Replace(s.policy, `,"ssh_signers_version":1`, "", 1)
		}
	default:
		http.NotFound(w, r)
		return
	}
	_, _ = io.WriteString(w, s.policy)
}

func repoJSON(id string) string {
	return `{"id":"` + id + `","org":"acme","name":"app","visibility":"private","default_branch":"refs/heads/main"}`
}

// withRevision replaces the revision of a policy from policyJSON.
func withRevision(policy, revision string) string {
	_, rest, _ := strings.Cut(policy, `,"rules"`)
	return `{"revision":"` + revision + `","rules"` + rest
}

func policyJSON(revision string, rules ...string) string {
	return `{"revision":"` + revision + `","rules":[` + strings.Join(rules, ",") + `]}`
}

// versionedJSON is policyJSON at policyRevision with ssh_signers_version.
func versionedJSON(rules ...string) string {
	return strings.TrimSuffix(policyJSON(policyRevision, rules...), "}") + `,"ssh_signers_version":1}`
}

// ruleJSON returns a rule for a branch. more holds further members, each after a comma.
func ruleJSON(branch string, approvals int, more string) string {
	ref := "refs/heads/" + branch
	return fmt.Sprintf(`{"ref":%q,"ref_raw":%q,"required_approvals":%d%s}`, ref, base64.StdEncoding.EncodeToString([]byte(ref)), approvals, more)
}

// replacePolicy runs replace against h with file as the content of --file. It adds --apply
// unless flags has another mode.
func replacePolicy(t *testing.T, h http.Handler, file string, flags ...string) (code int, stdout, stderr string) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"repo", "ref-policy", "replace", "acme/app", "--repo-id", policyRepoID, "--file", path}, flags...)
	if !slices.Contains(flags, "--dry-run") && !slices.Contains(flags, "--renew") {
		args = append(args, "--apply")
	}
	return runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
}

func TestRefPolicyReplace(t *testing.T) {
	pin := `,"required_ssh_signers":[{"account_id":"` + policyAccount + `","fingerprint":"SHA256:` + strings.Repeat("A", 43) + `"}]`
	check := `,"required_checks":[{"context":"build","reporter":"serviceaccount:ci"}]`
	main1, main2, dev := ruleJSON("main", 1, ""), ruleJSON("main", 2, ""), ruleJSON("dev", 0, check)
	stored := policyJSON(policyRevision, dev, main1)
	pinned := versionedJSON(ruleJSON("main", 1, pin))

	for name, tc := range map[string]struct {
		current, file string
		flags         []string
		code          int
		put           string // "" if the command must send nothing.
		stderr        string
	}{
		"change":                     {stored, policyJSON(policyRevision, dev, main2), nil, 0, policyJSON(policyRevision, dev, main2), ""},
		"any order":                  {stored, policyJSON(policyRevision, main2, dev), nil, 0, policyJSON(policyRevision, dev, main2), ""},
		"first policy":               {policyJSON(""), policyJSON("", main1), nil, 0, policyJSON("", main1), ""},
		"clear":                      {stored, policyJSON(policyRevision), nil, 0, policyJSON(policyRevision), ""},
		"same rules":                 {stored, policyJSON(policyRevision, main1, dev), nil, 0, "", "nothing was sent"},
		"same rules, stale revision": {stored, policyJSON(staleRevision, dev, main1), nil, 0, "", "nothing was sent"},
		"stale":                      {stored, policyJSON(staleRevision, main2), nil, 1, "", policyRevision + " and the file has " + staleRevision},
		"stale, never set":           {stored, policyJSON("", main2), nil, 1, "", "the file has none (never set)"},
		"stale dry run":              {stored, policyJSON(staleRevision, main2), []string{"--dry-run"}, 1, "", "nothing was sent"},
		"dry run":                    {stored, policyJSON(policyRevision, main2), []string{"--dry-run"}, 0, "", ""},

		"renew":                  {stored, stored, []string{"--renew"}, 0, stored, ""},
		"renew no policy":        {policyJSON(""), policyJSON(""), []string{"--renew"}, 0, policyJSON(""), ""},
		"renew pins":             {pinned, pinned, []string{"--renew"}, 0, pinned, ""},
		"renew with other rules": {stored, policyJSON(policyRevision, main1), []string{"--renew"}, 1, "", "--renew needs a file with the current rules"},
		"renew stale":            {stored, policyJSON(staleRevision, dev, main1), []string{"--renew"}, 1, "", "nothing was sent"},

		"remove last pin":                {pinned, versionedJSON(main1), nil, 0, versionedJSON(main1), ""},
		"remove last pin again":          {policyJSON(nextRevision, main1), versionedJSON(main1), nil, 0, "", "nothing was sent"},
		"remove last pin, no version":    {pinned, policyJSON(policyRevision, main1), nil, 1, "", "needs ssh_signers_version"},
		"remove pin dry run, no version": {pinned, policyJSON(policyRevision, main1), []string{"--dry-run"}, 1, "", "needs ssh_signers_version"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &policyServer{policy: tc.current}
			code, out, errs := replacePolicy(t, s, tc.file, tc.flags...)
			if code != tc.code || !strings.Contains(errs, tc.stderr) || tc.stderr == "" && errs != "" {
				t.Errorf("exit %d, stderr %q, want %d and %q", code, errs, tc.code, tc.stderr)
			}
			if got := strings.Join(s.puts, "\n"); got != tc.put {
				t.Errorf("PUT\n%s\nwant\n%s", got, tc.put)
			}
			if tc.put != "" && !strings.HasPrefix(out, "revision:") || tc.put != "" && !strings.Contains(out, nextRevision) {
				t.Errorf("stdout %q, want the stored policy", out)
			}
			if (out == "") != (code != 0) {
				t.Errorf("exit %d with stdout %q, want output only on success", code, out)
			}
		})
	}
}

// TestRefPolicyReplaceSigners checks that the command refuses a signer that is new on its
// branch before it sends anything, and that --dry-run refuses the same files as --apply.
func TestRefPolicyReplaceSigners(t *testing.T) {
	pins := func(keys ...string) string {
		list := make([]string, len(keys))
		for i, key := range keys {
			list[i] = `{"account_id":"` + policyAccount + `","fingerprint":"SHA256:` + key + strings.Repeat("A", 42) + `"}`
		}
		return `,"required_ssh_signers":[` + strings.Join(list, ",") + `]`
	}
	dev, main := ruleJSON("dev", 1, ""), ruleJSON("main", 1, "")
	devA, mainA := ruleJSON("dev", 1, pins("A")), ruleJSON("main", 1, pins("A"))
	mainB, mainAB := ruleJSON("main", 1, pins("B")), ruleJSON("main", 1, pins("A", "B"))

	for name, tc := range map[string]struct {
		current, file string
		refused       bool
	}{
		"first policy":            {policyJSON(""), withRevision(versionedJSON(mainA), ""), true},
		"first pin":               {policyJSON(policyRevision, main), versionedJSON(mainA), true},
		"second pin":              {versionedJSON(mainA), versionedJSON(mainAB), true},
		"other pin":               {versionedJSON(mainA), versionedJSON(mainB), true},
		"pin from another branch": {versionedJSON(dev, mainA), versionedJSON(devA, mainA), true},
		"move to another branch":  {versionedJSON(dev, mainA), versionedJSON(devA, main), true},
		"move to a new rule":      {versionedJSON(mainA), versionedJSON(devA), true},

		"keep pins, change approvals": {versionedJSON(mainAB), versionedJSON(ruleJSON("main", 2, pins("A", "B"))), false},
		"keep pin, add rule":          {versionedJSON(mainA), versionedJSON(dev, mainA), false},
		"remove one pin":              {versionedJSON(mainAB), versionedJSON(mainB), false},
		"remove from one branch":      {versionedJSON(devA, mainA), versionedJSON(dev, mainA), false},
		"remove pinned rule":          {versionedJSON(dev, mainA), versionedJSON(dev), false},
		"clear":                       {versionedJSON(mainA), versionedJSON(), false},
	} {
		t.Run(name, func(t *testing.T) {
			wantCode, wantPut := 0, tc.file
			if tc.refused {
				wantCode, wantPut = 1, ""
			}
			for _, flags := range [][]string{{"--dry-run"}, nil} {
				s := &policyServer{policy: tc.current}
				code, out, errs := replacePolicy(t, s, tc.file, flags...)
				if code != wantCode || (out == "") != tc.refused || strings.Contains(errs, "can't add required SSH signers") != tc.refused {
					t.Errorf("%v: exit %d, stdout %q, stderr %q, want exit %d", flags, code, out, errs, wantCode)
				}
				want := wantPut
				if flags != nil {
					want = ""
				}
				if got := strings.Join(s.puts, "\n"); got != want {
					t.Errorf("%v: PUT\n%s\nwant\n%s", flags, got, want)
				}
			}
		})
	}
}

func TestRefPolicyReplaceJSON(t *testing.T) {
	rule := ruleJSON("main", 1, "")
	want := policyJSON(nextRevision, rule) + "\n"
	s := &policyServer{policy: policyJSON(policyRevision)}

	// The second run finds the rules in place.
	for range 2 {
		if code, out, errs := replacePolicy(t, s, policyJSON(policyRevision, rule), "--json"); code != 0 || out != want {
			t.Errorf("exit %d, stderr %q, stdout\n%s\nwant\n%s", code, errs, out, want)
		}
	}
	if len(s.puts) != 1 {
		t.Errorf("%d PUTs, want 1", len(s.puts))
	}
}

func TestRefPolicyReplacePreview(t *testing.T) {
	check := `,"required_checks":[{"context":"build","reporter":"serviceaccount:ci"}]`
	current := policyJSON(policyRevision, ruleJSON("dev", 0, ""), ruleJSON("main", 2, check))
	file := policyJSON(policyRevision, ruleJSON("main", 2, ""), ruleJSON("new", 1, ""))
	want := `current revision:  ` + policyRevision + `
file revision:     ` + policyRevision + `
CHANGE  BRANCH             REQUIREMENT         VALUE
remove  "refs/heads/dev"   required approvals  0
keep    "refs/heads/main"  required approvals  2
remove  "refs/heads/main"  required check      "build" from serviceaccount:ci
add     "refs/heads/new"   required approvals  1
`
	if code, out, errs := replacePolicy(t, &policyServer{policy: current}, file, "--dry-run"); code != 0 || out != want || errs != "" {
		t.Errorf("exit %d, stderr %q, stdout\n%s\nwant\n%s", code, errs, out, want)
	}

	// A refusal shows the competing edit in the same way, but only on stderr.
	want = strings.Replace(want, "file revision:     "+policyRevision, "file revision:     "+staleRevision, 1) + "margit: "
	for _, flags := range [][]string{nil, {"--json"}, {"--dry-run"}} {
		code, out, errs := replacePolicy(t, &policyServer{policy: current}, withRevision(file, staleRevision), flags...)
		if code != 1 || out != "" || !strings.HasPrefix(errs, want) {
			t.Errorf("%v: exit %d, stdout %q, stderr\n%s\nwant prefix\n%s", flags, code, out, errs, want)
		}
	}
}

// TestRefPolicyReplaceRepoID checks that the command stops before the policy unless the
// repository has the ID of --repo-id. The file and the server both have the revision "", so
// only the ID tells the repositories apart.
func TestRefPolicyReplaceRepoID(t *testing.T) {
	const other = "01JF0000000000000000000046"
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"other repository": {http.StatusOK, repoJSON(other), `acme/app has repository ID "` + other + `" and --repo-id is "` + policyRepoID + `"`},
		"empty ID":         {http.StatusOK, repoJSON(""), `acme/app has repository ID ""`},
		"no ID":            {http.StatusOK, `{}`, `acme/app has repository ID ""`},
		"not found":        {http.StatusNotFound, `{"message":"no such repository","request_id":"01N"}`, "no such repository"},
	} {
		for _, flags := range [][]string{nil, {"--json"}, {"--dry-run"}, {"--renew"}} {
			s := &policyServer{policy: policyJSON(""), repo: func(w http.ResponseWriter) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}}
			code, out, errs := replacePolicy(t, s, policyJSON("", ruleJSON("main", 1, "")), flags...)
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("%s %v: exit %d, stdout %q, stderr %q, want %q", name, flags, code, out, errs, tc.want)
			}
			if s.policyGets != 0 || len(s.puts) != 0 {
				t.Errorf("%s %v: %d policy reads and %d PUTs, want none", name, flags, s.policyGets, len(s.puts))
			}
		}
	}
}

// TestRefPolicyReplaceErrors checks that the command sends a failed PUT only once.
func TestRefPolicyReplaceErrors(t *testing.T) {
	refuse := func(status int, more string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"message":"refused here","request_id":%q%s}`, refusalID, more)
		}
	}
	for name, tc := range map[string]struct {
		answer  func(http.ResponseWriter)
		want    string
		unknown bool
	}{
		"no access":   {refuse(http.StatusForbidden, ""), "refused here", false},
		"invalid":     {refuse(http.StatusUnprocessableEntity, ""), "refused here", false},
		"unavailable": {refuse(http.StatusServiceUnavailable, ""), "the outcome is unknown", true},
		"lost reply":  {func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, "the outcome is unknown", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &policyServer{policy: policyJSON(policyRevision), answer: tc.answer}
			code, out, errs := replacePolicy(t, s, policyJSON(policyRevision, ruleJSON("main", 1, "")))
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) || strings.Contains(errs, "run the same command again") != tc.unknown {
				t.Errorf("exit %d, stdout %q, stderr %q", code, out, errs)
			}
			if len(s.puts) != 1 {
				t.Errorf("%d PUTs, want 1", len(s.puts))
			}
		})
	}
}

// TestRefPolicyReplaceConflict checks what the command reports after a 409, which depends on
// the policy that it then reads. It sends one PUT in every case.
func TestRefPolicyReplaceConflict(t *testing.T) {
	old, desired := ruleJSON("main", 1, ""), ruleJSON("main", 2, "")
	before, file := policyJSON(policyRevision, old), policyJSON(policyRevision, desired)
	matching := policyJSON(nextRevision, desired)
	competing := policyJSON(nextRevision, ruleJSON("other", 3, ""))
	unavailable := func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }
	otherRepo := func(w http.ResponseWriter) { _, _ = io.WriteString(w, repoJSON("01JF0000000000000000000046")) }

	for name, tc := range map[string]struct {
		file  string
		flags []string
		code  string // The code in the 409, if any.
		after string // The policy after the 409.
		repo  func(http.ResponseWriter)
		reads int
		out   string // "" if the command must fail.
		want  []string
	}{
		"match":      {file: file, after: matching, reads: 2, out: "revision:", want: []string{"refused this request, but the ref policy already has"}},
		"match JSON": {file: file, flags: []string{"--json"}, after: matching, reads: 2, out: matching + "\n", want: []string{"refused this request"}},
		"competing edit": {file: file, after: competing, reads: 2, want: []string{
			"current revision:  " + nextRevision, `"refs/heads/other"`, `"refs/heads/main"`, "now has revision " + nextRevision, "refused here",
		}},
		"competing edit JSON": {file: file, flags: []string{"--json"}, after: competing, reads: 2, want: []string{`"refs/heads/other"`, "refused here"}},
		"same rules renewed":  {file: file, after: policyJSON(nextRevision, old), reads: 2, want: []string{"now has revision " + nextRevision}},
		"unchanged":           {file: file, after: before, reads: 2, want: []string{"the ref policy is unchanged", "refused here"}},

		// A failed read or another repository leaves the outcome open and shows no policy.
		"repository unreadable": {file: file, after: matching, repo: unavailable, reads: 1, want: []string{"the outcome is unresolved", "refused here", "503"}},
		"policy unreadable":     {file: file, after: "{}", reads: 2, want: []string{"the outcome is unresolved", "refused here", "without revision or rules"}},
		"other repository":      {file: file, after: matching, repo: otherRepo, reads: 1, want: []string{"the outcome is unresolved", "refused here", "has repository ID"}},

		"no room":       {file: file, code: "manifest_too_large", after: matching, reads: 1, want: []string{"manifest_too_large", "make room", "refused here"}},
		"renew no room": {file: before, flags: []string{"--renew"}, code: "manifest_too_large", after: before, reads: 1, want: []string{"manifest_too_large"}},

		// Equal rules don't make a refused renewal a success, whatever the revision.
		"renew, new revision": {file: before, flags: []string{"--renew"}, after: policyJSON(nextRevision, old), reads: 2, want: []string{"now has revision " + nextRevision, "refused here"}},
		"renew, unchanged":    {file: before, flags: []string{"--renew"}, after: before, reads: 2, want: []string{"the ref policy is unchanged", "refused here"}},
		"renew, competing":    {file: before, flags: []string{"--renew"}, after: competing, reads: 2, want: []string{`"refs/heads/other"`, "refused here"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &policyServer{policy: before}
			s.answer = func(w http.ResponseWriter) {
				s.policy, s.repo = tc.after, tc.repo
				w.WriteHeader(http.StatusConflict)
				body := fmt.Sprintf(`{"message":"refused here","request_id":%q}`, refusalID)
				if tc.code != "" {
					body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"code":%q}`, tc.code)
				}
				_, _ = io.WriteString(w, body)
			}
			code, out, errs := replacePolicy(t, s, tc.file, tc.flags...)
			if (code == 0) != (tc.out != "") || !strings.HasPrefix(out, tc.out) || tc.out == "" && out != "" {
				t.Errorf("exit %d, stdout %q, want prefix %q", code, out, tc.out)
			}
			for _, want := range tc.want {
				if !strings.Contains(errs, want) {
					t.Errorf("stderr %q lacks %q", errs, want)
				}
			}
			if len(s.puts) != 1 || s.policyGets != tc.reads || s.policy != tc.after {
				t.Errorf("%d PUTs and %d policy reads, want 1 and %d, policy %s", len(s.puts), s.policyGets, tc.reads, s.policy)
			}
		})
	}
}

// TestRefPolicyReplaceFlagAsFile checks that --file doesn't take the next flag as its path,
// also if a file has that name.
func TestRefPolicyReplaceFlagAsFile(t *testing.T) {
	t.Chdir(t.TempDir())
	file := policyJSON(policyRevision, ruleJSON("main", 1, ""))
	for _, name := range []string{"--dry-run", "--renew", "-"} {
		if err := os.WriteFile("./"+name, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		args []string
		code int
		puts int
	}{
		{[]string{"--apply", "--file", "--dry-run"}, 2, 0},
		{[]string{"--apply", "--file=--dry-run"}, 2, 0},
		{[]string{"--apply", "--file", "--renew"}, 2, 0},
		{[]string{"--file", "--renew"}, 2, 0},
		{[]string{"--apply", "--file", "-"}, 2, 0},
		{[]string{"--file", "./--dry-run", "--dry-run"}, 0, 0},
		{[]string{"--file", "./--dry-run", "--apply"}, 0, 1},
	} {
		s := &policyServer{policy: policyJSON(policyRevision)}
		srv := httptest.NewServer(s)
		args := append([]string{"repo", "ref-policy", "replace", "acme/app", "--repo-id", policyRepoID}, tc.args...)
		code, _, errs := runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
		srv.Close()
		if code != tc.code || len(s.puts) != tc.puts || tc.code == 2 && (s.policyGets != 0 || !strings.Contains(errs, "write ./-")) {
			t.Errorf("%v: exit %d, %d PUTs, %d policy reads, stderr %q", tc.args, code, len(s.puts), s.policyGets, errs)
		}
	}
}

// TestRefPolicyReplaceUnclearFlags checks that the command sends nothing unless the flags
// say once what to do. The file is valid, so only the flags can stop it.
func TestRefPolicyReplaceUnclearFlags(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("proposed.json", []byte(policyJSON(policyRevision, ruleJSON("main", 1, ""))), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()

	id, file := []string{"--repo-id", policyRepoID}, []string{"--file", "proposed.json"}
	const once, mode = "once each", "exactly one of --dry-run, --apply and --renew"
	const host = `a host can't start with "-"`
	for _, tc := range []struct {
		args []string
		want string
	}{
		// The first flag takes --dry-run as its value and the second one replaces it.
		{slices.Concat(id, []string{"--file", "--dry-run"}, file), once},
		{slices.Concat(file, []string{"--repo-id", "--dry-run"}, id), once},
		{slices.Concat(id, file, []string{"--host", "--dry-run", "--host", srv.URL}), host},
		{slices.Concat(id, file, []string{"--host", "--renew", "--host", srv.URL}), host},
		{slices.Concat(id, file, []string{"--apply", "--host", "--dry-run", "--host", srv.URL}), host},
		{slices.Concat(id, file, []string{"--apply", "--host", "--renew", "--host", srv.URL}), host},
		{slices.Concat(id, file, []string{"--apply", "--host=--dry-run", "--host", srv.URL}), host},

		{slices.Concat(id, []string{"--apply", "--file", "--dry-run"}, file), once},
		{slices.Concat(file, []string{"--apply", "--repo-id", "--dry-run"}, id), once},
		{slices.Concat(id, file, file, []string{"--apply"}), once},
		{slices.Concat(id, id, file, []string{"--apply"}), once},
		{slices.Concat(file, []string{"--apply", "--repo-id", "--dry-run"}), "--repo-id needs a repository ID"},

		{slices.Concat(id, file), mode},
		{slices.Concat(id, file, []string{"--apply=false"}), mode},
		{slices.Concat(id, file, []string{"--renew=false"}), mode},
		{slices.Concat(id, file, []string{"--apply", "--dry-run"}), mode},
		{slices.Concat(id, file, []string{"--apply", "--renew"}), mode},
		{slices.Concat(id, file, []string{"--dry-run", "--renew"}), mode},
		{slices.Concat(id, file, []string{"--dry-run", "--apply", "--renew"}), mode},

		// A mode that is switched off again still counts as given.
		{slices.Concat(id, file, []string{"--dry-run", "--apply", "--dry-run=false"}), mode},
		{slices.Concat(id, file, []string{"--dry-run=false", "--apply"}), mode},
		{slices.Concat(id, file, []string{"--renew", "--dry-run=false"}), mode},
		{slices.Concat(id, file, []string{"--apply", "--renew=false"}), mode},
		{slices.Concat(id, file, []string{"--dry-run", "--apply=false"}), mode},
		{slices.Concat(id, file, []string{"--dry-run=false"}), mode},
		{slices.Concat(id, file, []string{"--apply", "--apply=false"}), mode},
	} {
		args := append([]string{"repo", "ref-policy", "replace", "acme/app"}, tc.args...)
		code, out, errs := runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
		if code != 2 || out != "" || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, want %q", tc.args, code, out, errs, tc.want)
		}
	}

	// --host can also come before the command.
	for _, mode := range []string{"--dry-run", "--renew"} {
		args := slices.Concat([]string{"--host", mode, "repo", "ref-policy", "replace", "acme/app"}, id, file, []string{"--apply", "--host", srv.URL})
		code, out, errs := runIn(t, t.TempDir(), map[string]string{"MARGIT_HOST": srv.URL, "MARGIT_TOKEN": "mgt_x"}, args...)
		if code != 2 || out != "" || !strings.Contains(errs, host) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, want %q", args, code, out, errs, host)
		}
	}
}

// TestRefPolicyReplaceHost checks that a valid --host works before and after the command.
func TestRefPolicyReplaceHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(policyJSON(policyRevision, ruleJSON("main", 1, ""))), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &policyServer{policy: policyJSON(policyRevision)}
	srv := httptest.NewServer(s)
	defer srv.Close()
	replace := []string{"repo", "ref-policy", "replace", "acme/app", "--repo-id", policyRepoID, "--file", path, "--dry-run"}
	for _, args := range [][]string{
		slices.Concat([]string{"--host", srv.URL}, replace),
		slices.Concat([]string{"--host=" + srv.URL}, replace),
		slices.Concat(replace, []string{"--host", srv.URL}),

		// The last --host still wins.
		slices.Concat([]string{"--host", "git.example.com"}, replace, []string{"--host", srv.URL}),
	} {
		if code, _, errs := runIn(t, t.TempDir(), nil, args...); code != 0 {
			t.Errorf("%v: exit %d, stderr %q", args, code, errs)
		}
	}
	if s.policyGets != 4 || len(s.puts) != 0 {
		t.Errorf("%d policy reads and %d PUTs, want 4 and 0", s.policyGets, len(s.puts))
	}
}

// TestRefPolicyReplaceAgain runs the command again after a PUT that landed and lost its reply.
func TestRefPolicyReplaceAgain(t *testing.T) {
	file := policyJSON(policyRevision, ruleJSON("main", 1, ""))
	for name, tc := range map[string]struct {
		current string
		flags   []string
		code    int
	}{
		"replace": {policyJSON(policyRevision), nil, 0},

		// The refusal shows equal rules under a new revision, which the operator checks.
		"renew": {file, []string{"--renew"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := &policyServer{policy: tc.current}
			s.answer = func(http.ResponseWriter) {
				s.policy = withRevision(file, nextRevision)
				panic(http.ErrAbortHandler)
			}
			if code, _, errs := replacePolicy(t, s, file, tc.flags...); code != 1 {
				t.Fatalf("first run: exit %d, stderr %q", code, errs)
			}
			code, out, errs := replacePolicy(t, s, file, tc.flags...)
			if code != tc.code || !strings.Contains(out+errs, nextRevision) || (out == "") != (code != 0) || !strings.Contains(errs, "nothing was sent") || len(s.puts) != 1 {
				t.Errorf("second run: exit %d, %d PUTs, stdout %q, stderr %q", code, len(s.puts), out, errs)
			}
		})
	}
}

func TestRefPolicyReplaceFile(t *testing.T) {
	rule := ruleJSON("main", 1, "")
	valid := policyJSON(policyRevision, rule)
	noRequest := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("sent a request") })
	for name, tc := range map[string]struct{ file, want string }{
		"empty":               {"", "EOF"},
		"null":                {"null", "unexpected null"},
		"null rules":          {`{"revision":"","rules":null}`, "unexpected null"},
		"null checks":         {policyJSON("", ruleJSON("main", 1, `,"required_checks":null`)), "unexpected null"},
		"unknown member":      {strings.TrimSuffix(valid, "}") + `,"extra":1}`, "extra"},
		"unknown rule member": {policyJSON("", ruleJSON("main", 1, `,"extra":1`)), "extra"},
		"duplicate member":    {strings.TrimSuffix(valid, "}") + `,"revision":""}`, "duplicate"},
		"second value":        {valid + valid, "after top-level value"},
		"no revision":         {`{"rules":[]}`, "revision and rules are required"},
		"no rules":            {`{"revision":""}`, "revision and rules are required"},
		"no approvals":        {strings.Replace(valid, `,"required_approvals":1`, "", 1), "required_approvals"},
		"branch twice":        {policyJSON("", rule, rule), "has a rule already"},
		"too large":           {valid + strings.Repeat(" ", maxRefPolicyFile), "the file is over"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errs := replacePolicy(t, noRequest, tc.file, "--dry-run")
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("exit %d, stdout %q, stderr %q, want %q", code, out, errs, tc.want)
			}
		})
	}
}
