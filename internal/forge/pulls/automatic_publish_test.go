package pulls_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// automaticAnswer has other commits than request and refreshing.
func automaticAnswer() pulls.AutomaticAnswer {
	return pulls.AutomaticAnswer{
		SourceOID: strings.Repeat("7", 40), TargetOID: strings.Repeat("8", 40), MergeBaseOID: strings.Repeat("9", 40),
	}
}

func publishesAutomatic(t *testing.T, db *sql.DB, m pulls.SourceMove, req pulls.AutomaticRequest) func() error {
	t.Helper()
	return func() error { return pulls.PublishAutomaticVersion(t.Context(), db, m, req, automaticAnswer()) }
}

// publicationRows returns every column of all pull requests, versions and requests.
func publicationRows(t *testing.T, db *sql.DB) string {
	t.Helper()
	var rows string
	if err := db.QueryRowContext(t.Context(), `
SELECT concat_ws(E'\n',
	(SELECT string_agg(p::text, ' ' ORDER BY id) FROM margit_collaboration.pull_requests p),
	(SELECT string_agg(v::text, ' ' ORDER BY id) FROM margit_collaboration.pull_request_versions v))`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows + "\n" + automaticRows(t, db)
}

// wantUnpublished checks that publish gets want and changes nothing. A nil want stands
// for any error.
func wantUnpublished(t *testing.T, db *sql.DB, name string, publish func() error, want error) {
	t.Helper()
	before := publicationRows(t, db)
	if err := publish(); err == nil || want != nil && !errors.Is(err, want) {
		t.Errorf("%s: got %v, want the error %v", name, err, want)
	}
	if after := publicationRows(t, db); after != before {
		t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// wantRepeated checks that publish succeeds and changes nothing.
func wantRepeated(t *testing.T, db *sql.DB, name string, publish func() error) {
	t.Helper()
	before := publicationRows(t, db)
	if err := publish(); err != nil {
		t.Errorf("%s: %v", name, err)
	}
	if after := publicationRows(t, db); after != before {
		t.Errorf("%s: the rows changed from %s to %s", name, before, after)
	}
}

// wantAutomaticCurrent checks that pr differs from before only in its version, which is
// that of req with the refs of before.
func wantAutomaticCurrent(t *testing.T, db *sql.DB, before pulls.PullRequest, req pulls.AutomaticRequest) pulls.PullRequest {
	t.Helper()
	got := mustGet(t, db, before.ID)
	v, a := got.Version, automaticAnswer()
	if v.ID != req.VersionID || v.Author != (pulls.Actor{}) || !got.Registered ||
		v.SourceRef != before.Version.SourceRef || v.TargetRef != before.Version.TargetRef ||
		v.SourceOID != a.SourceOID || v.TargetOID != a.TargetOID || v.MergeBaseOID != a.MergeBaseOID {
		t.Errorf("current version %+v, registered %t, want that of %+v", v, got.Registered, req)
	}
	same := got
	same.Version = before.Version
	if same != before {
		t.Errorf("the pull request changed from %+v to %+v", before, got)
	}
	var consistent bool
	if err := db.QueryRowContext(t.Context(), `
SELECT r.state = 'published' AND v.automatic_source_seq = r.source_seq AND v.created_at = r.created_at
FROM margit_collaboration.automatic_version_requests r
JOIN margit_collaboration.pull_request_versions v
	ON v.repository_id = r.repository_id AND v.pull_request_id = r.pull_request_id AND v.id = r.version_id
WHERE r.version_id = $1`, req.VersionID).Scan(&consistent); err != nil || !consistent {
		t.Errorf("the version agrees with its published request: %t, %v", consistent, err)
	}
	return got
}

func TestPublishAutomaticVersion(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	first := comment(pr)
	c := mustComment(t, db, first)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	publish := publishesAutomatic(t, db, m, req)
	setRepositoryName(t, db, "acme", "renamed")

	if err := publish(); err != nil {
		t.Fatal(err)
	}
	current := wantAutomaticCurrent(t, db, pr, req)
	if got, err := pulls.GetVersion(t.Context(), db, repo, pr.ID, pr.Version.ID); err != nil || got != pr {
		t.Errorf("earlier version: got %+v, %v, want %+v", got, err, pr)
	}
	wantComments(t, db, first.Version, c)
	wantComments(t, db, comment(current).Version)
	if got := repositoryName(t, db, pr.ID); got != "acme/renamed" {
		t.Errorf("the publication changed the repository's name to %s", got)
	}
	wantVersions(t, db, 2)
	wantKeys(t, db, 2)

	wantRepeated(t, db, "again", publish)
	otherAnswer := automaticAnswer()
	otherAnswer.TargetOID = pr.Version.TargetOID
	wantUnpublished(t, db, "another answer", func() error {
		return pulls.PublishAutomaticVersion(t.Context(), db, m, req, otherAnswer)
	}, pulls.ErrMismatch)

	// The next move replaces the automatic version.
	next := sourceMove(pr.ID, current.Version.ID, 9)
	nextReq := mustReserveAutomatic(t, db, next)
	if err := publishesAutomatic(t, db, next, nextReq)(); err != nil {
		t.Fatal(err)
	}
	latest := wantAutomaticCurrent(t, db, current, nextReq)
	wantRepeated(t, db, "after another version", publish)

	mustReserve(t, db, latest)
	wantRepeated(t, db, "during a merge", publish)
	settle(t, db, pr.ID, "open")
	mustClose(t, db, closing(latest))
	wantRepeated(t, db, "after a close", publish)
}

// A person's version that storage registered before the move is published after the
// request. A report about it lets the automatic version replace it, and one about the
// version that the request names doesn't.
func TestPublishAutomaticVersionLaterVersion(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)

	// This merge is of the earlier version, so it doesn't count for the current one.
	mustReserve(t, db, pr)
	settle(t, db, pr.ID, "open")
	a := refreshes(t, db, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))
	note := comment(current)
	c := mustComment(t, db, note)

	wantUnpublished(t, db, "earlier version", publishesAutomatic(t, db, m, req), pulls.ErrStale)

	// The report about the current version names a later move, or none.
	wantUnpublished(t, db, "other move", publishesAutomatic(t, db, sourceMove(pr.ID, current.Version.ID, 8), req), pulls.ErrNotFound)

	publish := publishesAutomatic(t, db, sourceMove(pr.ID, current.Version.ID, 7), req)
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	wantAutomaticCurrent(t, db, current, req)
	wantComments(t, db, note.Version, c)
	wantVersions(t, db, 3)
	wantRepeated(t, db, "again", publish)
}

func TestPublishAutomaticVersionRefused(t *testing.T) {
	const otherMarker = "initial-01JM0000000000000000000001"
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	wantUnpublished(t, db, "no request", publishesAutomatic(t, db, m, pulls.AutomaticRequest{}), pulls.ErrNotFound)
	req := mustReserveAutomatic(t, db, m)
	other := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 8))

	for name, tt := range map[string]struct {
		change func(*pulls.SourceMove)
		want   error
	}{
		"other repository":   {func(m *pulls.SourceMove) { m.Version.RepositoryID = otherRepo }, pulls.ErrNotFound},
		"other pull request": {func(m *pulls.SourceMove) { m.Version.PullRequestID = alice }, pulls.ErrNotFound},
		"unknown version":    {func(m *pulls.SourceMove) { m.Version.VersionID = alice }, pulls.ErrNotFound},
		"unknown move":       {func(m *pulls.SourceMove) { m.SourceSeq = 6 }, pulls.ErrNotFound},
		"other move":         {func(m *pulls.SourceMove) { m.SourceSeq = 8 }, pulls.ErrMismatch},
		"other marker":       {func(m *pulls.SourceMove) { m.Marker = otherMarker }, pulls.ErrOtherMarker},
		"other client":       {func(m *pulls.SourceMove) { m.ForgeClientID = "forge-2" }, pulls.ErrOtherClient},
	} {
		changed := m
		tt.change(&changed)
		wantUnpublished(t, db, "report: "+name, publishesAutomatic(t, db, changed, req), tt.want)
	}

	for name, change := range map[string]func(*pulls.AutomaticRequest){
		"repository":       func(r *pulls.AutomaticRequest) { r.RepositoryID = otherRepo },
		"pull request":     func(r *pulls.AutomaticRequest) { r.PullRequestID = alice },
		"version":          func(r *pulls.AutomaticRequest) { r.VersionID = other.VersionID },
		"previous version": func(r *pulls.AutomaticRequest) { r.PreviousVersionID = alice },
		"move":             func(r *pulls.AutomaticRequest) { r.SourceSeq++ },
		"org":              func(r *pulls.AutomaticRequest) { r.Org = "other" },
		"repo":             func(r *pulls.AutomaticRequest) { r.Repo = "other" },
		"marker":           func(r *pulls.AutomaticRequest) { r.Marker = otherMarker },
		"client":           func(r *pulls.AutomaticRequest) { r.ForgeClientID = "forge-2" },
	} {
		changed := req
		change(&changed)
		wantUnpublished(t, db, "request: "+name, publishesAutomatic(t, db, m, changed), pulls.ErrMismatch)
	}

	for name, change := range map[string]func(*pulls.AutomaticAnswer){
		"source":     func(a *pulls.AutomaticAnswer) { a.SourceOID = "" },
		"target":     func(a *pulls.AutomaticAnswer) { a.TargetOID = strings.Repeat("0", 40) },
		"merge base": func(a *pulls.AutomaticAnswer) { a.MergeBaseOID = "9" },
	} {
		got := automaticAnswer()
		change(&got)
		wantUnpublished(t, db, "malformed "+name, func() error {
			return pulls.PublishAutomaticVersion(t.Context(), db, m, req, got)
		}, nil)
	}

	publish := publishesAutomatic(t, db, m, req)
	setRequestState(t, db, req, "ended")
	wantUnpublished(t, db, "ended", publish, pulls.ErrNotPending)

	// No code writes this state without the version.
	setRequestState(t, db, req, "published")
	wantUnpublished(t, db, "published without a version", publish, nil)
	setRequestState(t, db, req, "pending")

	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1`, otherMarker)
	wantUnpublished(t, db, "registration with another marker", publish, pulls.ErrOtherMarker)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET marker = $1, state = 'pending'`, marker)
	wantUnpublished(t, db, "unregistered version", publish, pulls.ErrUnregistered)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'published'`)

	if err := publish(); err != nil {
		t.Errorf("after the refusals: %v", err)
	}
}

// Storage registers no automatic version if the opening isn't registered, so the
// forge's records are wrong then.
func TestPublishAutomaticVersionUnregisteredOpening(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	a := refreshes(t, db, refreshing(pr))
	current := mustPublish(t, a, answer(a.mustStart(t)))
	m := sourceMove(pr.ID, current.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	publish := publishesAutomatic(t, db, m, req)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending' WHERE version_id = $1`, pr.Version.ID)
	wantUnpublished(t, db, "unregistered opening", publish, nil)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'published' WHERE version_id = $1`, pr.Version.ID)
	if err := publish(); err != nil {
		t.Error(err)
	}
}

func TestConcurrentPublishAutomaticVersion(t *testing.T) {
	const pods = 8
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	release := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	publish, results := publishesAutomatic(t, db, m, req), make(chan error, pods)
	for range pods {
		go func() { results <- publish() }()
	}
	waitForLocks(t, db, pods)
	release()
	for range pods {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	wantAutomaticCurrent(t, db, pr, req)
	wantVersions(t, db, 2)
}

// The publication and a change by a person wait for the same row, once in each order,
// and only the first one succeeds.
func TestPublishAutomaticVersionRacesChange(t *testing.T) {
	for name, tt := range map[string]struct{ refused, late error }{
		"close":       {pulls.ErrClosed, pulls.ErrStale},
		"refresh":     {pulls.ErrStale, pulls.ErrStale},
		"publication": {pulls.ErrStale, pulls.ErrSuperseded},
		"merge":       {pulls.ErrMerging, pulls.ErrStale},
	} {
		for order, changeFirst := range map[string]bool{"change first": true, "publication first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				db, _ := newDatabase(t)
				pr := mustOpenRegistered(t, db)
				change := func(db *sql.DB) error { return reserve(t.Context(), db, pr) }
				if name != "merge" {
					change = changes[name](t, db, pr)
				}
				run := func() error { return change(db) }
				m := sourceMove(pr.ID, pr.Version.ID, 7)
				req := mustReserveAutomatic(t, db, m)
				row := automaticRows(t, db)
				publish := publishesAutomatic(t, db, m, req)
				lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
				if !changeFirst {
					if err, changeErr := inOrderAfter(t, db, lock, publish, run); err != nil || !errors.Is(changeErr, tt.late) {
						t.Errorf("got %v and %v, want only the publication and %v", err, changeErr, tt.late)
					}
					wantAutomaticCurrent(t, db, pr, req)
					return
				}
				if changeErr, err := inOrderAfter(t, db, lock, run, publish); changeErr != nil || !errors.Is(err, tt.refused) {
					t.Errorf("got %v and %v, want only the change and %v", changeErr, err, tt.refused)
				}
				if got := automaticRows(t, db); got != row {
					t.Errorf("the request changed from %s to %s", row, got)
				}
				wantUnpublished(t, db, "after the change", publish, tt.refused)
			})
		}
	}
}

// A pending merge leaves the request pending. After a canceled one the caller compares
// again, and the new report names the same move or a later one of the same version.
func TestPublishAutomaticVersionMerge(t *testing.T) {
	for name, tt := range map[string]struct {
		state string
		seq   uint64 // The last move in the report from after the merge.
		want  error
	}{
		"canceled":               {"open", 7, nil},
		"canceled, source moved": {"open", 8, pulls.ErrNotFound},
		"committed":              {"merged", 7, pulls.ErrMerged},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			pr := mustOpenRegistered(t, db)
			m := sourceMove(pr.ID, pr.Version.ID, 7)
			req := mustReserveAutomatic(t, db, m)
			publish := publishesAutomatic(t, db, m, req)
			mustReserve(t, db, pr)
			wantUnpublished(t, db, "pending merge", publish, pulls.ErrMerging)
			settle(t, db, pr.ID, tt.state)
			if got := mustGet(t, db, pr.ID).Version.ID; got != pr.Version.ID {
				t.Fatalf("the merge changed the current version to %s", got)
			}

			if tt.state == "open" {
				wantUnpublished(t, db, "report from before the merge", publish, pulls.ErrReportOutdated)
			}

			fresh := sourceMove(pr.ID, pr.Version.ID, tt.seq)
			if tt.want != nil {
				wantUnpublished(t, db, "new report", publishesAutomatic(t, db, fresh, req), tt.want)
			}
			if tt.state != "open" {
				return
			}
			current := mustReserveAutomatic(t, db, fresh)
			if moved := current != req; moved != (tt.seq != m.SourceSeq) {
				t.Fatalf("the new report got the request %+v, the first one %+v", current, req)
			}
			if current != req {
				wantUnpublished(t, db, "earlier request", publishesAutomatic(t, db, fresh, req), pulls.ErrMismatch)
			}

			claimed, canceled, err := pulls.ClaimAutomaticSend(t.Context(), db, fresh)
			if err != nil || claimed != current {
				t.Fatalf("claim: got %+v, %v, want %+v", claimed, err, current)
			}
			fresh.CanceledMerges = canceled
			if err := publishesAutomatic(t, db, fresh, claimed)(); err != nil {
				t.Fatal(err)
			}
			wantAutomaticCurrent(t, db, pr, current)
			wantVersions(t, db, 2)
		})
	}
}

// The publication waits for the lock that the cancellation holds, and then sees that the
// merge was canceled.
func TestPublishAutomaticVersionRacesCancellation(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	got := receipt(mustReserveMerge(t, db, merging(pr)), receiptCanceled)
	lock := holding(t, db, `SELECT FROM margit_collaboration.pull_requests WHERE id = $1 FOR UPDATE`, pr.ID)
	cancel := func() error { return pulls.SettleMerge(t.Context(), db, got) }
	publish := publishesAutomatic(t, db, m, req)
	if cancelErr, err := inOrderAfter(t, db, lock, cancel, publish); cancelErr != nil || !errors.Is(err, pulls.ErrReportOutdated) {
		t.Errorf("got %v and %v, want only the cancellation and ErrReportOutdated", cancelErr, err)
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("the pull request changed from %+v to %+v", pr, got)
	}
	m.CanceledMerges = 1
	if err := publishesAutomatic(t, db, m, req)(); err != nil {
		t.Fatal(err)
	}
	wantAutomaticCurrent(t, db, pr, req)
}

// The last write of the transaction fails, so nothing before it may stay.
func TestPublishAutomaticVersionRollsBack(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	publish := publishesAutomatic(t, db, m, req)
	exec(t, db, `ALTER TABLE margit_collaboration.automatic_version_requests
