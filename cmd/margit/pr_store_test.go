package main

import (
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/KimNorgaard/margit/pkg/client"
)

func commentToSave() savedPRWrite {
	return savedPRWrite{
		StorageOrigin: "https://git.example", ForgeOrigin: "https://forge.example",
		AccountID: aliceAccount, RepositoryID: statusRepo, Org: "acme", Repo: "app",
		Command: prComment, PullRequestID: approvePull, VersionID: approveVersion, ParentID: "01JF0000000000000000000004",
		Body: "Why <this>?\n", Intent: strings.Repeat("a", 64), IdempotencyKey: storedOperation,
		State: prWriteState{Kind: prPending},
	}
}

func assignmentToSave(command string) savedPRWrite {
	a := commentToSave()
	a.VersionID, a.ParentID, a.Body = "", "", ""
	a.Command, a.Handle = command, "dev-1"
	return a
}

func closeToSave() savedPRWrite {
	a := commentToSave()
	a.Command, a.ParentID, a.Body = prClose, "", ""
	return a
}

func editToSave() savedPRWrite {
	a := closeToSave()
	a.Command, a.VersionID = prEdit, ""
	a.DescriptionRevision = 2
	return a // Empty text explicitly clears the description.
}

func openToSave() savedPRWrite {
	a := closeToSave()
	a.Command, a.PullRequestID, a.VersionID = prOpen, "", ""
	a.Title, a.SourceRef, a.TargetRef = "Propose a fix", "refs/heads/topic", "refs/heads/main"
	return a
}

func mergeToSave() savedPRWrite {
	a := closeToSave()
	a.Command = prMerge
	return a
}

func writesToSave() []savedPRWrite {
	refresh := closeToSave()
	refresh.Command = prRefresh
	return []savedPRWrite{
		commentToSave(), assignmentToSave(prAssign), assignmentToSave(prUnassign),
		closeToSave(), editToSave(), openToSave(), refresh, mergeToSave(),
	}
}

func TestPRWriteRoutes(t *testing.T) {
	// The first CLI with retries wrote this v1 comment. Its exact body must
	// survive an upgrade, including the original escaping of '<' and '>'.
	const oldComment = `{"storage_origin":"https://git.example","forge_origin":"https://forge.example",
		"org":"acme","repo":"app","account_id":"01JF000000000000000000000A","repository_id":"01JF0000000000000000000001",
		"format":1,"key":"01JF000000000000000000000Z","command":"comment","pull_request_id":"01JF0000000000000000000002",
		"body":"{\"version_id\":\"01JF0000000000000000000003\",\"body\":\"Why \\u003cthis\\u003e?\\n\",\"parent_id\":\"01JF0000000000000000000004\"}",
		"intent":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","state":{"kind":"pending"}}`
	if got, err := decodePRWrite([]byte(oldComment), storedOperation); err != nil || got != commentToSave() {
		t.Fatalf("v1 comment: %+v, %v", got, err)
	}

	for _, want := range writesToSave() {
		r, err := want.record()
		if err != nil {
			t.Fatal(err)
		}
		if want.Command == prUnassign {
			if string(r.Handle) != `"dev-1"` || r.Body != "{}" {
				t.Fatal("removal must name the reviewer only in the path")
			}
		} else if r.Handle != nil || want.Command == prAssign && r.Body != `{"handle":"dev-1"}` {
			t.Fatalf("wrong %s path or body", want.Command)
		}
		check := func(r prWriteRecord, valid bool) {
			t.Helper()
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodePRWrite(b, storedOperation)
			if valid && (err != nil || got != want) || !valid && !errors.Is(err, errPRRecord) {
				t.Errorf("%s record %s: got %+v, %v", want.Command, b, got, err)
			}
		}
		check(r, true)
		for _, other := range writesToSave() {
			// These commands take the same path arguments and version-only body.
			versionOnly := []string{prClose, prRefresh, prMerge}
			if other.Command == want.Command || slices.Contains(versionOnly, other.Command) && slices.Contains(versionOnly, want.Command) {
				continue
			}
			bad := r
			bad.Command = other.Command
			check(bad, false)
		}
		for _, handle := range []string{`null`, `""`, `"../x"`, `"UPPER"`} {
			bad := r
			bad.Handle = []byte(handle)
			check(bad, false)
			bad = r
			bad.Body = `{"handle":` + handle + `}`
			check(bad, false)
		}
		bad := r
		if want.Command == prUnassign {
			bad.Handle = nil
		} else {
			bad.Handle = []byte(`"dev-1"`)
		}
		check(bad, false)
		for reason, commands := range map[string][]string{
			prRegistrationRefused:     {prOpen, prRefresh},
			prRefreshSuperseded:       {prRefresh},
			prMergeCanceled:           {prMerge},
			"original_login_required": {},
		} {
			// A settled key cannot leave an unknown earlier outcome.
			want.State = prWriteState{Kind: prStopped, Reason: reason}
			r.State = map[string]any{"kind": prStopped, "reason": reason, "unknown": false}
			check(r, slices.Contains(commands, want.Command))
			r.State["unknown"] = true
			check(r, false)
		}
		// For a stale intent on retry, only an edit may have a stopped record.
		for reason, commands := range map[string][]string{
			prPullClosed:              {prAssign, prUnassign, prClose, prRefresh, prMerge},
			prPullMerged:              {prAssign, prUnassign, prClose, prRefresh, prMerge},
			prReviewerUnavailable:     {prAssign},
			prVersionChanged:          {prClose, prRefresh, prMerge},
			prOtherMergePending:       {prMerge},
			prRegistrationUnconfirmed: {prMerge},
			prVersionUnregistered:     {prMerge},
			prMergeTooLarge:           {prMerge},
			prDescriptionChanged:      {prEdit},
			prNotOpener:               {prEdit},
			prStaleIntent:             {prEdit},
		} {
			want.State = prWriteState{Kind: prStopped, Reason: reason, Unknown: true}
			r.State = map[string]any{"kind": prStopped, "reason": reason, "unknown": true}
			check(r, slices.Contains(commands, want.Command))
		}
	}
}

