package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	spareTag = "refs/tags/spare-"

	// spareBytes is what docs/how-to/recovery.md says that one push has to free at the cap.
	spareBytes = 300
)

// mergeRules gives c the checks that serve gives every merge.
func mergeRules(c *storageapi.Config) { c.Admit, c.Refs = policy.New(c.Authz), policy.RefChecker{} }

// newMergePod is newRegisterPod with what serve gives the merge route.
func newMergePod(t *testing.T) *registerPod {
	t.Helper()
	return newRegisterPod(t, func(o *podOptions) { o.change = append(o.change, mergeRules) })
}

// moveTag creates or deletes a tag at main, as a push on another pod does. It returns
// the manifest of its own commit, because another pod can commit right after it.
func (p *registerPod) moveTag(name, from, to string) (manifest.Snapshot, error) {
	p.t.Helper()
	none := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	update := &margitv1.RefUpdate{Ref: []byte(name), OldOid: from, NewOid: to}
	return p.writer().PushReview(p.t.Context(), wal.Actor{}, p.repo, p.read(), []*margitv1.RefUpdate{update}, nil, nil, none)
}

// fill leaves no room in the manifest for a receipt. It returns a tag that takes
// spareBytes of it.
func (p *registerPod) fill() (spare string) {
	p.t.Helper()
	spare = spareTag
	for proto.Size(&margitv1.Manifest{Refs: []*margitv1.Ref{{Name: []byte(spare), Oid: p.main}}}) < spareBytes {
		spare += "x"
	}
	if _, err := p.moveTag(spare, "", p.main); err != nil {
		p.t.Fatal(err)
	}
	for i := 0; ; i++ {
		free := wal.MaxManifestSize - manifest.Size(p.read().Manifest)
		if free < 100 {
			return spare
		}
		name := fmt.Sprintf("refs/tags/unused-%03d-", i)
		if pad := min(free-300, 500_000); pad > 0 {
			name += strings.Repeat("x", pad)
		}
		if _, err := p.moveTag(name, "", p.main); errors.Is(err, wal.ErrManifestTooLarge) {
			return spare
		} else if err != nil {
			p.t.Fatal(err)
		}
	}
}

// objects returns every key of the repository.
func (p *registerPod) objects() (keys []string) {
	p.t.Helper()
	for e, err := range p.st.List(p.t.Context(), "repos/"+p.repo+"/", "") {
		if err != nil {
			p.t.Fatal(err)
		}
		keys = append(keys, e.Key)
	}
	return keys
}

// target returns the commit of main.
func (p *registerPod) target() string {
	p.t.Helper()
	for _, r := range p.read().Manifest.GetRefs() {
		if string(r.GetName()) == "refs/heads/main" {
			return r.GetOid()
		}
	}
	return ""
}

// sendMerge sends alice's merge with her token and the forge credential.
func (p *registerPod) sendMerge(b storageapiv1.MergeBinding) reply {
	p.t.Helper()
	body, err := json.Marshal(b)
	if err != nil {
		p.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), http.MethodPost, p.srv.URL+"/-/api/v1/repos/acme/app/review/merges", bytes.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	writer, _ := accountToken(p.t, b.ActorSubject, time.Now(), "acme/app:write")
	req.Header.Set("Authorization", "Bearer "+writer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(forgeclient.Header, "forge:"+forgeSecret(7))
	return send(p.t, p.srv, req)
}

// openRegistered opens a pull request from dev to main as alice, with the form.
func (p *registerPod) openRegistered(db *sql.DB) pulls.PullRequest {
	p.t.Helper()
	const list = "/acme/app/pulls"
	forge, _ := registeringForge(p.t, p, db, [32]byte{2})
	session := signIn(p.t, forge, forge)
	form := wantForm(p.t, "list", browse(p.t, forge, list, nil, session), http.StatusOK, list)
	maps.Copy(form, url.Values{
		"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/dev"}, "target_ref": {"refs/heads/main"},
	})
	w := browse(p.t, forge, list, form, session)
	id, ok := strings.CutPrefix(w.Header().Get("Location"), list+"/")
	if w.Code != http.StatusSeeOther || !ok {
		p.t.Fatalf("open: status %d to %q\n%s", w.Code, w.Header().Get("Location"), w.Body)
	}
	pr, err := pulls.Get(p.t.Context(), db, p.repo, id)
	if err != nil || !pr.Registered {
		p.t.Fatalf("got %+v, %v, want a registered pull request", pr, err)
	}
	return pr
}

// recoveryLog passes on each line of a log.
type recoveryLog chan string

func (l recoveryLog) Write(b []byte) (int, error) {
	l <- string(b)
	return len(b), nil
}

