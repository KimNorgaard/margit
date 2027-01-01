package collabdb

import (
	"context"
	"errors"
	"testing"
)

func TestEnrollment(t *testing.T) {
	for _, ids := range [][]string{{""}, {"invalid"}, {"81JF0000000000000000000001"}, {replayRepo, replayRepo}} {
		if _, err := WithEnrollment(t.Context(), ids); err == nil {
			t.Errorf("accepted %q", ids)
		}
	}
}

func TestRepositoryAvailability(t *testing.T) {
	const other = "01JF0000000000000000000004"
	db := bootstrapped(t)
	plain := t.Context()
	ids := []string{replayRepo}
	configured, err := WithEnrollment(plain, ids)
	if err != nil {
		t.Fatal(err)
	}
	ids[0] = other
	check := func(ctx context.Context, id string, want error) {
		t.Helper()
		if err := CheckRepository(ctx, db, id); !errors.Is(err, want) {
			t.Fatalf("repository %q: %v, want %v", id, err, want)
		}
	}
	check(plain, replayRepo, nil)
	check(plain, "", ErrUnavailable)
	if err := CheckRepository(configured, db, replayRepo); err == nil {
		t.Fatal("admitted without projection schema")
	}
	wantErr(t, "install", BootstrapProjection(plain, db), nil)
	check(configured, replayRepo, ErrUnavailable)
	check(plain, replayRepo, nil)
	exec(t, db, `SELECT margit_projection.operate('enroll','01JF0000000000000000000001',NULL,NULL,'01JF0000000000000000000002',false)`)
	check(configured, replayRepo, ErrUnavailable)
	check(configured, other, nil)
	exec(t, db, `UPDATE margit_projection.control SET target_seq=1,target_id='v1:'||repeat('a',96),
 cursor_seq=1,cursor_id='v1:'||repeat('a',96)`)
	check(configured, replayRepo, ErrUnavailable)
	exec(t, db, `SELECT margit_projection.operate('open',repository_id,state,generation,NULL,true) FROM margit_projection.control`)
	check(configured, replayRepo, nil)
	check(plain, replayRepo, ErrUnavailable)
	// The index can lag without withholding collaboration.
	exec(t, db, capture)
	check(configured, replayRepo, nil)
	exec(t, db, `SELECT margit_projection.block_if_current(repository_id,generation,'01JF0000000000000000000003') FROM margit_projection.control`)
	check(configured, replayRepo, ErrUnavailable)
	check(plain, replayRepo, ErrUnavailable)
	check(configured, other, nil)
	exec(t, db, `DELETE FROM margit_projection.schema_version`)
	for _, id := range []string{replayRepo, other} {
		if err := CheckRepository(configured, db, id); err == nil {
			t.Errorf("admitted %s without version", id)
		}
	}
	canceled, cancel := context.WithCancel(plain)
	cancel()
	check(canceled, other, context.Canceled)
}
