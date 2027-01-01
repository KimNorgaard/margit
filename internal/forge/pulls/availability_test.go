package pulls_test

import (
	"database/sql"
	"errors"
	"net/http"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

func TestProjectionDefersJobs(t *testing.T) {
	db, _ := newDatabase(t)
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	ctx, err := collabdb.WithEnrollment(t.Context(), []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	s := newRegisteringStorage()
	_, req := movedAt11(t, db, s)
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	if _, err := s.page(ctx, db, pulls.OpenVersionCursor{}, 100); !errors.Is(err, collabdb.ErrUnavailable) {
		t.Fatalf("poll: %v", err)
	}
	if err := s.poll().Continue(ctx, db, pendingNow(t, db, req)); !errors.Is(err, collabdb.ErrUnavailable) {
		t.Fatalf("continue: %v", err)
	}
	if len(s.asked) != 0 {
		t.Fatal("asked storage while rebuilding")
	}
	s.wantSent(t, "rebuilding")
	exec(t, db, `UPDATE margit_projection.control SET target_seq=1,target_id='v1:'||repeat('a',96),cursor_seq=1,cursor_id='v1:'||repeat('a',96)`)
	exec(t, db, `SELECT margit_projection.operate('open',repository_id,state,generation,NULL,true) FROM margit_projection.control`)
	if err := s.poll().Continue(ctx, db, pendingNow(t, db, req)); err != nil {
		t.Fatal(err)
	}
	s.wantSent(t, "open", req)
}

func TestProjectionDefersRecovery(t *testing.T) {
	db, _ := newDatabase(t)
	x := newRecovery(t, db)
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	x.stays("enrollment mismatch", "", "")
}

func TestProjectionRetries(t *testing.T) {
	block := func(t *testing.T, db *sql.DB) {
		t.Helper()
		if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	}
	t.Run("line comment", func(t *testing.T) {
		db, _ := newDatabase(t)
		pr := mustOpen(t, db, request())
		a := lineAPI(t, db, pr)
		a.want(a.lineComment(pr, "new", "new", 2), http.StatusCreated)
		block(t, db)
		a.want(a.lineComment(pr, "new", "new", 2), http.StatusServiceUnavailable)
	})
	t.Run("pending browser merge", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newBrowserMerger(t, db)
		x.mustPost(aliceToken, "form-1", 1)
		block(t, db)
		if err := x.post(aliceToken, mergePost(x.id, x.version, "form-1")); !errors.Is(err, collabdb.ErrUnavailable) {
			t.Fatalf("retry: %v", err)
		}
	})
	t.Run("canceled merge", func(t *testing.T) {
		db, _ := newDatabase(t)
		x := newMerger(t, db)
		x.m.send = func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, x.m.hold(x.m.last(), receiptCanceled))
		}
		x.answers("canceled", x.request("merge-1"), http.StatusConflict, mergeEnded)
		block(t, db)
		x.a.want(x.request("merge-1"), http.StatusServiceUnavailable)
	})
}

func TestProjectionRecords(t *testing.T) {
	db, _ := newDatabase(t)
	ctx := t.Context()
	pr := mustOpenRegistered(t, db)
	a := newApprovalPod(t, db, pr)
	before := countRecords(t, db)
	if err := collabdb.BootstrapProjection(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, collabdb.ErrUnavailable) {
			t.Errorf("%s: got %v, want unavailable", name, err)
		}
	}
	_, err := pulls.Get(ctx, db, repo, pr.ID)
	check("get", err)
	_, err = pulls.GetVersion(ctx, db, repo, pr.ID, pr.Version.ID)
	check("version", err)
	_, _, _, err = pulls.ListVersions(ctx, db, repo, pr.ID, "", 10)
	check("versions", err)
	_, _, err = pulls.ListComments(ctx, db, comment(pr).Version, "", 10)
	check("comments", err)
	_, err = pulls.PendingBrowserMerge(ctx, db, repo, pr.ID, pr.Opener)
	check("pending", err)
	_, _, err = pulls.StartRefresh(ctx, db, refreshing(pr))
	check("refresh", err)
	_, err = pulls.AddComment(ctx, db, comment(pr))
	check("comment", err)
	_, err = pulls.EditDescription(ctx, db, editing(pr, "edit"))
	check("edit", err)
	_, err = pulls.Close(ctx, db, closing(pr))
	check("close", err)
	a.want(a.post(reviewToken, a.body), http.StatusServiceUnavailable)
	if after := countRecords(t, db); after != before {
		t.Errorf("records changed from %+v to %+v", before, after)
	}
}
