package smarthttp_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/gitssh"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const sshTopic = "refs/heads/topic"

func sshGit(action authz.Action, input string, out io.Writer) gitssh.Command {
	return gitssh.Command{
		Action: action, Org: "acme", Repo: "widgets",
		Principal: authn.Principal{Subject: authn.HumanSubject("https://idp.example.com", "alice"), TokenID: "01JF000000000000000000000A"},
		AccountID: "01JF000000000000000000000B",
		Stdin:     strings.NewReader(input), Stdout: out, Abort: func() {},
	}
}

func sshCreate(oid string) string {
	return pkt(strings.Repeat("0", 40)+" "+oid+" "+sshTopic+"\x00report-status side-band-64k") + "0000" + string(emptyPack())
}

func (e *env) sshDirs(want int) {
	e.t.Helper()
	if got, err := filepath.Glob(filepath.Join(e.lastRun, "ssh-*")); err != nil || len(got) != want {
		e.t.Fatalf("private directories %v, %v, want %d", got, err, want)
	}
}

func TestSSHAccess(t *testing.T) {
	for _, action := range []authz.Action{authz.Read, authz.Write} {
		e := newEnv(t, allow)
		public, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, e.snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		if err != nil {
			t.Fatal(err)
		}
		a := allow
		a.store = &afterRead{Getter: e.s, fn: func() {
			if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, public, margitv1.Visibility_VISIBILITY_PRIVATE); err != nil {
				t.Fatal(err)
			}
		}}
		var out bytes.Buffer
		cmd := sshGit(action, "0000", &out)
		var log lockedBuffer
		a.log = slog.New(slog.NewTextHandler(&log, nil))
		unavailable := errors.New("authorizer unavailable\nsecret-host")
		a.authz = authz.Func(func(_ context.Context, p authn.Principal, accountID string, act authz.Action, r authz.Resource) (bool, error) {
			id := e.id
			if r.Repo == "missing" {
				id = ""
			}
			if act != action || p.Subject != cmd.Principal.Subject || accountID != cmd.AccountID || r.Org != cmd.Org || r.Repo != cmd.Repo || r.RepoID != id {
				t.Errorf("check %v %q %v %v", p, accountID, act, r)
			}
			if r.Repo == "missing" {
				return false, unavailable
			}
			return r.Public, nil
		})
		e.serve(a)
		if err := e.ssh(t.Context(), cmd); err == nil || out.Len() != 0 {
			t.Fatalf("turned private = %v, output %q", err, out.Bytes())
		}
		cmd.Repo = "missing"
		if err := e.ssh(t.Context(), cmd); !errors.Is(err, unavailable) || out.Len() != 0 {
			t.Fatalf("missing = %v, output %q", err, out.Bytes())
		}
		if got := log.String(); !strings.Contains(got, "step=authorize") || strings.Contains(got, "secret-host") {
			t.Fatalf("authorization log = %q", got)
		}
		e.sshDirs(0)
	}
}

func TestSSHLookup(t *testing.T) {
	var log lockedBuffer
	a := allow
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	e := newEnv(t, a)
	cmd := sshGit(authz.Read, "0000", io.Discard)
	cmd.Repo = "missing"
	if err := e.ssh(t.Context(), cmd); err == nil || strings.Contains(log.String(), "level=ERROR") {
		t.Fatalf("unknown repository = %v, log %q", err, log.String())
	}
	cmd.Repo = "widgets"
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
	if err := e.ssh(t.Context(), cmd); err == nil || !strings.Contains(log.String(), "step=lookup") {
		t.Fatalf("missing manifest = %v, log %q", err, log.String())
	}
}

