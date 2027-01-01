package collabdb

import (
	"context"
	"database/sql"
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
	page := func(ctx context.Context, want bool) {
		t.Helper()
		err := Read(ctx, db, func(tx *sql.Tx) error {
			got, err := AvailableRepositories(ctx, tx, []string{replayRepo, other, replayRepo})
			if err == nil && (len(got) != 2 || got[replayRepo] != want || !got[other]) {
				t.Errorf("page: %v, want repository available=%t and other available", got, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	page(plain, true)
	page(configured, false)
	check(plain, replayRepo, nil)
	check(plain, "", ErrUnavailable)
	if err := CheckRepository(configured, db, replayRepo); err == nil {
		t.Fatal("admitted without projection schema")
	}
	wantErr(t, "install", BootstrapProjection(plain, db), nil)
	check(configured, replayRepo, ErrUnavailable)
	page(configured, false)
	check(plain, replayRepo, nil)
	exec(t, db, `SELECT margit_projection.operate('enroll','01JF0000000000000000000001',NULL,NULL,'01JF0000000000000000000002',false)`)
	check(configured, replayRepo, ErrUnavailable)
	page(configured, false)
	check(configured, other, nil)
	exec(t, db, `UPDATE margit_projection.control SET target_seq=1,target_id='v1:'||repeat('a',96),
 cursor_seq=1,cursor_id='v1:'||repeat('a',96)`)
	check(configured, replayRepo, ErrUnavailable)
	page(configured, false)
	exec(t, db, `SELECT margit_projection.operate('open',repository_id,state,generation,NULL,true) FROM margit_projection.control`)
	check(configured, replayRepo, nil)
	page(configured, true)
	check(plain, replayRepo, ErrUnavailable)
	page(plain, false)
	// The index can lag without withholding collaboration.
	exec(t, db, capture)
	check(configured, replayRepo, nil)
	page(configured, true)
	exec(t, db, `SELECT margit_projection.block_if_current(repository_id,generation,'01JF0000000000000000000003') FROM margit_projection.control`)
	check(configured, replayRepo, ErrUnavailable)
	page(configured, false)
	check(plain, replayRepo, ErrUnavailable)
	page(plain, false)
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