func TestPRWriteOpen(t *testing.T) {
	a := openToSave()
	a.Description = "Line <1>\r\n"
	r, err := a.record()
	if err != nil || r.PullRequestID != nil || r.Body != `{"title":"Propose a fix","description":"Line \u003c1\u003e\r\n","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}` {
		t.Fatalf("open path or body: %+v, %v", r, err)
	}
	for _, id := range []string{"", `null`, `""`, `"01JF0000000000000000000002"`} {
		if id != "" {
			r.PullRequestID = []byte(id)
		}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodePRWrite(data, storedOperation)
		if id == "" && (err != nil || got != a) || id != "" && !errors.Is(err, errPRRecord) {
			t.Errorf("open with pull request ID %q: %+v, %v", id, got, err)
		}
	}
}

func TestPRWriteEdits(t *testing.T) {
	a := editToSave()
	r, err := a.record()
	if err != nil || r.Body != `{"description":"","description_revision":2}` {
		t.Fatalf("clear description: %q, %v", r.Body, err)
	}
	for _, tc := range []struct{ kind, body string }{
		{prPending, `{"description_revision":2}`},
		{prPending, `{"description":null,"description_revision":2}`},
		{prPending, `{"description":"","description_revision":0}`},
		{prPending, `{"description":"","description_revision":2147483648}`},
		{prPending, `{"description":"","description_revision":2,"version_id":""}`},
		{prStale, r.Body},
	} {
		bad := r
		bad.Body = tc.body
		bad.State = map[string]any{"kind": tc.kind}
		raw, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodePRWrite(raw, storedOperation); !errors.Is(err, errPRRecord) {
			t.Errorf("accepted damaged edit %s: %v", raw, err)
		}
	}

	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	f, err := s.savePRWrite(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.transition(prWriteState{Kind: prStale}, a.Intent); !errors.Is(err, errPRRecord) {
		t.Errorf("allowed replacing a stale edit's intent: %v", err)
	}
	if err := f.close(); err != nil {
		t.Fatal(err)
	}
}

func TestPRWriteStore(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	want := commentToSave()
	p, err := s.savePRWrite(want)
	if err != nil {
		t.Fatal(err)
	}
	busy := func() {
		t.Helper()
		if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("concurrent retry: %v, want directory locked before lookup", err)
		}
		other := commentToSave()
		other.IdempotencyKey = approvePull
		if _, err := s.savePRWrite(other); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("another key: %v, want directory locked", err)
		}
	}
	busy()
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.savePRWrite(want); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("key collision: %v", err)
	}
	load := func() *prWriteFile {
		t.Helper()
		got, f, err := s.loadPRWrite(storedOperation)
		if err != nil || got != want {
			t.Fatalf("saved write did not round trip: %v", err)
		}
		return f
	}
	p = load()
	if err := p.sync(); err != nil {
		t.Fatal(err)
	}
	fresh := strings.Repeat("b", 64)
	if p.transition(prWriteState{Kind: prStale}, fresh) == nil {
		t.Fatal("replaced a pending intent")
	}
	for _, state := range []prWriteState{{Kind: prStale}, {Kind: prPending}, {Kind: prStopped, Reason: prKeyReused, Unknown: true}} {
		want.State = state
		if state.Kind == prPending {
			want.Intent = fresh
		}
		if err := p.transition(state, want.Intent); err != nil {
			t.Fatal(err)
		}
		busy()
		if err := p.close(); err != nil {
			t.Fatal(err)
		}
		p = load()
	}
	if p.transition(prWriteState{Kind: prPending}, fresh) == nil {
		t.Fatal("resumed stopped request")
	}
	if err := p.remove(); err != nil {
		t.Fatal(err)
	}
	busy()
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after cleanup: %v", err)
	}
}

