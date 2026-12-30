package status_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/status"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const statusKey = "compat/statuses/" + repoID + "/" + commit

func report(i int) status.Report {
	row := list(1).GetRows()[0]
	row.RequestId = fmt.Sprintf("%026d", i)
	return status.Report{RepoID: repoID, Commit: commit, Row: row, Recheck: func(context.Context) bool { return true }}
}

func snapshot(t *testing.T, s objectstore.Getter) status.Snapshot {
	t.Helper()
	got, err := status.Read(t.Context(), s, repoID, commit)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func seed(t *testing.T, s objectstore.Putter, m *margitv1.CommitStatuses) objectstore.Version {
	t.Helper()
	b := encode(t, m)
	v, err := s.Put(t.Context(), statusKey, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A store records one writer's attempts. A second writer can use Store
// directly between a lost reply and the read that resolves it.
type attempt struct {
	body []byte
	cond objectstore.Condition
	at   time.Time
}

type recordingStore struct {
	*fake.Store
	writes []attempt
	after  func()
}

func (s *recordingStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 10*time.Second {
		return "", errors.New("missing write deadline")
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	s.writes = append(s.writes, attempt{b, cond, time.Now()})
	v, err := s.Store.Put(ctx, key, bytes.NewReader(b), size, cond)
	if s.after != nil {
		s.after()
	}
	return v, err
}

func TestPublish(t *testing.T) {
	s := &recordingStore{Store: fake.New(nil)}
	m := list(30)
	extra := protowire.AppendVarint(protowire.AppendTag(nil, 100, protowire.VarintType), 7)
	m.ProtoReflect().SetUnknown(extra)
	m.GetRows()[28].ProtoReflect().SetUnknown(extra)
	v := seed(t, s.Store, m)
	r := report(31)
	if err := status.Publish(t.Context(), s, r); err != nil {
		t.Fatal(err)
	}
	if len(s.writes) != 1 || s.writes[0].cond != objectstore.IfMatch(v) {
		t.Fatal("update did not use the version read")
	}
	got := snapshot(t, s)
	if got.Version == v || bytes.Equal(got.Statuses.GetWriterToken(), m.GetWriterToken()) {
		t.Fatal("writer token reused")
	}
	m.WriterToken = got.Statuses.GetWriterToken()
	m.Rows = append([]*margitv1.CommitStatus{r.Row}, m.GetRows()[:29]...)
	if !proto.Equal(got.Statuses, m) {
		t.Fatal("wrong rows, order or unknown fields after eviction")
	}
}

// Both writers see absence. A throttled PUT can be retried on absence or
// overtaken by the other creation before it reads back.
func TestPublishRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(fmt.Errorf("429: %w", objectstore.ErrUnknownOutcome))})
		var ready, done sync.WaitGroup
		ready.Add(2)
		writers := [2]*recordingStore{{Store: s}, {Store: s}}
		for i, w := range writers {
			done.Go(func() {
				r := report(i + 1)
				var first sync.Once
				r.Recheck = func(context.Context) bool {
					first.Do(func() { ready.Done(); ready.Wait() })
					return true
				}
				if err := status.Publish(t.Context(), w, r); err != nil {
					t.Error(err)
				}
			})
		}
		done.Wait()
		got := snapshot(t, s).Statuses.GetRows()
		if len(got) != 2 {
			t.Fatalf("got %d rows", len(got))
		}
		if proto.Equal(got[0], report(2).Row) {
			got[0], got[1] = got[1], got[0]
		}
		if !proto.Equal(got[0], report(1).Row) || !proto.Equal(got[1], report(2).Row) {
			t.Fatalf("lost or duplicated a report: %v", got)
		}
		for _, w := range writers {
			if len(w.writes) == 0 || !w.writes[0].cond.IsCreateOnly() {
				t.Fatal("first write did not use create-only")
			}
		}
	})
}

func TestPublishResend(t *testing.T) {
	for _, initial := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			s := &recordingStore{Store: fake.New(nil)}
			if initial != 0 {
				seed(t, s.Store, list(initial))
			}
			s.Add(fake.Rule{Op: fake.OpPut, Times: 3, Fault: fake.Fail(objectstore.ErrPreconditionFailed)})
			r := report(2)
			checks := 0
			r.Recheck = func(context.Context) bool { checks++; return true }
			if err := status.Publish(t.Context(), s, r); err != nil || len(s.writes) != 4 || checks != 4 {
				t.Fatalf("after %d writes and %d rechecks: %v", len(s.writes), checks, err)
			}
			for i, w := range s.writes[1:] {
				first := s.writes[0]
				if w.cond != first.cond || !bytes.Equal(w.body, first.body) {
					t.Fatal("changed bytes or condition on resend")
				}
				maxWait := 500 * time.Millisecond << i
				if d := w.at.Sub(s.writes[i].at); d < maxWait/2 || d > maxWait {
					t.Errorf("resend %d waited %v", i+1, d)
				}
			}
		})
	}
}

func TestPublishLostReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault fake.Fault
		next  int
		want  error
	}{
		{"three later reports", fake.DropResponse(), 3, nil},
		{"proxy returned 412", fake.FailAfter(objectstore.ErrPreconditionFailed), 1, nil},
		{"last retained", fake.DropResponse(), 29, nil},
		{"evicted", fake.DropResponse(), 30, status.ErrUnknownOutcome},
		{"competing creation full", fake.Fail(objectstore.ErrUnknownOutcome), 30, status.ErrUnknownOutcome},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &recordingStore{Store: fake.New(nil)}
				s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: tc.fault})
				s.after = func() {
					for i := range tc.next {
						if err := status.Publish(t.Context(), s.Store, report(i+2)); err != nil {
							t.Fatal(err)
						}
					}
					s.Add(fake.Rule{Op: fake.OpGet, Times: 2, Fault: fake.Fail(errors.New("429"))})
				}
				r := report(1)
				checks := 0
				r.Recheck = func(context.Context) bool { checks++; return checks == 1 }
				err := status.Publish(t.Context(), s, r)
				if !errors.Is(err, tc.want) || len(s.writes) != 1 || checks != 1 {
					t.Fatalf("%d writes, %d rechecks: %v, want %v", len(s.writes), checks, err, tc.want)
				}
			})
		})
	}
}

func TestPublishRefused(t *testing.T) {
	local := errors.New("private backend details")
	for _, tc := range []struct {
		name string
		want error
		puts int
	}{
		{"nil callback", status.ErrDenied, 0},
		{"bad row", status.ErrCorrupt, 0},
		{"request ID reused", status.ErrCorrupt, 0},
		{"initial GET failed", status.ErrStore, 0},
		{"damaged object", status.ErrCorrupt, 0},
		{"overflow", status.ErrCorrupt, 0},
		{"first put failed", status.ErrStore, 1},
		{"revoked on resend", status.ErrUnknownOutcome, 1},
		{"revoked on retry", status.ErrDenied, 1},
		{"local error on resend", status.ErrUnknownOutcome, 2},
		{"exhausted", status.ErrUnknownOutcome, 4},
		{"corrupt read-back", status.ErrUnknownOutcome, 1},
		{"different row", status.ErrUnknownOutcome, 1},
		{"former first missing", status.ErrUnknownOutcome, 1},
		{"former first changed", status.ErrUnknownOutcome, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &recordingStore{Store: fake.New(nil)}
				r := report(1)
				fail := func(err error) { s.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(err)}) }
				switch tc.name {
				case "nil callback":
					r.Recheck = nil
				case "bad row":
					r.Row.State = "skipped"
				case "request ID reused":
					seed(t, s.Store, list(1))
				case "initial GET failed":
					s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(local)})
				case "damaged object":
					seed(t, s.Store, list(1))
					s.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Truncate(0)})
				case "overflow":
					m := list(1)
					m.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 65536-proto.Size(m)-5)))
					seed(t, s.Store, m)
					r = report(2)
				case "first put failed":
					fail(local)
				case "revoked on resend", "revoked on retry":
					r.Recheck = func(context.Context) bool {
						if len(s.writes) != 0 {
							return false
						}
						if tc.name == "revoked on retry" {
							seed(t, s.Store, list(1))
						}
						return true
					}
					r.Row = report(2).Row
					if tc.name == "revoked on resend" {
						fail(objectstore.ErrUnknownOutcome)
					}
				case "local error on resend":
					fail(objectstore.ErrUnknownOutcome)
					fail(local)
				case "exhausted":
					s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				case "corrupt read-back":
					s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.DropResponse()})
					s.Add(fake.Rule{Op: fake.OpGet, Skip: 1, Fault: fake.Truncate(0)})
				case "different row":
					fail(objectstore.ErrUnknownOutcome)
					r.Row.State = "failure"
					s.after = func() { seed(t, s.Store, list(1)) }
				case "former first missing", "former first changed":
					m := list(1)
					// The same unknown fields in a different order compare equal
					// under proto.Equal, but are not an exact match.
					m.GetRows()[0].ProtoReflect().SetUnknown([]byte{0x40, 1, 0x48, 1})
					seed(t, s.Store, m)
					r = report(40)
					fail(objectstore.ErrUnknownOutcome)
					s.after = func() {
						if tc.name == "former first missing" {
							for i := range 30 {
								if err := status.Publish(t.Context(), s.Store, report(i+2)); err != nil {
									t.Fatal(err)
								}
							}
							return
						}
						current := snapshot(t, s.Store)
						current.Statuses.GetRows()[0].ProtoReflect().SetUnknown([]byte{0x48, 1, 0x40, 1})
						b := encode(t, current.Statuses)
						if _, err := s.Store.Put(t.Context(), statusKey, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(current.Version)); err != nil {
							t.Fatal(err)
						}
					}
				}
				err := status.Publish(t.Context(), s, r)
				if !errors.Is(err, tc.want) || len(s.writes) != tc.puts || strings.Contains(err.Error(), "private") {
					t.Fatalf("%d sends: %v, want %d and %v", len(s.writes), err, tc.puts, tc.want)
				}
			})
		})
	}
}

