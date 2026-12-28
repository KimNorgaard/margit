package pulls_test

import (
	"database/sql"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func sourceMove(pull, version string, seq uint64) pulls.SourceMove {
	return pulls.SourceMove{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: pull, VersionID: version},
		Marker:  marker, ForgeClientID: "forge-1", SourceSeq: seq,
	}
}

func mustReserveAutomatic(t *testing.T, db *sql.DB, m pulls.SourceMove) pulls.AutomaticRequest {
	t.Helper()
	got, err := pulls.ReserveAutomaticVersion(t.Context(), db, m)
	if err != nil {
		t.Fatalf("ReserveAutomaticVersion: %v", err)
	}
	return got
}

// automaticRows returns every column of all requests.
func automaticRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var rows string
	if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(string_agg(r::text, ' ' ORDER BY source_seq), '')
FROM margit_collaboration.automatic_version_requests r`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// wantNoRequest checks that m gets want and changes no request. A nil want stands for
// an error of the database.
func wantNoRequest(t *testing.T, db *sql.DB, name string, m pulls.SourceMove, want error) {
	t.Helper()
	before := automaticRows(t, db)
	got, err := pulls.ReserveAutomaticVersion(t.Context(), db, m)
	if got != (pulls.AutomaticRequest{}) || err == nil || want != nil && !errors.Is(err, want) {
		t.Errorf("%s: got %+v, %v, want only the error %v", name, got, err, want)
	}
	if after := automaticRows(t, db); after != before {
		t.Errorf("%s: the requests changed from %q to %q", name, before, after)
	}
}

func setRequestState(t *testing.T, db *sql.DB, req pulls.AutomaticRequest, state string) {
	t.Helper()
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET state = $1 WHERE version_id = $2`, state, req.VersionID)
}

// The two largest sequences are one float64 and don't fit in an int64, so a lossy
// conversion would give both moves one request or none.
func TestReserveAutomaticVersion(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, math.MaxUint64)
	got := mustReserveAutomatic(t, db, m)
	want := pulls.AutomaticRequest{
		RepositoryID: repo, PullRequestID: pr.ID, VersionID: got.VersionID, PreviousVersionID: pr.Version.ID,
		SourceSeq: math.MaxUint64, Org: "acme", Repo: "app", Marker: marker, ForgeClientID: "forge-1",
	}
	if got != want || got.VersionID == "" || got.VersionID == pr.Version.ID {
		t.Errorf("got %+v, want %+v with a new version", got, want)
	}

	var stored string
	if err := db.QueryRowContext(t.Context(), `
SELECT concat_ws(' ', repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker,
	forge_client_id, state, retry_wait_seconds)
FROM margit_collaboration.automatic_version_requests`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := strings.Join([]string{
		repo, pr.ID, got.VersionID, pr.Version.ID, "18446744073709551615", "acme", "app", marker, "forge-1", "pending", "10",
	}, " "); stored != want {
		t.Errorf("stored %s, want %s", stored, want)
	}

	before := automaticRows(t, db)
	if again := mustReserveAutomatic(t, db, m); again != got {
		t.Errorf("again: got %+v, want %+v", again, got)
	}
	if after := automaticRows(t, db); after != before {
		t.Errorf("the second call changed the request from %s to %s", before, after)
	}

	m.SourceSeq--
	if other := mustReserveAutomatic(t, db, m); other.VersionID == got.VersionID || other.SourceSeq != math.MaxUint64-1 {
		t.Errorf("another move: got %+v, want a request of its own", other)
	}
	if now := mustGet(t, db, pr.ID); now != pr {
		t.Errorf("the pull request changed from %+v to %+v", pr, now)
	}
	wantKeys(t, db, 1)
	wantVersions(t, db, 1)
}

