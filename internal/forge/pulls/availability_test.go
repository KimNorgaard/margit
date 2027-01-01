package pulls_test

import (
	"errors"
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