func TestSSHPush(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	oid := e.commit()
	var out bytes.Buffer
	cmd := sshGit(authz.Write, sshCreate(oid), &out)

	// Only admission uses this authorizer.
	var admitted atomic.Int32
	a.admit = policy.New(authz.Func(func(_ context.Context, _ authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		admitted.Add(1)
		want := authz.Resource{Org: "acme", Repo: "widgets", RepoID: e.id}
		if accountID != cmd.AccountID || act != authz.Write || res != want {
			t.Errorf("admission checked account %q, action %d on %+v, want %q and Write on %+v", accountID, act, res, cmd.AccountID, want)
		}
		return true, nil
	}))
	e.serve(a)
	if err := e.ssh(t.Context(), cmd); err != nil || !strings.Contains(out.String(), "ok "+sshTopic) || e.refs()[sshTopic] != oid || admitted.Load() != 1 {
		t.Fatalf("push = %v, %q, refs %v after %d checks by admission", err, out.Bytes(), e.refs(), admitted.Load())
	}
	snap, err := manifest.Read(t.Context(), e.s, e.id)
	if err != nil {
		t.Fatal(err)
	}
	entries := snap.Manifest.GetEntries()
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), e.id, entries[len(entries)-1])
	if err != nil || entry.GetRequestId() != "" || entry.GetActorAccountId() != cmd.AccountID || entry.GetActor() != cmd.Principal.Subject || entry.GetActorTokenId() != cmd.Principal.TokenID {
		t.Fatalf("push actor %v, %v", entry, err)
	}

	// A delete and create beneath it would fail after the hook in an atomic
	// ref transaction. The hook must see the capability and refuse first.
	out.Reset()
	zero := strings.Repeat("0", 40)
	swap := pkt(oid+" "+zero+" "+sshTopic+"\x00report-status side-band-64k atomic") +
		pkt(zero+" "+oid+" "+sshTopic+"/child") + "0000" + string(emptyPack())
	cmd.Stdin = strings.NewReader(swap)
	if err := e.ssh(t.Context(), cmd); err != nil || !strings.Contains(out.String(), "margit: push refused") || e.refs()[sshTopic] != oid {
		t.Fatalf("atomic swap = %v, %q, refs %v", err, out.Bytes(), e.refs())
	}
	a.recorded.pushes(t, map[string]uint64{"committed": 1, "denied": 1})

	out.Reset()
	cmd = sshGit(authz.Read, lsRefs, &out)
	cmd.Protocol = "version=2"
	if err := e.ssh(t.Context(), cmd); err != nil || !strings.HasPrefix(out.String(), "000eversion 2\n") || !strings.Contains(out.String(), oid+" "+sshTopic) {
		t.Fatalf("fetch = %v, %q", err, out.Bytes())
	}
	a.recorded.fetched(t, "fetch", "ok", 1)
	e.sshDirs(0)
}

// holdSSH waits for Git's advertisement but withholds client input.
func (e *env) holdSSH(action authz.Action) func(string) string {
	e.t.Helper()
	_, send := e.startSSH(action)
	return send
}

func (e *env) startSSH(action authz.Action) (string, func(string) string) {
	e.t.Helper()
	r, w := io.Pipe()
	e.t.Cleanup(func() { _ = w.Close() })
	var out lockedBuffer
	cmd := sshGit(action, "", &out)
	cmd.Stdin = r
	done := make(chan error, 1)
	go func() {
		err := e.ssh(e.t.Context(), cmd)
		_ = r.Close()
		done <- err
	}()
	waitFor(e.t, func() bool { return strings.HasSuffix(out.String(), "0000") || len(done) != 0 })
	e.sshDirs(1)
	return out.String(), func(input string) string {
		e.t.Helper()
		_, _ = io.WriteString(w, input)
		_ = w.Close()
		if err := <-done; err != nil {
			e.t.Fatalf("SSH command: %v, %q", err, out.String())
		}
		e.sshDirs(0)
		return out.String()
	}
}

func TestSSHPushGuard(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	before := e.commit()
	send := e.holdSSH(authz.Write)
	// A slow upload leaves the HTTP cache unlocked, but holds the shared
	// repository turn. A write on another pod can still advance main.
	git(t, "", "ls-remote", e.url+"/acme/widgets")
	defer smarthttp.SetPushWait(50 * time.Millisecond)()
	resp, _ := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", http.Header{"Content-Type": {pushType}}, strings.NewReader("0000"))
	if resp.StatusCode != http.StatusTooManyRequests || a.recorded.wait.Count("push_turn", "timeout") != 1 {
		t.Fatalf("HTTP push while SSH holds the turn = %d", resp.StatusCode)
	}
	after := e.commit()
	if out := send(sshCreate(before)); !strings.Contains(out, "the repository changed") {
		t.Fatalf("push on stale snapshot = %q", out)
	}
	send = e.holdSSH(authz.Write)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(errors.New("store down"))})
	if out := send(sshCreate(after)); !strings.Contains(out, "the push failed") {
		t.Fatalf("push without snapshot check = %q", out)
	}
	if got := e.refs(); len(got) != 1 || got["refs/heads/main"] != after {
		t.Fatalf("refs after refused pushes = %v", got)
	}
	a.recorded.pushes(t, map[string]uint64{"busy": 1, "conflict": 1, "error": 1})
}