// recoverMerges runs the recovery of one forge pod until stop, which waits for it. A
// new pod knows only the rows, as after a restart. It logs JSON, as serve does.
func (p *registerPod) recoverMerges(db *sql.DB) (log recoveryLog, stop func()) {
	p.t.Helper()
	log = make(recoveryLog, 100)
	c := client.New(p.srv.URL, nil, p.srv.Client())
	r := pulls.NewMergeRecovery(db, c, "forge:"+forgeSecret(7), slog.New(slog.NewJSONHandler(log, nil)))
	ctx, cancel := context.WithCancel(p.t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { r.Run(ctx) })
	stop = sync.OnceFunc(func() {
		cancel()
		wg.Wait()
	})
	p.t.Cleanup(stop)
	return log, stop
}

// recoveryGuide returns the section of docs/how-to/recovery.md for a merge at the cap.
func recoveryGuide(t *testing.T) string {
	t.Helper()
	doc, err := os.ReadFile("../../docs/how-to/recovery.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(doc), "\n## Finish a merge at the manifest cap\n")
	section, _, ok := strings.Cut(rest, "\n## ")
	if !ok {
		t.Fatal("docs/how-to/recovery.md has no section for a merge at the manifest cap")
	}
	return section
}

// recoveryGuideSQL returns the guide's query for the outcome of a merge, with
// parameters in place of the psql variables.
func recoveryGuideSQL(t *testing.T) string {
	t.Helper()
	_, rest, _ := strings.Cut(recoveryGuide(t), "<<'SQL'\n")
	query, _, ok := strings.Cut(rest, "SQL\n")
	if !ok || !strings.Contains(query, ":'repository'") || !strings.Contains(query, ":'operation'") {
		t.Fatal("docs/how-to/recovery.md has no query for the outcome of a merge")
	}
	return strings.NewReplacer(":'repository'", "$1", ":'operation'", "$2").Replace(query)
}

// An operator deletes refs through origin, which can push to another repository than the
// one it reads. The guide's check has to show that.
func TestManifestCapGuideRemote(t *testing.T) {
	_, rest, _ := strings.Cut(recoveryGuide(t), "   git remote get-url")
	block, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("docs/how-to/recovery.md has no check of the remote")
	}
	const margit, fork = "https://git.example.com/acme/app", "https://fork.example.com/acme/app"
	for name, tt := range map[string]struct {
		config [][2]string
		want   string
	}{
		"one repository": {nil, margit + "\n" + margit + "\n"},
		"push URL":       {[][2]string{{"remote.origin.pushurl", fork}}, margit + "\n" + fork + "\n"},
		"two push URLs": {
			[][2]string{{"remote.origin.pushurl", margit}, {"remote.origin.pushurl", fork}},
			margit + "\n" + margit + "\n" + fork + "\n",
		},
		"rewritten push URL": {
			[][2]string{{"url.https://fork.example.com/.pushInsteadOf", "https://git.example.com/"}},
			margit + "\n" + fork + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			run := func(command string, args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), command, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %q: %v\n%s", command, args, err, out)
				}
				return string(out)
			}
			run("git", "init", "-q")
			run("git", "remote", "add", "origin", margit)
			for _, c := range tt.config {
				run("git", "config", "--add", c[0], c[1])
			}
			if got := run("sh", "-ec", "git remote get-url"+block); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// logFields returns the fields of a JSON log line that are the same in every refusal.
func logFields(t *testing.T, line string) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(line), &fields); err != nil {
		t.Fatalf("log line %q: %v", line, err)
	}
	for _, varies := range []string{"time", "retry_in"} {
		if fields[varies] == nil {
			t.Errorf("log line %q has no %s", line, varies)
		}
		delete(fields, varies)
	}
	return fields
}