func TestPublishDeadline(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
		wait time.Duration
	}{
		{"read-back", status.ErrUnknownOutcome, time.Minute},
		{"caller", status.ErrUnknownOutcome, 150 * time.Millisecond},
		{"recheck", status.ErrStore, time.Minute},
		{"retry window", status.ErrContention, 10 * time.Second},
		{"window during wait", status.ErrContention, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				s := &recordingStore{Store: fake.New(nil)}
				r := report(2)
				start := time.Now()
				switch tc.name {
				case "read-back":
					s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.DropResponse()})
					s.Add(fake.Rule{Op: fake.OpGet, Skip: 1, Fault: fake.Fail(errors.New("429"))})
				case "caller":
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.wait)
					defer cancel()
					s.Add(fake.Rule{Op: fake.OpPut, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
				case "recheck":
					r.Recheck = func(ctx context.Context) bool { <-ctx.Done(); return true }
				case "retry window", "window during wait":
					r.Recheck = func(context.Context) bool {
						seed(t, s.Store, list(1))
						if tc.name == "retry window" {
							time.Sleep(10 * time.Second)
						} else {
							time.Sleep(9900 * time.Millisecond)
						}
						return true
					}
				}
				err := status.Publish(ctx, s, r)
				d := time.Since(start)
				if !errors.Is(err, tc.want) || d < tc.wait || d > tc.wait+500*time.Millisecond || len(s.writes) > 1 {
					t.Fatalf("%d sends over %v: %v, want %v", len(s.writes), d, err, tc.want)
				}
			})
		})
	}
}

func TestPublishContention(t *testing.T) {
	for _, contests := range []int{1, 5, 6} {
		synctest.Test(t, func(t *testing.T) {
			s := &recordingStore{Store: fake.New(nil)}
			seed(t, s.Store, list(30))
			r := report(40)
			checks := 0
			r.Recheck = func(ctx context.Context) bool {
				checks++
				if checks <= contests {
					if err := status.Publish(ctx, s.Store, report(30+checks)); err != nil {
						t.Fatal(err)
					}
				}
				return true
			}
			var want error
			if contests > 5 {
				want = status.ErrContention
			}
			err := status.Publish(t.Context(), s, r)
			if !errors.Is(err, want) || len(s.writes) != min(contests+1, 6) || checks != len(s.writes) {
				t.Fatalf("%d sends and %d checks: %v, want %v", len(s.writes), checks, err, want)
			}
			tokens := map[string]bool{}
			for i, w := range s.writes {
				m, err := status.Decode(repoID, commit, w.body)
				if err != nil || tokens[string(m.GetWriterToken())] || !proto.Equal(m.GetRows()[0], r.Row) {
					t.Fatalf("reused token or changed report on attempt %d: %v", i, err)
				}
				tokens[string(m.GetWriterToken())] = true
				if i > 0 {
					maxWait := 500 * time.Millisecond << min(i-1, 2)
					if d := w.at.Sub(s.writes[i-1].at); d < maxWait/2 || d > maxWait {
						t.Errorf("retry %d waited %v", i, d)
					}
				}
			}
		})
	}
}
