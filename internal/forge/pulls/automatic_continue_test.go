package pulls_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// registeringStorage also registers automatic versions as storage does. It gives each one
// a sequence after the last move of its source.
type registeringStorage struct {
	*movingStorage
	sent []pulls.AutomaticRequest

	// during runs after storage has its answer to a send and before the forge gets it. Its
	// error, if any, replaces the answer.
	during func(context.Context, pulls.AutomaticRequest) error
}

func newRegisteringStorage() *registeringStorage {
	return &registeringStorage{movingStorage: newMovingStorage()}
}

func refusal(code string) error { return &client.Error{StatusCode: http.StatusConflict, Code: code} }

func (s *registeringStorage) register(ctx context.Context, req pulls.AutomaticRequest) (pulls.AutomaticAnswer, error) {
	first := !slices.Contains(s.sent, req)
	s.sent = append(s.sent, req)
	_, registered := s.registered[req.VersionID]
	last := s.source[req.PullRequestID]
	got, err := automaticAnswer(), error(nil)
	switch {
	case registered && !first:
	case last > req.SourceSeq:
		got, err = pulls.AutomaticAnswer{}, refusal("superseded")
	case last < req.SourceSeq:
		got, err = pulls.AutomaticAnswer{}, refusal("source_seq_ahead")
	default:
		s.registered[req.VersionID] = last + 1
	}
	if s.during != nil {
		if err := s.during(ctx, req); err != nil {
			return pulls.AutomaticAnswer{}, err
		}
	}
	return got, err
}

func (s *registeringStorage) poll() pulls.SourcePoll {
	return pulls.SourcePoll{ForgeClientID: "forge-1", Moved: s.moved, Register: s.register}
}

// pendingNow lists req as it is now.
func pendingNow(t *testing.T, db *sql.DB, req pulls.AutomaticRequest) pulls.PendingAutomaticRequest {
	t.Helper()
	reqs, _ := mustPendingAutomatic(t, db, pulls.AutomaticCursor{}, 100)
	for _, r := range reqs {
		if r.AutomaticRequest == req {
			return r
		}
	}
	t.Fatalf("%+v is not in the list %+v", req, reqs)
	return pulls.PendingAutomaticRequest{}
}

// mustContinue continues req once, and forgets the earlier questions.
func (s *registeringStorage) mustContinue(t *testing.T, db *sql.DB, req pulls.AutomaticRequest) {
	t.Helper()
	s.asked = nil
	if err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req)); err != nil {
		t.Fatalf("Continue: %v", err)
	}
}

func (s *registeringStorage) wantSent(t *testing.T, name string, want ...pulls.AutomaticRequest) {
	t.Helper()
	if !slices.Equal(s.sent, want) {
		t.Errorf("%s: sent %+v, want %+v", name, s.sent, want)
	}
}

func wantRequestState(t *testing.T, db *sql.DB, name string, req pulls.AutomaticRequest, want string) {
	t.Helper()
	var got string
	if err := db.QueryRowContext(t.Context(), `SELECT state FROM margit_collaboration.automatic_version_requests WHERE version_id = $1`, req.VersionID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%s: the request is %s, want %s", name, got, want)
	}
}

// movedAt11 opens a pull request whose source last moved at 11, with a request for that move.
func movedAt11(t *testing.T, db *sql.DB, s *registeringStorage) (pulls.PullRequest, pulls.AutomaticRequest) {
	t.Helper()
	pr := mustOpenRegistered(t, db)
	s.source[pr.ID] = 11
	return pr, mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 11))
}