// Storage refuses a merge and its cancellation at the manifest cap, and the forge
// restarts. The pull request stays merging and nothing is uploaded. Once a push has
// freed what the guide says, either request can commit, and its receipt alone ends the
// merge. See docs/adr/0107-merge-manifest-cap.md.
func TestMergeRecoveryAtManifestCap(t *testing.T) {
	for name, tt := range map[string]struct {
		lateMerge      bool
		outcome, state string
	}{
		"cancellation": {false, "cancelled", "open"}, //nolint:misspell // The receipt's spelling.
		"late merge":   {true, "committed", "merged"},
	} {
		t.Run(name, func(t *testing.T) {
			// Each pod waits up to 10 seconds before its first round.
			t.Parallel()
			db := newForgeDatabase(t)
			_, block, _ := strings.Cut(recoveryGuide(t), "```json\n")
			line, _, _ := strings.Cut(block, "\n")
			refusal := logFields(t, line)
			p := newMergePod(t)
			pr := p.openRegistered(db)

			// This only reserves, because the test sends the merge itself.
			op, err := pulls.ReserveMerge(t.Context(), db, pulls.MergeRequest{
				Version:        pulls.VersionRef{RepositoryID: p.repo, PullRequestID: pr.ID, VersionID: pr.Version.ID},
				Actor:          pulls.Actor{AccountID: p.alice.account, Subject: authn.HumanSubject(p.idp.URL, "alice")},
				IdempotencyKey: "merge", Org: "acme", Repo: "app", ForgeClientID: "forge",
			})
			if err != nil {
				t.Fatal(err)
			}
			query := recoveryGuideSQL(t)
			states := func() string {
				t.Helper()
				var merge, pull string
				if err := db.QueryRowContext(t.Context(), query, p.repo, op.Binding.OperationId).Scan(&merge, &pull); err != nil {
					t.Fatal(err)
				}
				return merge + " " + pull
			}
			storage := client.New(p.srv.URL, nil, p.srv.Client())
			receipt := func() (*storageapiv1.MergeReceipt, error) {
				return storage.GetMergeReceipt(t.Context(), "acme", "app", "forge:"+forgeSecret(7), op.Binding)
			}

			spare := p.fill()
			full, objects := p.read().Version, p.objects()
			wantStuck := func(when string) {
				t.Helper()
				if got := states(); got != "pending merging" {
					t.Errorf("%s: the rows are %q, want the merge pending", when, got)
				}
				if p.read().Version != full || !reflect.DeepEqual(p.objects(), objects) {
					t.Errorf("%s: a refused request wrote to the bucket", when)
				}
				_, err := receipt()
				if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != client.CodeReceiptNotFound {
					t.Errorf("%s: got the receipt error %v, want %s", when, err, client.CodeReceiptNotFound)
				}
			}
			if r := p.sendMerge(op.Binding); r.status != http.StatusConflict || !strings.Contains(r.body, `"code":"manifest_too_large"`) {
				t.Fatalf("merge at the cap: %d %s, want 409 with manifest_too_large", r.status, r.body)
			}
			wantStuck("after the merge")

			if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`); err != nil {
				t.Fatal(err)
			}
			refusedPod := func(when string) (stop func()) {
				t.Helper()
				log, stop := p.recoverMerges(db)
				select {
				case line := <-log:
					if got := logFields(t, line); !reflect.DeepEqual(got, refusal) {
						t.Fatalf("%s: got the log fields %v, want those in the guide, %v", when, got, refusal)
					}
				case <-time.After(30 * time.Second):
					t.Fatalf("%s: no refused cancellation", when)
				}
				wantStuck(when)
				return stop
			}
			refusedPod("first pod")()
			wantStuck("while no pod runs")
			stop := refusedPod("restarted pod")

			// The cancellation needs no restart. The late merge must not race it.
			if tt.lateMerge {
				stop()
			}
			freed, err := p.moveTag(spare, p.main, "")
			if err != nil {
				t.Fatal(err)
			}
			seq := freed.Manifest.GetSeq()
			if tt.lateMerge {
				if r := p.sendMerge(op.Binding); r.status != http.StatusOK || !strings.Contains(r.body, `"outcome":"committed"`) {
					t.Fatalf("late merge: %d %s, want its receipt", r.status, r.body)
				}
				if got := states(); got != "pending merging" {
					t.Errorf("before the forge has the receipt: the rows are %q, want the merge pending", got)
				}
				p.recoverMerges(db)
			}
			settled := tt.outcome + " " + tt.state
			for deadline := time.Now().Add(60 * time.Second); states() != settled; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the rows are %q, want %q", states(), settled)
				}
			}

			m := p.read().Manifest
			entries := m.GetEntries()
			got, err := receipt()
			if err != nil {
				t.Fatal(err)
			}
			want := storageapiv1.MergeReceipt{
				Binding: op.Binding, Outcome: storageapiv1.MergeReceiptOutcome(tt.outcome),
				Seq: seq + 1, EntryKey: entries[len(entries)-1].GetKey(),
			}
			if !reflect.DeepEqual(*got, want) || m.GetSeq() != seq+1 {
				t.Errorf("receipt %+v at seq %d, want %+v and no other commit", got, m.GetSeq(), want)
			}
			target := p.main
			if tt.lateMerge {
				target = p.dev
			}
			if p.target() != target {
				t.Errorf("main is at %s, want %s", p.target(), target)
			}
		})
	}
}
