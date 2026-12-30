package main

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestAutomaticVersionsFlag(t *testing.T) {
	t.Setenv("PGSERVICE", "")

	// Nothing listens at the issuer, so a forge that accepts the flags fails too.
	args := authArgs(t, "https://127.0.0.1:1")
	args["storage-url"] = "https://git.example.com"
	args["database-dsn-file"] = writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")
	withAPI := append(flags(args), "-reviewer-secret-file="+writeFile(t, keyText(4)))
	credential := "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5))
	const needsCredential = "-automatic-versions needs -forge-credential-file\n"
	for name, tt := range map[string]struct {
		args []string
		want string // of a usage error
	}{
		"without the API":        {flags(args), needsCredential},
		"without the credential": {withAPI, needsCredential},
		"credential without API": {append(flags(args), credential), "-forge-credential-file needs -reviewer-secret-file\n"},
		"with the credential":    {append(slices.Clone(withAPI), credential), ""},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			err := run(t.Context(), append([]string{"serve", "-automatic-versions"}, tt.args...), io.Discard, &out)
			if err == nil || errors.Is(err, errUsage) != (tt.want != "") {
				t.Fatalf("got %v, want a usage error %v", err, tt.want != "")
			}
			if !strings.HasPrefix(out.String(), tt.want) {
				t.Errorf("got %q, want %q", out.String(), tt.want)
			}
		})
	}
}

// The first round starts at once, and each later one 30 seconds after the end of the one
// before it, whether that succeeded, failed or panicked.
func TestPollRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		begin := time.Now()
		var starts []time.Duration
		var out strings.Builder
		pollRounds(ctx, slog.New(slog.NewJSONHandler(&out, nil)), func(ctx context.Context) error {
			starts = append(starts, time.Since(begin))
			switch len(starts) {
			case 1:
				time.Sleep(time.Minute)
				return errors.New("fixed text")
			case 2:
				panic("sentinel")
			case 3:
				return nil
			default:
				// The error of a round that was stopped isn't logged.
				cancel()
				return ctx.Err()
			}
		})
		if want := []time.Duration{0, 90 * time.Second, 2 * time.Minute, 150 * time.Second}; !slices.Equal(starts, want) {
			t.Errorf("rounds started after %v, want %v", starts, want)
		}
		if took := time.Since(begin); took != 150*time.Second {
			t.Errorf("returned after %s, want no wait after the cancellation", took)
		}
		log := out.String()
		if strings.Count(log, `"level":"WARN"`) != 2 || !strings.Contains(log, "fixed text") || !strings.Contains(log, errAutomaticPanicked.Error()) ||
			strings.Count(log, `"level":"ERROR"`) != 1 || strings.Contains(log, "sentinel") {
			t.Errorf("want the failure and the panic without its value in the log:\n%s", log)
		}
	})
}

func TestPollRoundsStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		rounds, done := 0, make(chan struct{})
		go func() {
			defer close(done)
			pollRounds(ctx, slog.New(slog.DiscardHandler), func(context.Context) error {
				rounds++
				return nil
			})
		}()
		time.Sleep(time.Second)
		stopping := time.Now()
		cancel()
		<-done
		if took := time.Since(stopping); took != 0 || rounds != 1 {
			t.Errorf("stopped after %s and %d rounds, want no wait and 1 round", took, rounds)
		}
		pollRounds(ctx, slog.New(slog.DiscardHandler), func(context.Context) error {
			t.Error("a round started after the cancellation")
			return nil
		})
	})
}

// lineWriter passes on each line of a log.
type lineWriter chan string

func (w lineWriter) Write(b []byte) (int, error) {
	w <- string(b)
	return len(b), nil
}