// The recorded request goes out once, after its claim was committed, and its answer is
// published. The pool has one connection, so a transaction that stayed open during a
// request to storage would make the query in it time out.
func TestContinue(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	pr, req := movedAt11(t, db, s)
	setRepositoryName(t, db, "acme", "renamed")
	db.SetMaxOpenConns(1)

	var steps []string
	step := func(ctx context.Context, name string) error {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		var claimed bool
		err := db.QueryRowContext(ctx, `
SELECT next_send_at > clock_timestamp() AND retry_wait_seconds = 20
FROM margit_collaboration.automatic_version_requests`).Scan(&claimed)
		steps = append(steps, fmt.Sprintf("%s, claimed %t", name, claimed))
		return err
	}
	s.before = func(ctx context.Context, _ pulls.MovedScope) error { return step(ctx, "asked") }
	s.during = func(ctx context.Context, _ pulls.AutomaticRequest) error { return step(ctx, "sent") }
	s.mustContinue(t, db, req)

	if want := []string{"asked, claimed false", "sent, claimed true", "asked, claimed true"}; !slices.Equal(steps, want) {
		t.Errorf("got the steps %q, want %q", steps, want)
	}
	s.wantSent(t, "published", req)
	scope := pulls.MovedScope{RepositoryID: repo, Org: "acme", Repo: "app", Marker: marker}
	ref := openVersionOf(pr, pr.Version.ID).Version
	if got := s.asked[scope]; len(s.asked) != 1 || !slices.Equal(got, []pulls.VersionRef{ref, ref}) {
		t.Errorf("asked %+v, want twice about %+v in %+v", s.asked, ref, scope)
	}
	wantAutomaticCurrent(t, db, pr, req)
	wantMoves(t, db, "published")
}

// Only superseded ends the request. Every other failure leaves it pending with the wait of
// the claim, and no text from storage gets into the error.
func TestContinueRefused(t *testing.T) {
	const secret = "01JP-secret"
	conflict := func(code string) *client.Error {
		return &client.Error{StatusCode: http.StatusConflict, Code: code, Message: secret}
	}
	for name, tt := range map[string]struct {
		err   error
		state string
		text  string
	}{
		"superseded":          {conflict("superseded"), "ended", ""},
		"wrong credential":    {fmt.Errorf("%w: %s", pulls.ErrOtherClient, secret), "pending", pulls.ErrOtherClient.Error()},
		"manifest too large":  {conflict("manifest_too_large"), "pending", "status 409"},
		"sequence ahead":      {conflict("source_seq_ahead"), "pending", "status 409"},
		"no code":             {conflict(""), "pending", "status 409"},
		"superseded, unknown": {fmt.Errorf("%w: %w", client.ErrOutcomeUnknown, conflict("superseded")), "pending", "status 409"},
		"superseded, not 409": {&client.Error{StatusCode: http.StatusServiceUnavailable, Code: "superseded", Message: secret}, "pending", "status 503"},
		"superseded as text":  {errors.New("superseded " + secret), "pending", "no valid answer"},
		"no answer":           {context.DeadlineExceeded, "pending", "took too long"},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			pr, req := movedAt11(t, db, s)
			s.during = func(context.Context, pulls.AutomaticRequest) error { return tt.err }
			err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req))
			if errors.Is(tt.err, pulls.ErrOtherClient) && !errors.Is(err, pulls.ErrOtherClient) {
				t.Errorf("got %v, want ErrOtherClient", err)
			}
			if (err == nil) != (tt.text == "") || err != nil && (!strings.Contains(err.Error(), tt.text) || strings.Contains(err.Error(), secret)) {
				t.Errorf("got %v, want an error with %q and without storage's text", err, tt.text)
			}
			wantRequestState(t, db, name, req, tt.state)
			s.wantSent(t, name, req)
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("the pull request changed from %+v to %+v", pr, got)
			}
			if tt.state == "ended" {
				return
			}

			s.mustContinue(t, db, req)
			s.wantSent(t, "not due", req)
			if s.asked != nil {
				t.Errorf("asked %+v before the request was due", s.asked)
			}
			s.during = nil
			makeDue(t, db)
			s.mustContinue(t, db, req)
			s.wantSent(t, "due", req, req)
			wantAutomaticCurrent(t, db, pr, req)
		})
	}
}

