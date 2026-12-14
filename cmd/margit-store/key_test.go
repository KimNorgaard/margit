package main

import (
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/usecases/revokekey"
)

func TestReportMarksNewest(t *testing.T) {
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	p := &revokekey.Plan{Later: []revokekey.Message{
		{Scope: "r1", Key: "repos/r1/wal/1", LastModified: at},
		{Scope: "r1", Key: "repos/r1/wal/2", LastModified: at, Newest: true},
	}}
	var b strings.Builder
	if err := report(&b, p); err != nil {
		t.Fatal(err)
	}
	want := "not endorsed r1: repos/r1/wal/1, stored 2026-12-14T12:00:00Z\n" +
		"not endorsed r1: repos/r1/wal/2, stored 2026-12-14T12:00:00Z, newest entry: pods will refuse the repository\n"
	if b.String() != want {
		t.Errorf("report = %q, want %q", b.String(), want)
	}
}