// An outage of the database is logged without the text of its error.
func TestAutomaticVersionsDatabaseError(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	store, err := openProfiles(profileConfig{dsnFile: listenDatabase(t, refuseSignIn)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.db.Close() }()
	lines := make(lineWriter, 10)
	storage := client.New("https://git.example.com", nil, nil)
	stop := pullConfig{automaticVersions: true}.startAutomaticVersions(t.Context(), store, storage, "forge:"+keyText(5), slog.New(slog.NewJSONHandler(lines, nil)))
	defer stop()
	select {
	case line := <-lines:
		if !strings.Contains(line, "poll for automatic versions") || !strings.Contains(line, "2 pages or requests failed") {
			t.Errorf("got %s, want both failed lists", line)
		}
		wantNoSecrets(t, line)
	case <-time.After(10 * time.Second):
		t.Fatal("no failure in the log")
	}
}

// The poll starts only with its flag, so a forge that already registers needs no new
// grant. It doesn't outlive serve.
func TestServeAutomaticVersionsLifecycle(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	start := func(dsnFile string, extra ...string) (base string, stop func() string) {
		t.Helper()
		return startForge(t, slices.Concat(flags(authArgs(t, p.URL)), []string{
			"-storage-url=https://git.example.com", "-database-dsn-file=" + dsnFile,
			"-reviewer-secret-file=" + writeFile(t, keyText(4)), "-forge-credential-file=" + writeFile(t, "forge:"+keyText(5)),
		}, extra))
	}
	_, stopOff := start(listenDatabase(t, func(conn net.Conn) {
		_ = conn.Close()
		t.Error("a forge without the flag connected to the database")
	}))

	// This server never answers. The copy ends when the forge closes the connection.
	connected, closed := make(chan struct{}, 1), make(chan struct{}, 1)
	base, stopHung := start(listenDatabase(t, func(conn net.Conn) {
		connected <- struct{}{}
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		closed <- struct{}{}
	}), "-automatic-versions")
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("the poll never read the open versions")
	}
	if status, _ := getPage(t, base, "/-/unknown", &http.Cookie{Name: "other", Value: "x"}); status != http.StatusNotFound {
		t.Errorf("during a round: status %d, want 404", status)
	}
	stopping := time.Now()
	hung := stopHung()
	if took := time.Since(stopping); took > 5*time.Second {
		t.Errorf("serve took %s to stop during a round", took)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("the connection is open after serve returned")
	}
	for _, log := range []string{hung, stopOff()} {
		wantNoSecrets(t, log)
	}
}

// movingStorage reports that the source of every version but its own automatic ones has
// moved, and registers automatic versions. Everything else goes to rest.
type movingStorage struct {
	t    *testing.T
	rest http.Handler

	// The first question gets no answer. asked is closed when it arrives.
	asked chan struct{}

	mu        sync.Mutex
	questions int
	sends     []map[string]any
}