func TestReserveAutomaticVersionRefused(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 5)
	for name, tc := range map[string]struct {
		change func(*pulls.SourceMove)
		want   error
	}{
		"other repository":     {func(m *pulls.SourceMove) { m.Version.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"unknown pull request": {func(m *pulls.SourceMove) { m.Version.PullRequestID = alice }, pulls.ErrNotFound},
		"unknown version":      {func(m *pulls.SourceMove) { m.Version.VersionID = alice }, pulls.ErrNotFound},
		"other marker":         {func(m *pulls.SourceMove) { m.Marker = "initial-01JM0000000000000000000001" }, pulls.ErrOtherMarker},
		"restored marker":      {func(m *pulls.SourceMove) { m.Marker = strings.Replace(marker, "initial", "restored", 1) }, pulls.ErrOtherMarker},
		"no marker":            {func(m *pulls.SourceMove) { m.Marker = "" }, pulls.ErrOtherMarker},
		"no sequence":          {func(m *pulls.SourceMove) { m.SourceSeq = 0 }, nil},
		"no client":            {func(m *pulls.SourceMove) { m.ForgeClientID = "" }, nil},
	} {
		changed := m
		tc.change(&changed)
		wantNoRequest(t, db, name, changed, tc.want)
	}

	setRepositoryName(t, db, nil, nil)
	wantNoRequest(t, db, "unknown name", m, pulls.ErrNoRepositoryName)
	setRepositoryName(t, db, "acme", "app")

	// The same states refuse a move that has a request, so nobody sends it then.
	for _, recorded := range []bool{false, true} {
		if recorded {
			mustReserveAutomatic(t, db, m)
		}
		for state, want := range map[string]error{"closed": pulls.ErrClosed, "merging": pulls.ErrMerging, "merged": pulls.ErrMerged} {
			setState(t, db, state)
			wantNoRequest(t, db, state, m, want)
		}
		setState(t, db, "open")
	}

	other := request()
	other.IdempotencyKey = "key-2"
	unregistered := mustOpen(t, db, other)
	wantNoRequest(t, db, "unregistered", sourceMove(unregistered.ID, unregistered.Version.ID, 5), pulls.ErrUnregistered)
}

// The current version can be an automatic one, which has no author and no registration
// by a person.
func TestReserveAutomaticVersionAfterAutomatic(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	publishAutomatic(t, db, pr) // For the move 2.

	next := sourceMove(pr.ID, automaticVersion, 8)
	wantNoRequest(t, db, "replaced version", sourceMove(pr.ID, pr.Version.ID, 8), pulls.ErrStale)
	wantNoRequest(t, db, "published move", sourceMove(pr.ID, automaticVersion, 2), pulls.ErrNotPending)
	otherMarker := next
	otherMarker.Marker = "initial-01JM0000000000000000000001"
	wantNoRequest(t, db, "other marker", otherMarker, pulls.ErrOtherMarker)

	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending'`)
	wantNoRequest(t, db, "unregistered opening", next, nil)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'published'`)

	got := mustReserveAutomatic(t, db, next)
	want := pulls.AutomaticRequest{
		RepositoryID: repo, PullRequestID: pr.ID, VersionID: got.VersionID, PreviousVersionID: automaticVersion,
		SourceSeq: 8, Org: "acme", Repo: "app", Marker: marker, ForgeClientID: "forge-1",
	}
	if got != want || got.VersionID == "" || got.VersionID == automaticVersion {
		t.Errorf("got %+v, want %+v with a new version", got, want)
	}
}

// Besides the grants to register, a role needs only those that docs/architecture.md
// names, after a version of either kind.
func TestReserveAutomaticVersionRole(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	serve := registeringRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	if _, err := pulls.ReserveAutomaticVersion(t.Context(), serve, sourceMove(pr.ID, pr.Version.ID, 5)); err == nil {
		t.Error("the grants to register are enough to record a request")
	}
	exec(t, db, "GRANT SELECT, INSERT ON margit_collaboration.automatic_version_requests TO "+role)
	exec(t, db, "GRANT SELECT (org, repo) ON margit_collaboration.pull_requests TO "+role)
	mustReserveAutomatic(t, serve, sourceMove(pr.ID, pr.Version.ID, 5))
	publishAutomatic(t, db, pr)
	mustReserveAutomatic(t, serve, sourceMove(pr.ID, automaticVersion, 8))
}

func TestReserveAutomaticVersionRecorded(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 5)
	req := mustReserveAutomatic(t, db, m)

	otherClient := m
	otherClient.ForgeClientID = "forge-2"
	wantNoRequest(t, db, "other client", otherClient, pulls.ErrOtherClient)

	const otherMarker = "initial-01JM0000000000000000000001"
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET marker = $1`, otherMarker)
	wantNoRequest(t, db, "request with another marker", m, pulls.ErrOtherMarker)
	exec(t, db, `UPDATE margit_collaboration.automatic_version_requests SET marker = $1`, marker)

	setRequestState(t, db, req, "ended")
	wantNoRequest(t, db, "ended", m, pulls.ErrNotPending)
	setRequestState(t, db, req, "pending")

	// A person's version that storage registered before the move is published only now,
	// under a new name. The move still belongs to the first request.
	refresh := refreshing(pr)
	current := mustPublish(t, refreshes(t, db, refresh), answer(refreshes(t, db, refresh).mustStart(t)))
	setRepositoryName(t, db, "acme", "renamed")
	before := automaticRows(t, db)
	if got := mustReserveAutomatic(t, db, sourceMove(pr.ID, current.Version.ID, 5)); got != req {
		t.Errorf("got %+v, want the first request %+v", got, req)
	}
	if after := automaticRows(t, db); after != before {
		t.Errorf("the request changed from %s to %s", before, after)
	}
	if got := mustReserveAutomatic(t, db, sourceMove(pr.ID, current.Version.ID, 6)); got.Repo != "renamed" || got.PreviousVersionID != current.Version.ID {
		t.Errorf("next move: got %+v, want the current name and version", got)
	}
}