func TestPRWriteOwner(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Simulate different ownership without requiring privileges.
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing ownership information")
	}
	stat.Uid++
	if prOwned(info) {
		t.Error("accepted a different owner")
	}
}

func TestPRWriteUnsafe(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	for _, key := range []string{"", "../" + storedOperation, "8" + storedOperation[1:], strings.ToLower(storedOperation)} {
		a := commentToSave()
		a.IdempotencyKey = key
		if _, err := s.savePRWrite(a); !errors.Is(err, errPRRecord) {
			t.Errorf("save invalid key: %v", err)
		}
		if _, _, err := s.loadPRWrite(key); !errors.Is(err, errPRRecord) {
			t.Errorf("load invalid key: %v", err)
		}
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("invalid key touched the store")
	}
	for name, replace := range map[string]func(string) error{
		"file": func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.WriteFile(path, nil, 0o600)
		},
		"symlink": func(path string) error {
			if err := os.Rename(path, path+".moved"); err != nil {
				return err
			}
			return os.Symlink(path+".moved", path)
		},
		"directory": func(path string) error {
			dir := filepath.Dir(path)
			if err := os.Rename(dir, dir+".moved"); err != nil {
				return err
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
			return os.Link(filepath.Join(dir+".moved", filepath.Base(path)), path)
		},
		"parent mode":    func(path string) error { return os.Chmod(filepath.Dir(filepath.Dir(path)), 0o777) },
		"file mode":      func(path string) error { return os.Chmod(path, 0o640) },
		"directory mode": func(path string) error { return os.Chmod(filepath.Dir(path), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &store{dir: filepath.Join(t.TempDir(), "margit")}
			a := commentToSave()
			p, err := s.savePRWrite(a)
			if err != nil {
				t.Fatal(err)
			}
			if err := replace(p.path); err != nil {
				t.Fatal(err)
			}
			if p.check() == nil || p.sync() == nil || p.transition(prWriteState{Kind: prStale}, a.Intent) == nil || p.remove() == nil {
				t.Fatal("allowed sending, replacement or removal")
			}
			if err := p.close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(p.path); err != nil {
				t.Fatal(err)
			}
			if name == "directory mode" {
				if _, err := s.savePRWrite(a); err == nil || !strings.Contains(err.Error(), "pr-writes") {
					t.Errorf("unsafe directory: %v, want the pr-writes directory named", err)
				}
			}
			if name != "directory" {
				if _, _, err := s.loadPRWrite(storedOperation); err == nil {
					t.Error("loaded unsafe or empty record")
				}
			}
		})
	}
}

