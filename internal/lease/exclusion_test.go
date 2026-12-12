package lease

import (
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

// span is a time one process could work under the lease, from the return of
// the TryAcquire that took it to the last deadline it held.
type span struct {
	holder     int
	start, end time.Time
}

// timing scales the lease durations down, so a test sees many takeovers.
type timing struct {
	ttl, validity, renew, pause time.Duration
}

// checkExclusion runs processes that take, renew and give up the lease on s
// until run ends, some of them pausing longer than the TTL. Then it checks
// that no two processes could work under the lease at the same time.
func checkExclusion(t *testing.T, s store, processes int, run time.Duration, tm timing) {
	t.Helper()
	var (
		mu    sync.Mutex
		spans []span
		wg    sync.WaitGroup
	)
	stop := time.Now().Add(run)
	for p := range processes {
		wg.Go(func() {
			holder := make([]byte, 16)
			_, _ = rand.Read(holder)
			l := New(s, key, holder, time.Now)
			l.ttl, l.validity = tm.ttl, tm.validity
			for i := 0; time.Now().Before(stop); i++ {
				ok, err := l.TryAcquire(t.Context())
				if err != nil || !ok {
					time.Sleep(tm.renew)
					continue
				}
				start := time.Now()
				for r := 0; l.Held() && time.Now().Before(stop); r++ {
					// Now and then a holder stalls past its deadline, as a
					// pod in a long GC pause or cut off from the store would.
					if (r+p)%6 == 5 {
						time.Sleep(tm.pause)
					} else {
						time.Sleep(tm.renew)
					}
					if err := l.Renew(t.Context()); errors.Is(err, ErrLost) {
						break
					}
				}
				mu.Lock()
				spans = append(spans, span{holder: p, start: start, end: l.deadline})
				mu.Unlock()
				if time.Now().Before(stop) && i%5 == 0 {
					_ = l.Release(t.Context())
				}
			}
		})
	}
	wg.Wait()

	slices.SortFunc(spans, func(a, b span) int { return a.start.Compare(b.start) })
	holders := map[int]bool{}
	for i, sp := range spans {
		holders[sp.holder] = true
		if i > 0 && spans[i-1].holder != sp.holder && spans[i-1].end.After(sp.start) {
			t.Errorf("process %d held the lease until %v, after process %d took it at %v",
				spans[i-1].holder, spans[i-1].end.Format(time.StampMicro), sp.holder, sp.start.Format(time.StampMicro))
		}
	}
	if len(holders) < 2 {
		t.Fatalf("only %d process held the lease, so nothing was checked", len(holders))
	}
	t.Logf("%d spans by %d processes", len(spans), len(holders))
}

func TestExclusion(t *testing.T) {
	s := fake.New(nil)
	faults := []fake.Fault{
		fake.DropResponse(),
		fake.DelayReply(150 * time.Millisecond),
		fake.Delay(100 * time.Millisecond),
		fake.FailAfter(objectstore.ErrPreconditionFailed),
		fake.Fail(objectstore.ErrUnknownOutcome),
	}
	for i := range 200 {
		s.Add(fake.Rule{Op: fake.OpPut, Skip: 2, Times: 1, Fault: faults[i%len(faults)]})
	}
	checkExclusion(t, s, 5, 4*time.Second, timing{
		ttl: 300 * time.Millisecond, validity: 200 * time.Millisecond,
		renew: 40 * time.Millisecond, pause: 350 * time.Millisecond,
	})
}