// Nothing is sent if the report fails, is about another version or is from before the
// move, or if the commit of the claim got no reply.
func TestContinueSendsNothing(t *testing.T) {
	db, cfg := newDatabase(t)
	s := newRegisteringStorage()
	pr, req := movedAt11(t, db, s)
	r := pendingNow(t, db, req)
	row := automaticRows(t, db)

	failed := errors.New("secret")
	s.before = func(context.Context, pulls.MovedScope) error { return failed }
	if err := s.poll().Continue(t.Context(), db, r); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("no report: got %v, want an error without storage's text", err)
	}
	s.before = nil
	for name, change := range map[string]func(*pulls.MovedVersion){
		"other version": func(v *pulls.MovedVersion) { v.Version.VersionID = alice },
		"earlier move":  func(v *pulls.MovedVersion) { v.SourceSeq = 10 },
		"before move":   func(v *pulls.MovedVersion) { v.SourceMoved, v.SourceSeq = false, 5 },

		// The request exists because storage reported the opposite.
		"no move": func(v *pulls.MovedVersion) { v.SourceMoved = false },
	} {
		s.change = func(_ pulls.MovedScope, report *pulls.MovedReport) { change(&report.Versions[0]) }
		if err := s.poll().Continue(t.Context(), db, r); err == nil {
			t.Errorf("%s: got no error", name)
		}
	}
	s.change = nil

	other := s.poll()
	other.ForgeClientID = "forge-2"
	if err := other.Continue(t.Context(), db, r); !errors.Is(err, pulls.ErrOtherClient) {
		t.Errorf("other client: got %v, want ErrOtherClient", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.poll().Continue(ctx, db, r); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: got %v, want the cancellation", err)
	}
	if got := automaticRows(t, db); got != row {
		t.Errorf("the request changed from %s to %s", row, got)
	}

	faulty, lost := losingCommits(t, cfg)
	if err := s.poll().Continue(t.Context(), faulty, r); err == nil || err.Error() != "pulls: the database failed" || !lost.Load() {
		t.Errorf("claim without a reply: got %v, lost %t, want a fixed error", err, lost.Load())
	}
	s.wantSent(t, "failures")

	// The claim was committed, so its wait counts.
	s.mustContinue(t, db, req)
	s.wantSent(t, "not due")
	makeDue(t, db)
	s.mustContinue(t, db, req)
	s.wantSent(t, "due", req)
	wantAutomaticCurrent(t, db, pr, req)
}

// Storage registers the version, but its reply is lost. The next send repeats the request
// and gets the first answer.
func TestContinueLostReply(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	pr, req := movedAt11(t, db, s)
	s.during = func(context.Context, pulls.AutomaticRequest) error { return client.ErrOutcomeUnknown }
	if err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req)); err == nil {
		t.Error("got no error for a lost reply")
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("the pull request changed to %+v without an answer", got)
	}
	s.during = nil
	makeDue(t, db)
	s.mustContinue(t, db, req)
	s.wantSent(t, "both", req, req)
	wantAutomaticCurrent(t, db, pr, req)
	wantVersions(t, db, 2)
}

// The reply is lost, and the source moves again. Storage repeats its first answer to the
// earlier request, which isn't published. The version for the later move ends it.
func TestContinueLostReplyThenPush(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	pr, req := movedAt11(t, db, s)
	s.during = func(context.Context, pulls.AutomaticRequest) error {
		s.source[pr.ID] = 13
		return client.ErrOutcomeUnknown
	}
	if err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req)); err == nil {
		t.Error("got no error for a lost reply")
	}
	s.during = nil
	later := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 13))
	makeDue(t, db)
	s.mustContinue(t, db, req)
	s.wantSent(t, "earlier request", req, req)
	wantRequestState(t, db, "first answer", req, "pending")
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("the earlier answer changed the pull request to %+v", got)
	}

	s.mustContinue(t, db, later)
	wantAutomaticCurrent(t, db, pr, later)
	s.mustContinue(t, db, req)
	s.wantSent(t, "all", req, req, later)
	if s.asked != nil {
		t.Errorf("asked %+v about a request that a published version ends", s.asked)
	}
	wantRequestState(t, db, "later version", req, "ended")
}

// A pending merge stops everything. After it was canceled a new report finds the push from
// during the merge. The earlier request alone is claimed, and storage refuses it.
func TestContinueMergeCanceledThenPush(t *testing.T) {
	db, _ := newDatabase(t)
	s := newRegisteringStorage()
	pr, req := movedAt11(t, db, s)
	open := pendingNow(t, db, req)
	mustReserve(t, db, pr)
	row := automaticRows(t, db)
	for name, r := range map[string]pulls.PendingAutomaticRequest{"merging": pendingNow(t, db, req), "listed before": open} {
		if err := s.poll().Continue(t.Context(), db, r); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := automaticRows(t, db); got != row || s.asked != nil {
		t.Errorf("pending merge: asked %+v, and the request changed from %s to %s", s.asked, row, got)
	}

	s.source[pr.ID] = 12
	settle(t, db, pr.ID, "open")
	later := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, 12))
	s.mustContinue(t, db, req)
	s.wantSent(t, "earlier request", req)
	wantRequestState(t, db, "earlier request", req, "ended")
	if !pendingNow(t, db, later).Due {
		t.Error("the later request was claimed too")
	}
	if got := mustGet(t, db, pr.ID); got != pr {
		t.Errorf("the refusal changed the pull request to %+v", got)
	}
	s.mustContinue(t, db, later)
	s.wantSent(t, "both", req, later)
	wantAutomaticCurrent(t, db, pr, later)
}