func TestPRWriteDamaged(t *testing.T) {
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	a := commentToSave()
	p, err := s.savePRWrite(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{`"format":1`, `"format":2`},
		{`"command":"comment"`, `"command":"open"`},
		{storedOperation, approveVersion},
		{aliceAccount, ""},
		{statusRepo, "bad"},
		{a.Intent, "bad"},
		{a.StorageOrigin, a.ForgeOrigin},
		{a.ForgeOrigin, "http://localhost"},
		{a.ForgeOrigin, "https://FORGE.example"},
		{`"org":"acme"`, `"org":"api"`},
		{`"repo":"app"`, `"repo":"../app"`},
		{`"body":"{`, `"body":" {`},
		{approveVersion, "bad"},
		{a.ParentID, "bad"},
		{`"kind":"pending"`, `"kind":"bad"`},
		{`"kind":"pending"`, `"kind":"pending","unknown":false`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"key_reused"`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"stale_intent","unknown":true`},
		{`"kind":"pending"`, `"kind":"stopped","reason":"bad","unknown":false`},
		{"{", `{"token":"secret",`},
		{"{", `{"format":1,`},
		{"{", strings.Repeat(" ", maxPRWriteBytes) + "{"},
	} {
		damaged := strings.Replace(string(data), change[0], change[1], 1)
		if damaged == string(data) {
			t.Fatalf("missing field %q", change[0])
		}
		if err := os.WriteFile(p.path, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, errPRRecord) {
			t.Errorf("accepted damaged %q: %v", change[0], err)
		}
	}
}

func TestPRWriteSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &store{dir: filepath.Join(t.TempDir(), "margit")}
	a := commentToSave()
	var calls []string
	fail := -1
	failed := errors.New("sync failed")
	syncFile := func(f *os.File) error {
		name := f.Name()
		if strings.HasPrefix(filepath.Base(name), ".pr-write-") {
			name = "file"
		}
		calls = append(calls, name)
		if len(calls) == fail {
			return failed
		}
		return f.Sync()
	}
	fail = 1
	if _, err := s.writePR(a, syncFile); !errors.Is(err, failed) {
		t.Fatalf("save: %v", err)
	}
	if _, _, err := s.loadPRWrite(storedOperation); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("published unsynced file")
	}
	calls = nil
	fail = -1
	p, err := s.writePR(a, syncFile)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"file", filepath.Dir(p.path), s.dir, filepath.Dir(s.dir)}) {
		t.Fatalf("sync order: %v", calls)
	}
	for _, fail = range []int{1, 2} {
		calls = nil
		if err := p.transition(prWriteState{Kind: prStale}, a.Intent); !errors.Is(err, failed) {
			t.Fatalf("transition: %v", err)
		}
		if err := p.close(); err != nil {
			t.Fatal(err)
		}
		// Directory sync can fail after the replacement is visible.
		if fail == 2 {
			a.State.Kind = prStale
		}
		var got savedPRWrite
		got, p, err = s.loadPRWrite(storedOperation)
		if err != nil || got != a {
			t.Fatalf("after failure at %d: %v", fail, err)
		}
		p.syncFile = syncFile
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
}