func TestSSHPushSlot(t *testing.T) {
	defer smarthttp.SetPushWait(50 * time.Millisecond)()
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	if _, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "gadgets", nil); err != nil {
		t.Fatal(err)
	}
	finish := e.hold(nil)
	var out bytes.Buffer
	cmd := sshGit(authz.Write, "0000", &out)
	cmd.Repo = "gadgets"
	if err := e.ssh(t.Context(), cmd); err == nil || out.Len() != 0 || a.recorded.wait.Count("push_slot", "timeout") != 1 {
		t.Fatalf("SSH push while HTTP holds the slot = %v, %q", err, out.Bytes())
	}
	e.sshDirs(0)
	finish()
	a.recorded.pushes(t, map[string]uint64{"busy": 1})
}

type disconnectOnRead struct{ cancel context.CancelFunc }

func (r disconnectOnRead) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.EOF
}

func TestSSHPushEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for _, tc := range []struct {
		result string
		ctx    context.Context
		input  io.Reader
	}{
		{"error", t.Context(), strings.NewReader("0010private")},
		{"canceled", ctx, io.MultiReader(strings.NewReader("00"), disconnectOnRead{cancel})},
		// EOF in the same read as a complete invalid header is still a refusal.
		{"rejected", t.Context(), iotest.DataErrReader(strings.NewReader("oops"))},
	} {
		t.Run(tc.result, func(t *testing.T) {
			var log lockedBuffer
			a := allow
			a.recorded = newRecorded()
			a.log = slog.New(slog.NewTextHandler(&log, nil))
			e := newEnv(t, a)
			cmd := sshGit(authz.Write, "", io.Discard)
			cmd.Stdin = tc.input
			if err := e.ssh(tc.ctx, cmd); err == nil {
				t.Fatal("accepted incomplete or malformed push")
			}
			if a.recorded.push.Count(tc.result) != 1 {
				t.Errorf("missing push result %q", tc.result)
			}
			got := log.String()
			wantLog := tc.result == "error"
			if strings.Contains(got, "private") || strings.Contains(got, "SSH command failed") != wantLog || strings.Contains(got, "unexpected EOF") != wantLog {
				t.Errorf("unexpected log: %s", got)
			}
		})
	}
}

func TestSSHInputRejected(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	for _, action := range []authz.Action{authz.Read, authz.Write} {
		ctx, cancel := context.WithCancel(t.Context())
		cmd := sshGit(action, "", io.Discard)
		cmd.Stdin, cmd.Abort = iotest.ErrReader(gitssh.ErrInputTooLarge), cancel
		err := e.ssh(ctx, cmd)
		cancel()
		if !errors.Is(err, gitssh.ErrInputTooLarge) {
			t.Fatalf("input error = %v", err)
		}
	}
	a.recorded.pushes(t, map[string]uint64{"rejected": 1})
	a.recorded.fetched(t, "fetch", "rejected", 1)
	e.sshDirs(0)
}

func TestSSHReadSlots(t *testing.T) {
	var log lockedBuffer
	a := allow
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	a.reads = make(chan struct{}, 1)
	a.recorded = newRecorded()
	e := newEnv(t, a)
	e.commit()
	finish := e.holdSSH(authz.Read)
	defer smarthttp.SetReadWait(50 * time.Millisecond)()
	cmd := sshGit(authz.Read, "0000", io.Discard)
	if err := e.ssh(t.Context(), cmd); err == nil || len(a.reads) != 1 || a.recorded.wait.Count("read_slot", "timeout") != 0 {
		t.Fatalf("second fetch should time out before the shared slot, got %v", err)
	}
	e.sshDirs(1)
	finish("0000")

	a.reads <- struct{}{}
	if err := e.ssh(t.Context(), cmd); err == nil || a.recorded.wait.Count("read_slot", "timeout") != 1 {
		t.Fatalf("fetch with occupied read slot = %v", err)
	}
	<-a.reads
	if got := log.String(); strings.Count(got, "level=WARN") != 2 || !strings.Contains(got, "no free private directory") || !strings.Contains(got, "no free read slot") {
		t.Fatalf("busy fetch log = %q", got)
	}
	e.sshDirs(0)
}