// The source moves during a send that succeeds, with or without a merge that starts and is
// canceled then. The answer is for an earlier move than the new report, so it isn't
// published.
func TestContinuePushDuringSend(t *testing.T) {
	for name, merge := range map[string]bool{"push": false, "canceled merge and push": true} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			pr, req := movedAt11(t, db, s)
			s.during = func(context.Context, pulls.AutomaticRequest) error {
				if merge {
					mustReserve(t, db, pr)
				}
				s.source[pr.ID] = 13
				if merge {
					settle(t, db, pr.ID, "open")
				}
				return nil
			}
			s.mustContinue(t, db, req)
			s.wantSent(t, name, req)
			wantRequestState(t, db, name, req, "pending")
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("the pull request changed from %+v to %+v", pr, got)
			}
		})
	}
}

// A merge starts and is canceled while the second report is on its way. The report is from
// before the merge and still names the move in the request, but it isn't published, whether
// or not the source moved during the merge. Only a later report can lead to a publication.
func TestContinueMergeCanceledDuringReport(t *testing.T) {
	for name, tt := range map[string]struct {
		last  uint64 // the last move after the merge
		state string // of the request after the next round
	}{
		"source moved": {13, "pending"},
		"no move":      {11, "published"},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			pr, req := movedAt11(t, db, s)

			// A merge that was canceled before the claim stops nothing.
			mustReserve(t, db, pr)
			settle(t, db, pr.ID, "open")

			merge := merging(pr)
			merge.IdempotencyKey = "merge-2"
			reports := 0
			s.change = func(pulls.MovedScope, *pulls.MovedReport) {
				if reports++; reports != 2 {
					return
				}
				mustReserveMerge(t, db, merge)
				other := sourceMove(pr.ID, pr.Version.ID, 11)
				other.CanceledMerges = 1
				wantUnpublished(t, db, "another pod during the merge", publishesAutomatic(t, db, other, req), pulls.ErrMerging)
				s.source[pr.ID] = tt.last
				settle(t, db, pr.ID, "open")
			}
			s.mustContinue(t, db, req)
			if reports != 2 {
				t.Fatalf("got %d reports, want 2", reports)
			}
			wantRequestState(t, db, "old report", req, "pending")
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Fatalf("the old report changed the pull request from %+v to %+v", pr, got)
			}

			makeDue(t, db)
			s.mustContinue(t, db, req)
			s.wantSent(t, "both rounds", req, req)
			wantRequestState(t, db, "new report", req, tt.state)
			if tt.state == "published" {
				wantAutomaticCurrent(t, db, pr, req)
				return
			}
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("the earlier answer changed the pull request from %+v to %+v", pr, got)
			}
			later := mustReserveAutomatic(t, db, sourceMove(pr.ID, pr.Version.ID, tt.last))
			s.mustContinue(t, db, later)
			wantAutomaticCurrent(t, db, pr, later)
		})
	}
}

// The first report names a later move, and storage repeats its first answer to the earlier
// request. A second report that goes back to the move in the request is refused, and so is
// any other that contradicts the first one.
func TestContinueContradictoryReport(t *testing.T) {
	for name, change := range map[string]func(*pulls.MovedVersion){
		"earlier source move":    func(v *pulls.MovedVersion) { v.SourceSeq = 11 },
		"source didn't move":     func(v *pulls.MovedVersion) { v.SourceMoved = false },
		"earlier target move":    func(v *pulls.MovedVersion) { v.TargetSeq-- },
		"target moved at no seq": func(v *pulls.MovedVersion) { v.TargetMoved = true },
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			pr, req := movedAt11(t, db, s)
			s.during = func(context.Context, pulls.AutomaticRequest) error {
				s.source[pr.ID] = 13
				return client.ErrOutcomeUnknown
			}
			if err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req)); err == nil {
				t.Fatal("got no error for a lost reply")
			}
			s.during = nil
			makeDue(t, db)

			reports := 0
			s.change = func(_ pulls.MovedScope, report *pulls.MovedReport) {
				if reports++; reports == 2 {
					change(&report.Versions[0])
				}
			}
			if err := s.poll().Continue(t.Context(), db, pendingNow(t, db, req)); err == nil || !strings.Contains(err.Error(), "doesn't match") {
				t.Errorf("got %v, want an error about the report", err)
			}
			s.wantSent(t, name, req, req)
			wantRequestState(t, db, name, req, "pending")
			if got := mustGet(t, db, pr.ID); got != pr {
				t.Errorf("the pull request changed from %+v to %+v", pr, got)
			}
		})
	}
}