func (s *movingStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const review = "/-/api/v1/repos/acme/app/review/"
	moved := r.URL.Path == review+"moved-versions"
	pr, registers := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, review+"pull-requests/"), "/automatic-versions")
	if !moved && !registers {
		s.rest.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost || r.Header.Values("Authorization") != nil || r.Header.Get("Margit-Forge-Client") != "forge:"+keyText(5) {
		s.t.Errorf("%s %s: wrong method or credentials", r.Method, r.URL.Path)
	}
	var body map[string]any
	if err := json.UnmarshalRead(r.Body, &body); err != nil {
		s.t.Error(err)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if registers {
		s.sends = append(s.sends, body)
		answer := map[string]any{
			"pull_request_id": pr,
			"source_oid":      strings.Repeat("3", 40), "target_oid": strings.Repeat("2", 40), "merge_base": strings.Repeat("2", 40),
		}
		for _, k := range []string{"repository_id", "marker", "version_id", "previous_version_id", "source_seq"} {
			answer[k] = body[k]
		}
		writeJSON(w, answer)
		return
	}
	s.questions++
	if s.questions == 1 {
		close(s.asked)
		<-r.Context().Done()
		return
	}
	versions, ok := body["versions"].([]any)
	if !ok || len(versions) == 0 {
		s.t.Error("no versions in the question")
		return
	}
	for _, v := range versions {
		v, ok := v.(map[string]any)
		if !ok {
			s.t.Errorf("malformed question %v", body)
			return
		}
		automatic := slices.ContainsFunc(s.sends, func(sent map[string]any) bool { return sent["version_id"] == v["version_id"] })
		v["source_moved"], v["source_seq"], v["target_moved"], v["target_seq"] = !automatic, 7, false, 5
	}
	writeJSON(w, map[string]any{"repository_id": body["repository_id"], "marker": body["marker"], "versions": versions})
}

// The pages and forms of the web UI ask about moves only with the flag.
func TestAskMovedNeedsFlag(t *testing.T) {
	for _, on := range []bool{false, true} {
		if got := (pullConfig{automaticVersions: on}).askMoved(client.New("https://git.example", nil, nil), "forge:"+keyText(5)); (got != nil) != on {
			t.Errorf("with the flag %v: asks %v", on, got != nil)
		}
	}
}

// A forge without the flag asks nothing, also for the GET of a pull request. One with it
// stops during its first question, and the next one publishes the version by itself and
// asks for each GET, with only the documented grants to register and for automatic
// versions.
func TestServeAutomaticVersions(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if got := queryStrings(t, db, `SELECT rolsuper::text FROM pg_roles WHERE rolname = current_user`); !slices.Equal(got, []string{"true"}) {
		t.Skip("creating a role needs a superuser")
	}
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	role, password := "margit_test_"+strings.ToLower(rand.Text()), rand.Text()
	exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'")
	t.Cleanup(func() {
		for _, query := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(context.WithoutCancel(t.Context()), query); err != nil {
				t.Errorf("%s: %v", query, err)
			}
		}
	})
	documented := func(text string) string { return strings.ReplaceAll(documentedSQL(t, text), "forge_serve", role) }
	for _, block := range []string{"profiles TO forge_serve", "reviewer_listings TO forge_serve", "GRANT INSERT (created_at)"} {
		exec(documented(block))
	}

	dsn, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	storage := &movingStorage{t: t, rest: &registerStorage{t: t, registered: map[any]map[string]any{}}, asked: make(chan struct{})}
	srv := httptest.NewTLSServer(storage)
	defer srv.Close()
	without := append(flags(authArgs(t, newIdP(t).URL)), "-storage-url="+srv.URL, "-database-dsn-file="+writeFile(t, u.String()),
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)))
	with := append(slices.Clone(without), "-automatic-versions")

	base, stop := startForge(t, without)
	status, body := sendAPI(t, base, apiRequest{
		method: http.MethodPost, path: "/pulls", tok: registerToken,
		body:   `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`,
		header: map[string]string{"Idempotency-Key": "open", "Margit-Write-Intent": pulls.WriteIntent(csrfKey, testAccount, reviewerRepo)},
	})
	if status != http.StatusCreated {
		t.Fatalf("open: status %d, want 201: %s", status, body)
	}
	var opened struct {
		ID      string `json:"id"`
		Version struct {
			ID string `json:"id"`
		} `json:"version"`
	}
	if err := json.Unmarshal([]byte(body), &opened); err != nil {
		t.Fatal(err)
	}
	get := func() {
		t.Helper()
		if status, body := sendAPI(t, base, apiRequest{method: http.MethodGet, path: "/pulls/" + opened.ID, tok: registerToken}); status != http.StatusOK {
			t.Errorf("get: status %d, want 200: %s", status, body)
		}
	}
	get()
	logs := []string{stop()}
	storage.mu.Lock()
	if storage.questions != 0 {
		t.Error("a forge without the flag asked about moves")
	}
	storage.mu.Unlock()
	exec(documented("GRANT INSERT (automatic_source_seq)"))

	_, stop = startForge(t, with)
	select {
	case <-storage.asked:
	case <-time.After(10 * time.Second):
		t.Fatal("no question")
	}
	stopping := time.Now()
	logs = append(logs, stop())
	if took := time.Since(stopping); took > 5*time.Second {
		t.Errorf("serve took %s to stop during a question", took)
	}
	if got := queryStrings(t, db, `SELECT state FROM margit_collaboration.automatic_version_requests`); len(got) != 0 {
		t.Errorf("requests %q after a question without an answer, want none", got)
	}

	// The first round is enough, so this ends before a second one could start.
	base, stop = startForge(t, with)
	current := func() []string {
		t.Helper()
		return queryStrings(t, db, `
SELECT v.id || ' ' || v.source_oid || ' ' || v.automatic_source_seq || ' ' || r.state || ' ' || r.previous_version_id || ' ' || r.forge_client_id
FROM margit_collaboration.pull_requests p
JOIN margit_collaboration.pull_request_versions v ON v.repository_id = p.repository_id AND v.pull_request_id = p.id AND v.id = p.current_version_id
JOIN margit_collaboration.automatic_version_requests r ON r.repository_id = v.repository_id AND r.pull_request_id = v.pull_request_id AND r.version_id = v.id
WHERE v.author_account_id IS NULL`)
	}
	var got []string
	for deadline := time.Now().Add(automaticEvery - 10*time.Second); ; time.Sleep(20 * time.Millisecond) {
		if got = current(); len(got) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no automatic version, serve logged:\n%s", stop())
		}
	}

	// The round is over, because it had only this request.
	questions := func() int {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		return storage.questions
	}
	before := questions()
	get()
	if n := questions() - before; n != 1 {
		t.Errorf("%d questions for a GET, want 1", n)
	}
	logs = append(logs, stop())
	storage.mu.Lock()
	defer storage.mu.Unlock()
	if len(storage.sends) != 1 {
		t.Fatalf("%d registrations sent, want 1", len(storage.sends))
	}
	version, ok := storage.sends[0]["version_id"].(string)
	if !ok || version == "" {
		t.Fatal("no version ID in the registration")
	}
	if want := version + " " + strings.Repeat("3", 40) + " 7 published " + opened.Version.ID + " forge"; !slices.Equal(got, []string{want}) {
		t.Errorf("the current version is %q, want %q", got, want)
	}
	for _, log := range logs {
		wantNoSecrets(t, log)
		if strings.Contains(log, "poll for automatic versions") || strings.Contains(log, "branch moves unknown") || strings.Contains(log, password) || strings.Contains(log, opened.ID) {
			t.Errorf("a failed round, the password or an ID in the log:\n%s", log)
		}
	}
}
