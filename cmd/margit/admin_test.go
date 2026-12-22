package main

import (
	"encoding/json/v2"
	"testing"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func TestAdmin(t *testing.T) {
	tests := []struct {
		args               []string
		code               int
		method, path, body string
		stdout, stderr     string
	}{
		{
			[]string{"admin", "token", "issue", "--name", "ci", "--scope", "acme/*:read", "--scope", "acme/app:write", "--ttl", "720h"},
			0,
			"POST", "/-/api/v1/tokens", `{"name":"ci","scopes":["acme/*:read","acme/app:write"],"ttl_seconds":2592000}`,
			"mgt_new]0;x\n", "id 01T, expires 2026-12-15T00:00:00Z\n",
		},
		{
			[]string{"admin", "token", "revoke", "--id", "01T"},
			0,
			"POST", "/-/api/v1/revocations", `{"token_id":"01T"}`, "revoked 01T\n", "",
		},
		{
			[]string{"admin", "token", "revoke", "--subject", "serviceaccount:ci"},
			0,
			"POST", "/-/api/v1/revocations", `{"subject":"serviceaccount:ci"}`,
			"tokens of serviceaccount:ci issued after 2026-12-14T12:01:00Z are valid\n", "",
		},
		{
			[]string{"admin", "verify", "acme/app"},
			0, "POST", "/-/api/v1/repos/acme/app/verify", "",
			"seq:          2\nentries:      2\ncheckpoints:  0\npacks:        1\nbytes:        100\nproblems:     0\n", "",
		},
		{
			[]string{"admin", "verify", "acme/old"},
			0, "POST", "/-/api/v1/repos/acme/old/verify", "",
			"seq:                7\nentries:            7\ncheckpoints:        0\npacks:              1\nbytes:              100\nreplay stopped at:  5\nproblems:           0\n", "",
		},
		{
			[]string{"admin", "verify", "acme/bad"},
			1, "POST", "/-/api/v1/repos/acme/bad/verify", "",
			"seq:          2\nentries:      2\ncheckpoints:  0\npacks:        1\nbytes:        100\nproblems:     1\n\nKEY              PROBLEM\nrepos/x/packs/p  hash [2Jmismatch\n",
			"margit: verify found problems\n",
		},
		{
			[]string{"admin", "verify", "--git", "acme/app"},
			0, "POST", "/-/api/v1/repos/acme/app/verify", "",
			"seq:          2\nentries:      2\ncheckpoints:  0\npacks:        1\nbytes:        100\ngit checked:  true\nproblems:     0\n", "",
		},
		{
			[]string{"admin", "verify", "--git", "acme/failed"},
			1, "POST", "/-/api/v1/repos/acme/failed/verify", "",
			"seq:          2\nentries:      2\ncheckpoints:  0\npacks:        1\nbytes:        100\ngit error:    no [2Jspace\nproblems:     0\n",
			"margit: the git check didn't finish\n",
		},
		{
			// A server that doesn't know the parameter ignores it.
			[]string{"admin", "verify", "--git", "acme/old"},
			1, "POST", "/-/api/v1/repos/acme/old/verify", "",
			"seq:                7\nentries:            7\ncheckpoints:        0\npacks:              1\nbytes:              100\nreplay stopped at:  5\nproblems:           0\n",
			"margit: the server doesn't support --git, so git checked nothing\n",
		},
		{
			[]string{"admin", "usage", "acme/app"},
			0, "GET", "/-/api/v1/repos/acme/app/usage", "",
			"seq:              2\nrefs:             1\npacks:            1\npack bytes:       90\nindex bytes:      10\npending entries:  2\ncheckpointed:     false\n", "",
		},
	}
	for _, tt := range tests {
		api := &fakeAPI{}
		code, out, errs := cli(t, api, nil, tt.args...)
		if code != tt.code || out != tt.stdout || errs != tt.stderr {
			t.Errorf("%v: exit %d\nstdout %q\nstderr %q", tt.args, code, out, errs)
		}
		if api.method != tt.method || api.path != tt.path || api.body != tt.body || api.auth != "Bearer mgt_x" {
			t.Errorf("%v: request %s %s %q auth %q", tt.args, api.method, api.path, api.body, api.auth)
		}
	}
}

func TestAdminJSON(t *testing.T) {
	code, out, errs := cli(t, &fakeAPI{}, nil, "admin", "token", "issue", "--name", "ci", "--scope", "acme/*:read", "--ttl", "1h", "--json")
	var tok storageapiv1.IssuedToken
	if err := json.Unmarshal([]byte(out), &tok); code != 0 || err != nil || tok.Token != "mgt_new\x1b]0;x\a" || errs != "" {
		t.Errorf("issue: exit %d, %v, %q, stderr %q", code, err, out, errs)
	}
	code, out, _ = cli(t, &fakeAPI{}, nil, "admin", "verify", "acme/bad", "--json")
	var rep storageapiv1.VerifyReport
	if err := json.Unmarshal([]byte(out), &rep); code != 1 || err != nil || len(rep.Problems) != 1 {
		t.Errorf("verify: exit %d, %v, %q", code, err, out)
	}
	code, out, _ = cli(t, &fakeAPI{}, nil, "admin", "usage", "acme/app", "--json")
	var u storageapiv1.Usage
	if err := json.Unmarshal([]byte(out), &u); code != 0 || err != nil || u.PackBytes != 90 {
		t.Errorf("usage: exit %d, %v, %q", code, err, out)
	}
	code, out, _ = cli(t, &fakeAPI{}, nil, "admin", "token", "revoke", "--id", "01T", "--json")
	var r storageapiv1.Revocation
	if err := json.Unmarshal([]byte(out), &r); code != 0 || err != nil || r.TokenId != "01T" {
		t.Errorf("revoke: exit %d, %v, %q", code, err, out)
	}
}

func TestAdminUsage(t *testing.T) {
	for _, args := range [][]string{
		{"admin", "bogus"},
		{"admin", "token", "issue", "--scope", "a", "--ttl", "1h"},
		{"admin", "token", "issue", "--name", "ci", "--ttl", "1h"},
		{"admin", "token", "issue", "--name", "ci", "--scope", "a"},
		{"admin", "token", "issue", "--name", "ci", "--scope", "a", "--ttl", "-1h"},
		{"admin", "token", "issue", "--name", "ci", "--scope", "a", "--ttl", "1500ms"},
		{"admin", "token", "issue", "--name", "ci", "--scope", "a", "--ttl", "soon"},
		{"admin", "token", "issue", "x", "--name", "ci", "--scope", "a", "--ttl", "1h"},
		{"admin", "token", "revoke"},
		{"admin", "token", "revoke", "--id", "01T", "--subject", "serviceaccount:ci"},
		{"admin", "verify", "acme"},
		{"admin", "usage"},
	} {
		api := &fakeAPI{}
		if code, _, errs := cli(t, api, nil, args...); code != 2 || api.method != "" {
			t.Errorf("%v: exit %d, stderr %q, request %s", args, code, errs, api.method)
		}
	}
}
