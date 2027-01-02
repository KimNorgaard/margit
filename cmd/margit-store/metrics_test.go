package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// metricWorkloads are the values of the workload label.
var metricWorkloads = []metrics.Workload{
	metrics.WorkloadPush, metrics.WorkloadFetch, metrics.WorkloadCheckReport,
	metrics.WorkloadWebhooks, metrics.WorkloadMaintenance, metrics.WorkloadOther,
}

// Every call counts once under its operation and workload, whether it succeeds or not.
func TestCountingStore(t *testing.T) {
	ops := metrics.NewRegistry().Counter("ops", "Ops.", "operation", "workload")
	s := newCountingStore(fake.New(nil), ops)
	for i, w := range metricWorkloads {
		ctx := metrics.WithWorkload(t.Context(), w)
		for range i + 1 {
			if _, err := s.Put(ctx, "k", strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ctx, "missing", ""); err == nil {
				t.Fatal("Get of a missing key succeeded")
			}
			for _, err := range s.List(ctx, "k", "") {
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, err := range s.ListAfter(ctx, "", "j") {
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Delete(ctx, "k"); err != nil {
				t.Fatal(err)
			}
		}
		n := float64(i + 1)
		for op, want := range map[string]float64{"get": n, "put": n, "list": 2 * n, "delete": n} {
			if got := ops.Value(op, string(w)); got != want {
				t.Errorf("%v of %s for %s, want %v", got, op, w, want)
			}
		}
	}
}

// metricsPod serves acme/widgets over a fake store with the metrics of serve.
type metricsPod struct {
	reg     *metrics.Registry
	st      countingStore
	m       serveMetrics
	c       config
	guard   *wal.Guard
	compact *compact.Compactor
	url     string
}

const (
	metricsCI     = "serviceaccount:hidden-ci"
	metricsSecret = "hidden-secret"
)

type metricsAuthn struct{}

func (metricsAuthn) Authenticate(*http.Request) (authn.Principal, string, error) {
	return authn.Principal{Subject: metricsCI, TokenID: "01JF0000000000000000000011"}, "", nil
}

func newMetricsPod(t *testing.T) *metricsPod {
	t.Helper()
	c := reviewGCConfig(t, "initial-"+markerULID)
	signer, _, _, dir, err := loadLocal(c)
	if err != nil {
		t.Fatal(err)
	}
	bucket := fake.New(time.Now)
	if _, err := signing.Publish(t.Context(), bucket, signer.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	p := &metricsPod{reg: metrics.NewRegistry(), c: c}
	p.m = newServeMetrics(p.reg)
	p.st = newCountingStore(bucket, p.m.storeOps)
	log := slog.New(slog.DiscardHandler)
	guard, w := newWAL(p.st, signer, c, p.reg, log)
	w, p.guard = w.WithMetrics(p.m.publish, p.m.cas), guard
	if _, err := w.Create(t.Context(), wal.Actor{}, markerRepo, "acme", "widgets", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	claim, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: markerRepo})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bucket.Put(t.Context(), names.Key("acme", "widgets"), bytes.NewReader(claim), int64(len(claim)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, bucket, signer, markerRepo, "initial-"+markerULID)

	// The path of the hook's socket can have at most 104 bytes on macOS.
	run, err := os.MkdirTemp("", "margit-run-") //nolint:usetesting // t.TempDir holds the test's name, which makes the path too long.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	hooks, git, err := startGit(t.Context(), run, c.git, p.m.git, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hooks.Close() })
	p.compact = compact.New(p.st, git, run, time.Now).WithMetrics(p.m.cas)
	repos := cache.New(dir, p.st, guard, cacheOptions(0, p.reg, log))
	allow := authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
		return true, nil
	})
	reads := make(chan struct{}, 4)
	gitHTTP := smarthttp.New(p.m.gitHTTP(smarthttp.Config{
		Guard: guard, Names: names.NewCache(p.st), Refs: policy.RefChecker{}, Cache: repos, WAL: w, Hooks: hooks, Git: git, SpoolDir: run,
		Authn: metricsAuthn{}, Authz: allow, Admit: policy.New(allow), Log: log, MaxPushes: 1, ReadSlots: reads,
	}))
	api := storageapi.New(storageapi.Config{
		Store: p.st, Guard: guard, Names: names.NewCache(p.st), Cache: repos, Git: git, WAL: w, Audit: audit.NewWriter(p.st, signer, time.Now),
		Authn: metricsAuthn{}, Authz: allow, Log: log, ReadSlots: reads, ReadQueue: p.m.reads, DecisionSeconds: p.m.decisions,
	})
	srv := httptest.NewServer(requestid.Middleware(withAPI(gitHTTP, api)))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *metricsPod) scrape(t *testing.T) string {
	t.Helper()
	var b bytes.Buffer
	if _, err := p.reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func metricsGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// storeCalls returns the calls for w.
func (p *metricsPod) storeCalls(w metrics.Workload) (n float64) {
	for _, op := range []string{"get", "put", "list", "delete"} {
		n += p.m.storeOps.Value(op, string(w))
	}
	return n
}

// A pod that pushed, fetched, took a check report, swept webhooks and ran maintenance
// has every workload in its metrics, and no name, ID, subject, key or secret of them.
func TestMetricsOutput(t *testing.T) {
	p := newMetricsPod(t)
	work := t.TempDir()
	metricsGit(t, work, "init", "-q", "-b", "hidden-branch")
	metricsGit(t, work, "commit", "-q", "--allow-empty", "-m", "a")
	metricsGit(t, work, "push", "-q", p.url+"/acme/widgets", "hidden-branch", "hidden-branch:main")
	metricsGit(t, "", "clone", "-q", p.url+"/acme/widgets", filepath.Join(t.TempDir(), "c"))
	commit := metricsGit(t, work, "rev-parse", "HEAD")

	after := uint64(0)
	target := "https://ci.example/" + metricsSecret
	body, err := json.Marshal(storageapiv1.CheckReport{
		RepositoryId: markerRepo, Marker: "initial-" + markerULID, Commit: commit, Context: "hidden/build", State: "pending",
		Id: markerULID, After: &after, TargetUrl: &target,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.url+"/-/api/v1/repos/acme/widgets/review/checks", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("check report = %d: %s", resp.StatusCode, answer)
	}

	log := slog.New(slog.DiscardHandler)
	c := p.c
	c.webhooks = []eventbridge.Webhook{{Name: "tekton"}}
	_, stopBridge := startBridge(t.Context(), p.st, c, p.reg, log)
	stopMaintenance := startMaintenance(t.Context(), newMaintainer(p.st, p.compact, c, p.guard, p.reg, log, nil))
	for deadline := time.Now().Add(20 * time.Second); p.storeCalls(metrics.WorkloadWebhooks) == 0 || p.storeCalls(metrics.WorkloadMaintenance) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the webhook sweep or maintenance sent no store request")
		}
	}
	stopBridge()
	stopMaintenance()

	out := p.scrape(t)
	for _, w := range metricWorkloads {
		if p.storeCalls(w) == 0 {
			t.Errorf("no store call for %s", w)
		}
	}
	for _, want := range []string{
		`margit_push_duration_seconds_count{result="committed"} 1`,
		`margit_fetch_duration_seconds_count{request="fetch",result="ok"} 1`,
		`margit_queue_wait_seconds_count{queue="push_turn",result="acquired"}`,
		`margit_queue_wait_seconds_count{queue="push_slot",result="acquired"}`,
		`margit_queue_wait_seconds_count{queue="read_slot",result="acquired"}`,
		`margit_queue_depth{queue="push_turn"} 0`,
		`margit_queue_depth{queue="push_slot"} 0`,
		`margit_queue_depth{queue="read_slot"} 0`,
		`margit_cache_lock_wait_seconds_count{mode="exclusive",result="acquired"}`,
		`margit_cache_lock_hold_seconds_count{mode="shared"}`,
		`margit_cache_reconcile_duration_seconds_count{result="updated"}`,
		`margit_git_process_duration_seconds_count{command="receive-pack"}`,
		`margit_wal_publish_duration_seconds_count{result="committed"}`,
		`margit_manifest_cas_attempts_total{operation="push",result="committed"} 1`,
		`margit_manifest_cas_attempts_total{operation="check_report",result="committed"} 1`,
		`margit_manifest_cas_attempts_total{operation="compaction",result="conflict"} 0`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	for _, hidden := range []string{"acme", "widgets", markerRepo, markerULID, "hidden", "ci.example", commit, "http:", "https:", "repos/", "/tmp", "margit-run-"} {
		if strings.Contains(out, hidden) {
			t.Errorf("metrics hold %q", hidden)
		}
	}

	// Every label value of this pod
	// is a short word, a bucket bound or a git command, so a path or an ID stands out.
	for _, m := range regexp.MustCompile(`="([^"]*)"`).FindAllStringSubmatch(out, -1) {
		if !regexp.MustCompile(`^([a-z_-]{1,20}|[0-9.]+|\+Inf)$`).MatchString(m[1]) {
			t.Errorf("label value %q", m[1])
		}
	}

	before := p.storeCalls(metrics.WorkloadOther)
	p.scrape(t)
	if n := p.storeCalls(metrics.WorkloadOther); n != before {
		t.Errorf("a scrape sent %v store calls", n-before)
	}
	if t.Failed() {
		t.Log(out)
	}
}