// A close, a merge or a person's refresh during a send that succeeds stops the publication.
// The next round continues with what the pull request is then.
func TestContinueChangeDuringSend(t *testing.T) {
	for name, tt := range map[string]struct {
		change     func(*testing.T, *sql.DB, *registeringStorage, pulls.PullRequest)
		state      string // of the request after the next round
		sends      int
		publishes  bool
		noQuestion bool // in the next round
	}{
		"close": {change: func(t *testing.T, db *sql.DB, _ *registeringStorage, pr pulls.PullRequest) {
			t.Helper()
			mustClose(t, db, closing(pr))
		}, state: "ended", sends: 1, noQuestion: true},
		"pending merge": {change: func(t *testing.T, db *sql.DB, _ *registeringStorage, pr pulls.PullRequest) {
			t.Helper()
			mustReserve(t, db, pr)
		}, state: "pending", sends: 1, noQuestion: true},

		// Storage registered the person's version before the move, so the first answer
		// still belongs after it.
		"refresh from before the move": {change: func(t *testing.T, db *sql.DB, s *registeringStorage, pr pulls.PullRequest) {
			t.Helper()
			s.registered[refreshRegistered(t, db, pr, pr.Version.ID).Version.ID] = 10
		}, state: "published", sends: 2, publishes: true},
		"refresh from after the move": {change: func(t *testing.T, db *sql.DB, s *registeringStorage, pr pulls.PullRequest) {
			t.Helper()
			s.registered[refreshRegistered(t, db, pr, pr.Version.ID).Version.ID] = 14
		}, state: "ended", sends: 1},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			s := newRegisteringStorage()
			pr, req := movedAt11(t, db, s)
			s.during = func(context.Context, pulls.AutomaticRequest) error {
				tt.change(t, db, s, pr)
				return nil
			}
			s.mustContinue(t, db, req)
			wantRequestState(t, db, "after the change", req, "pending")
			changed := mustGet(t, db, pr.ID)
			if changed.Version.ID == req.VersionID {
				t.Fatal("the answer was published over the change")
			}

			s.during = nil
			makeDue(t, db)
			s.mustContinue(t, db, req)
			wantRequestState(t, db, "next round", req, tt.state)
			if len(s.sent) != tt.sends || slices.ContainsFunc(s.sent, func(r pulls.AutomaticRequest) bool { return r != req }) {
				t.Errorf("sent %+v, want %d times %+v", s.sent, tt.sends, req)
			}
			if (s.asked == nil) != tt.noQuestion {
				t.Errorf("the next round asked %+v, want no question: %t", s.asked, tt.noQuestion)
			}
			if tt.publishes {
				wantAutomaticCurrent(t, db, changed, req)
			} else if got := mustGet(t, db, pr.ID); got != changed {
				t.Errorf("the pull request changed from %+v to %+v", changed, got)
			}
		})
	}
}

// A closed or merged pull request ends its request without a question, even if it isn't due.
func TestContinueFinalState(t *testing.T) {
	for _, state := range []string{"closed", "merged"} {
		db, _ := newDatabase(t)
		s := newRegisteringStorage()
		pr, req := movedAt11(t, db, s)
		if err := claims(t, db, sourceMove(pr.ID, pr.Version.ID, 11))(); err != nil {
			t.Fatal(err)
		}
		setState(t, db, state)
		s.mustContinue(t, db, req)
		s.wantSent(t, state)
		wantRequestState(t, db, state, req, "ended")
		if s.asked != nil {
			t.Errorf("%s: asked %+v", state, s.asked)
		}
	}
}