ADD CONSTRAINT refuse_publication CHECK (state <> 'published') NOT VALID`)
	wantUnpublished(t, db, "failed", publish, nil)
	exec(t, db, `ALTER TABLE margit_collaboration.automatic_version_requests DROP CONSTRAINT refuse_publication`)
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	wantAutomaticCurrent(t, db, pr, req)
}

func TestPublishAutomaticVersionLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, db, m)
	faulty, lost := losingCommits(t, cfg)
	if err := publishesAutomatic(t, faulty, m, req)(); err == nil {
		t.Error("got no error without a reply to the commit")
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	wantAutomaticCurrent(t, db, pr, req)
	wantRepeated(t, db, "retry", publishesAutomatic(t, db, m, req))
}

// Besides what reserving needs, a publication needs only the three grants that
// docs/architecture.md names.
func TestPublishAutomaticVersionRole(t *testing.T) {
	db, cfg := newDatabase(t)
	pr := mustOpenRegistered(t, db)
	serve := registeringRole(t, db, cfg)
	var role string
	if err := serve.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	exec(t, db, "GRANT SELECT, INSERT ON margit_collaboration.automatic_version_requests TO "+role)
	exec(t, db, "GRANT SELECT (org, repo) ON margit_collaboration.pull_requests TO "+role)
	m := sourceMove(pr.ID, pr.Version.ID, 7)
	req := mustReserveAutomatic(t, serve, m)
	publish := publishesAutomatic(t, serve, m, req)
	for _, grant := range []string{
		"INSERT (automatic_source_seq) ON margit_collaboration.pull_request_versions",
		"UPDATE (state) ON margit_collaboration.automatic_version_requests",
		"SELECT (repository_id, pull_request_id, version_id, state) ON margit_collaboration.merge_operations",
	} {
		wantUnpublished(t, db, "without "+grant, publish, nil)
		exec(t, db, "GRANT "+grant+" TO "+role)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	wantAutomaticCurrent(t, db, pr, req)
}