// Fail only the report, after the advertisement and the CAS.
type loseReport struct{}

func (loseReport) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("ok "+sshTopic)) {
		return 0, io.ErrClosedPipe
	}
	return len(b), nil
}

func TestSSHRetryLostReply(t *testing.T) {
	e := newEnv(t, allow)
	oid := e.commit()
	const marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, marker)
	e.w = e.w.WithReviewMarkers(map[string]string{e.id: marker})
	other := work(t, e.serve(allow)+"/acme/widgets")
	theirs := commitFile(t, other, "b", []byte("b"))

	// Race after the snapshot check. Review needs the other pod's new
	// pack to retry, and only the private cache holds the right lock.
	a := allow
	a.recorded = newRecorded()
	a.retries = metrics.NewRegistry().Counter("retries_total", "Retries.")
	rec, next := tracingtest.Collector(t)
	a.tracing = rec
	raced := false
	a.admit = admitFunc(func(context.Context, *margitv1.AdmissionRequest) error {
		if raced {
			return nil
		}
		raced = true
		_, err := gitErr(t, other, "push", "-q", "origin", "HEAD:refs/heads/theirs")
		return err
	})
	e.serve(a)
	err := e.ssh(t.Context(), sshGit(authz.Write, sshCreate(oid), loseReport{}))
	if !errors.Is(err, io.ErrClosedPipe) || a.retries.Value() != 1 {
		t.Fatalf("push = %v, retries %v", err, a.retries.Value())
	}
	if got := e.refs(); got[sshTopic] != oid || got["refs/heads/theirs"] != theirs {
		t.Fatalf("refs after failed reply = %v", got)
	}
	a.recorded.pushes(t, map[string]uint64{"committed": 1})
	e.checkTrace(next(), "push", "committed", true, map[string]int{"manifest.cas": 2, "queue.push_slot": 1})
	e.sshDirs(0)
}

func TestSSHGitFailure(t *testing.T) {
	var log lockedBuffer
	a := fakeGitAccess(t)
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	e := newEnv(t, a)
	fakeGit(t, "echo untrusted >&2\nexit 1\n")
	var out bytes.Buffer
	err := e.ssh(t.Context(), sshGit(authz.Read, "0000", &out))
	if err == nil || !strings.Contains(err.Error(), "untrusted") || out.Len() != 0 {
		t.Fatalf("failed Git command = %v, output %q", err, out.Bytes())
	}
	if got := log.String(); !strings.Contains(got, "step=upload-pack") || !strings.Contains(got, "exit status 1") || strings.Contains(got, "untrusted") {
		t.Fatalf("Git failure log = %q", got)
	}
}

func TestSSHMissingHook(t *testing.T) {
	var log lockedBuffer
	a := allow
	a.log = slog.New(slog.NewTextHandler(&log, nil))
	e := newEnv(t, a)
	oid := e.commit()
	if err := os.Remove(filepath.Join(e.run, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := e.ssh(t.Context(), sshGit(authz.Write, sshCreate(oid), &out))
	if err == nil || !strings.HasSuffix(out.String(), "0000") || strings.Contains(out.String(), sshTopic) || e.refs()[sshTopic] != "" {
		t.Fatalf("push without hook = %v, %q, refs %v", err, out.Bytes(), e.refs())
	}
	if got := log.String(); !strings.Contains(got, e.id) || strings.Count(got, "without calling the pre-receive hook") != 1 {
		t.Fatalf("missing hook log = %q", got)
	}

	// An unpack error skips the hook too, but Git moved no refs. Send the
	// failure report so the client knows why the push failed.
	out.Reset()
	bad := strings.TrimSuffix(sshCreate(oid), string(emptyPack())) + "not a pack"
	err = e.ssh(t.Context(), sshGit(authz.Write, bad, &out))
	if err != nil || !strings.Contains(out.String(), "ng "+sshTopic) || e.refs()[sshTopic] != "" {
		t.Fatalf("unpack error = %v, %q, refs %v", err, out.Bytes(), e.refs())
	}
	e.sshDirs(0)
}

func TestSSHWithoutSpoolDir(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewWithSSH would use the system temporary directory")
		}
	}()
	smarthttp.NewWithSSH(smarthttp.Config{MaxPushes: 1, ReadSlots: make(chan struct{}, 1)}, fake.New(nil))
}