func TestConcurrentReserveAutomaticVersion(t *testing.T) {
	const pods = 8
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	release := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	type result struct {
		req pulls.AutomaticRequest
		err error
	}
	results := make(chan result, pods)
	for range pods {
		go func() {
			req, err := pulls.ReserveAutomaticVersion(t.Context(), db, sourceMove(pr.ID, pr.Version.ID, 5))
			results <- result{req, err}
		}()
	}
	waitForLocks(t, db, pods)
	release()

	first := <-results
	if first.err != nil {
		t.Fatal(first.err)
	}
	for range pods - 1 {
		if got := <-results; got != first {
			t.Errorf("got %+v, %v, want %+v", got.req, got.err, first.req)
		}
	}
	if stored := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 5)); stored != first.req {
		t.Errorf("stored %+v, want %+v", stored, first.req)
	}
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.automatic_version_requests`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d requests, %v, want 1", n, err)
	}
}

// A request never stops what a person does. If the person comes first, there is no
// request.
func TestReserveAutomaticVersionRacesChange(t *testing.T) {
	won := map[string]error{
		"close": pulls.ErrClosed, "refresh": pulls.ErrStale, "publication": pulls.ErrStale, "merge": pulls.ErrMerging,
	}
	for name, want := range won {
		for order, changeFirst := range map[string]bool{"change first": true, "request first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				change := func(db *sql.DB) error { return reserve(t.Context(), db, pr) }
				if name != "merge" {
					change = changes[name](t, db, pr)
				}
				run := func() error { return change(db) }
				m := sourceMove(pr.ID, pr.Version.ID, 5)
				request := func() error {
					_, err := pulls.ReserveAutomaticVersion(t.Context(), db, m)
					return err
				}
				release := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
				if changeFirst {
					changeErr, err := inOrderAfter(t, db, release, run, request)
					if changeErr != nil || !errors.Is(err, want) || automaticRows(t, db) != "" {
						t.Errorf("got %v and %v, want only the change and %v", changeErr, err, want)
					}
				} else if err, changeErr := inOrderAfter(t, db, release, request, run); err != nil || changeErr != nil {
					t.Errorf("got %v and %v, want both to succeed", err, changeErr)
				}
				wantNoRequest(t, db, "after the change", m, want)
			})
		}
	}
}

func TestReserveAutomaticVersionMergeCanceled(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 5)
	req := mustReserveAutomatic(t, db, m)
	mustReserve(t, db, pr)
	wantNoRequest(t, db, "merging", m, pulls.ErrMerging)
	settle(t, db, pr.ID, "open")
	if got := mustReserveAutomatic(t, db, m); got != req {
		t.Errorf("got %+v, want the same request %+v", got, req)
	}
}

func TestReserveAutomaticVersionLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 5)
	faulty, lost := losingCommits(t, cfg)
	if got, err := pulls.ReserveAutomaticVersion(t.Context(), faulty, m); err == nil || got != (pulls.AutomaticRequest{}) {
		t.Errorf("got %+v, %v without a reply to the commit", got, err)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	before := automaticRows(t, db)
	got := mustReserveAutomatic(t, db, m)
	if after := automaticRows(t, db); before == "" || after != before || !strings.Contains(after, got.VersionID) {
		t.Errorf("the retry changed the requests from %q to %q", before, after)
	}
}
