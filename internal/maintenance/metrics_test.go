package maintenance

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

// slowStore advances the clock by a second on each write, so a compaction
// takes as many seconds as it writes objects.
type slowStore struct {
	*fake.Store
	clock *clock
}

func (s slowStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.clock.add(time.Second)
	return s.Store.Put(ctx, key, body, size, cond)
}

// compactions returns the count and sum of the compaction histogram.
func compactions(t *testing.T, r *metrics.Registry) (count, sum float64) {
	t.Helper()
	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(b.String()) {
		name, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		f, err := strconv.ParseFloat(v, 64)
		switch name {
		case "compact_seconds_count":
			count = f
		case "compact_seconds_sum":
			sum = f
		default:
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return count, sum
}

// TestCompactSeconds checks that only a compaction that committed is
// recorded, with the time it took.
func TestCompactSeconds(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.cfg.Compactor = compact.New(slowStore{e.s, e.clock}, gitexectest.Runner(), t.TempDir(), e.clock.now)
	reg := metrics.NewRegistry()
	m.cfg.CompactSeconds = reg.Histogram("compact_seconds", "h", []float64{1, 600})

	e.push(FoldAt)
	e.sweep(m)
	e.clock.add(FoldAge)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(errors.New("boom"))})
	e.sweep(m)
	if e.snap().Manifest.GetCheckpoint() != nil {
		t.Fatal("the compaction committed despite the failed write")
	}
	if count, _ := compactions(t, reg); count != 0 {
		t.Fatalf("count = %v after a failed compaction, want 0", count)
	}

	e.clock.add(FirstBackoff)
	before := e.clock.now()
	e.sweep(m)
	if e.snap().Manifest.GetCheckpoint() == nil {
		t.Fatal("no compaction")
	}
	count, sum := compactions(t, reg)
	if want := e.clock.now().Sub(before).Seconds(); count != 1 || sum != want || sum == 0 {
		t.Fatalf("count = %v, sum = %v, want 1 and %v", count, sum, want)
	}
}