// Exit with the directory locked, either side of the link or rename.
func TestPRWriteCrash(t *testing.T) {
	a := mergeToSave()
	fresh := strings.Repeat("b", 64)
	transitions := map[string]prWriteState{
		"stale":   {Kind: prStale},
		"replace": {Kind: prPending},
		"cancel":  {Kind: prStopped, Reason: prMergeCanceled},
		"blocked": {Kind: prStopped, Reason: prOtherMergePending, Unknown: true},
	}
	if step := os.Getenv("MARGIT_TEST_PR_CRASH"); step != "" {
		s := &store{dir: filepath.Join(os.Getenv("MARGIT_TEST_PR_DIR"), "margit")}
		crash := func(f *os.File) error {
			if strings.HasPrefix(filepath.Base(f.Name()), ".pr-write-") {
				if err := f.Sync(); err != nil {
					return err
				}
				if strings.HasSuffix(step, "after") {
					return nil
				}
			} else if filepath.Base(f.Name()) != "pr-writes" {
				return f.Sync()
			}
			os.Exit(42) //nolint:forbidigo,revive // Simulate process death without cleanup.
			return nil
		}
		if strings.HasPrefix(step, "publish") {
			_, err := s.writePR(a, crash)
			t.Fatalf("no publication crash: %v", err)
		}
		current, p, err := s.loadPRWrite(storedOperation)
		if err != nil {
			t.Fatal(err)
		}
		p.syncFile = crash
		action, _, _ := strings.Cut(step, "-")
		intent := current.Intent
		if action == "replace" {
			intent = fresh
		}
		t.Fatalf("no transition crash: %v", p.transition(transitions[action], intent))
	}

	for _, actions := range [][]string{{"publish", "stale", "replace", "cancel"}, {"publish", "blocked"}} {
		root := t.TempDir()
		s := &store{dir: filepath.Join(root, "margit")}
		want := a
		for _, action := range actions {
			for _, side := range []string{"before", "after"} {
				step := action + "-" + side
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPRWriteCrash$")
				cmd.Env = append(os.Environ(), "MARGIT_TEST_PR_CRASH="+step, "MARGIT_TEST_PR_DIR="+root)
				if out, err := cmd.CombinedOutput(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 42 {
					t.Fatalf("%s: %v %s", step, err, out)
				}
				got, p, err := s.loadPRWrite(storedOperation)
				if step == "publish-before" {
					if !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("early publication: %v", err)
					}
					continue
				}
				if side == "after" && action != "publish" {
					want.State = transitions[action]
					if action == "replace" {
						want.Intent = fresh
					}
				}
				if err != nil || got != want {
					t.Fatalf("%s: recovered wrong request, intent or state: %v", step, err)
				}
				if err := p.close(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func FuzzPRWriteRecord(f *testing.F) {
	for _, a := range writesToSave() {
		for _, state := range []prWriteState{{Kind: prPending}, {Kind: prStale}, {Kind: prStopped, Reason: prStaleIntent}} {
			if a.Command == prEdit && state.Kind == prStale {
				continue
			}
			a.State = state
			record, err := a.record()
			if err != nil {
				f.Fatal(err)
			}
			data, err := json.Marshal(record)
			if err != nil {
				f.Fatal(err)
			}
			f.Add(data)
		}
	}
	f.Add([]byte(`{"state":{"kind":"stopped"}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := decodePRWrite(data, storedOperation)
		if err != nil {
			return
		}
		if got.IdempotencyKey != storedOperation || got.ForgeOrigin == got.StorageOrigin {
			t.Error("accepted a different key or equal origins")
		}
		switch got.Command {
		case prOpen:
			if got.PullRequestID != "" {
				t.Fatal("accepted a pull request ID on open")
			}
			_, err = client.CheckOpen(got.Org, got.Repo, got.openRequest())
		case prRefresh:
			_, err = client.CheckRefresh(got.Org, got.Repo, got.refreshRequest())
		case prMerge:
			_, err = client.CheckMerge(got.Org, got.Repo, got.mergeRequest())
		case prClose:
			_, err = client.CheckClose(got.Org, got.Repo, got.closeRequest())
		case prEdit:
			if got.State.Kind == prStale {
				t.Fatal("accepted a retryable stale edit")
			}
			_, err = client.CheckEdit(got.Org, got.Repo, got.editRequest())
		case prComment:
			_, err = client.CheckComment(got.Org, got.Repo, got.comment())
		case prAssign, prUnassign:
			_, err = client.CheckAssignment(got.Org, got.Repo, got.assignment(), got.Command == prUnassign)
		default:
			t.Fatal("accepted an unknown route")
		}
		if err != nil {
			t.Error("accepted an invalid request")
		}
	})
}
