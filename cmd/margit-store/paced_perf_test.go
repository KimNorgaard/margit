//go:build e2e && perf

package main

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The push load of the GC run in ADR 0094 is 1 update per second in total. An
// update can take longer than a second, so several bots share the schedule.
const (
	pacedBots     = 4
	pacedInterval = time.Second
)

// pacedResult is what bots on a shared schedule measured.
type pacedResult struct {
	// bots.latency starts when a bot started the update. The accepted and failed
	// git pushes are in bots.stages, and bots.ran includes the drain.
	bots botResult

	window  time.Duration   // from the first due time until the stop
	due     int             // updates due by the stop
	inTime  int             // updates accepted by the stop
	latency []time.Duration // due time to accepted push, sorted
	lag     []time.Duration // due time to start, per started update, sorted
}

// missed returns how many due updates no bot was free to start before the stop.
func (r pacedResult) missed() int { return r.due - len(r.lag) }

// retries returns how many attempts came after the first one of an update.
func (r pacedResult) retries() int { return r.bots.attempts - len(r.lag) }

// rate returns the accepted updates per second until the stop.
func (r pacedResult) rate() float64 {
	if r.window <= 0 {
		return 0
	}
	return float64(r.inTime) / r.window.Seconds()
}

// p95 returns the 95th percentile of latency over every due update. An update
// without an accepted push counts as slower than all others, and p95 returns
// false when the percentile falls on one.
func (r pacedResult) p95() (time.Duration, bool) {
	i := int(0.95 * float64(r.due))
	if i >= len(r.latency) {
		return 0, false
	}
	return r.latency[i], true
}

// pacedStop ends the schedule of one paced run. Make it with newPacedStop.
type pacedStop struct {
	mu   sync.Mutex
	at   time.Time     // zero until the stop
	done chan struct{} // closed at the stop
}

func newPacedStop() *pacedStop { return &pacedStop{done: make(chan struct{})} }

// stop ends the measurement window at the time of the call. No update starts after
// it returns. It doesn't wait for the updates that have started, and only the first
// call has an effect.
func (s *pacedStop) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.at.IsZero() {
		s.at = time.Now()
		close(s.done)
	}
}

// runPacedBots makes one update per second in total until the caller calls s.stop
// from another goroutine. It then waits for the updates that have started, with
// their retries. Bot i pushes to the branch bot-<i>, which must exist, at
// urls[i%len(urls)].
//
// A bot keeps its URL, and a failed fetch fails the test and ends the bot. A test
// that restarts a pod during the run must therefore leave that pod out of urls.
func runPacedBots(t *testing.T, s *pacedStop, urls []string) pacedResult {
	t.Helper()
	return pace(s, pacedBots, pacedInterval, func(i int, stop func() bool, each func(time.Duration, bool)) botResult {
		return runBot(t, urls[i%len(urls)], fmt.Sprintf("bot-%d", i), fmt.Sprintf("bot-%d.yaml", i), stop, each)
	})
}

// pace runs n bots, whose stop callback waits for the next update that is due. The
// due times are fixed when the first bot is ready, so slow updates don't lower
// the planned rate. Late updates start as soon as a bot is free, at most n at a
// time, and none starts after s.stop. pace returns only after s.stop, even if every
// bot ended before it.
func pace(s *pacedStop, n int, interval time.Duration, run func(i int, stop func() bool, each func(time.Duration, bool)) botResult) pacedResult {
	// s.mu guards these too, so each start and each accepted push is either before
	// or after the stop.
	var (
		r     pacedResult
		start time.Time
		next  int
	)
	var wg sync.WaitGroup
	results := make([]botResult, n)
	for i := range n {
		wg.Go(func() {
			var due time.Time
			stop := func() bool {
				s.mu.Lock()
				if !s.at.IsZero() {
					s.mu.Unlock()
					return true
				}
				if start.IsZero() {
					start = time.Now()
				}
				due = start.Add(time.Duration(next) * interval)
				next++
				s.mu.Unlock()

				select {
				case <-s.done:
				case <-time.After(time.Until(due)):
				}

				s.mu.Lock()
				defer s.mu.Unlock()
				if !s.at.IsZero() {
					return true
				}
				r.lag = append(r.lag, time.Since(due))
				return false
			}
			results[i] = run(i, stop, func(_ time.Duration, ok bool) {
				if !ok {
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				r.latency = append(r.latency, time.Since(due))
				if s.at.IsZero() {
					r.inTime++
				}
			})
		})
	}
	wg.Wait()
	end := time.Now()
	<-s.done

	// Without an accepted update, sumBots also returns an error. p95 reports it instead.
	r.bots, _ = sumBots(results)
	if !start.IsZero() {
		r.bots.ran = span{start, end}
		r.window = s.at.Sub(start)
		r.due = int(r.window/interval) + 1
	}
	slices.Sort(r.latency)
	slices.Sort(r.lag)
	return r
}

func TestPace(t *testing.T) {
	s := time.Second
	for name, tc := range map[string]struct {
		update, stop        time.Duration
		due, inTime, missed int
		lag, latency        []time.Duration
		ran                 time.Duration
	}{
		"on schedule": {
			update: 1200 * time.Millisecond, stop: 4500 * time.Millisecond,
			due: 5, inTime: 4,
			lag:     make([]time.Duration, 5),
			latency: slices.Repeat([]time.Duration{1200 * time.Millisecond}, 5),
			ran:     5200 * time.Millisecond,
		},
		"overloaded": {
			update: 10 * s, stop: 20500 * time.Millisecond,
			due: 21, inTime: 5, missed: 12,
			lag:     []time.Duration{0, 0, 0, 0, 6 * s, 6 * s, 6 * s, 6 * s, 12 * s},
			latency: []time.Duration{10 * s, 10 * s, 10 * s, 10 * s, 16 * s, 16 * s, 16 * s, 16 * s, 22 * s},
			ran:     30 * s,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ps := newPacedStop()
				time.AfterFunc(tc.stop, ps.stop)

				// A second stop during the drain must not move the end of the window.
				time.AfterFunc(tc.stop+s/2, ps.stop)
				r := pace(ps, 4, s, func(_ int, stop func() bool, each func(time.Duration, bool)) botResult {
					var b botResult
					for !stop() {
						// The second attempt is a retry.
						b.attempts += 2
						time.Sleep(tc.update)
						each(tc.update, true)
					}
					return b
				})
				if r.due != tc.due || r.inTime != tc.inTime || r.missed() != tc.missed || r.retries() != len(tc.lag) || r.window != tc.stop {
					t.Errorf("%d due, %d in time, %d missed, %d retries in %s, want %d, %d, %d, %d in %s",
						r.due, r.inTime, r.missed(), r.retries(), r.window, tc.due, tc.inTime, tc.missed, len(tc.lag), tc.stop)
				}
				if !slices.Equal(r.lag, tc.lag) || !slices.Equal(r.latency, tc.latency) {
					t.Errorf("lag %v, latency %v, want %v, %v", r.lag, r.latency, tc.lag, tc.latency)
				}
				if got, want := r.rate(), float64(tc.inTime)/tc.stop.Seconds(); got != want {
					t.Errorf("rate %v, want %v", got, want)
				}
				if got := r.bots.ran.end.Sub(r.bots.ran.start); got != tc.ran {
					t.Errorf("ran for %s, want %s", got, tc.ran)
				}
			})
		})
	}
}

// The stop comes while a bot whose update is due waits for the lock.
func TestPaceStopBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newPacedStop()
		started := 0
		go func() {
			time.Sleep(time.Second / 2)
			s.mu.Lock()
			defer s.mu.Unlock()
			time.Sleep(time.Second / 2)

			// Let the bot reach the lock. The result is the same if it doesn't.
			for range 1000 {
				runtime.Gosched()
			}
			s.at = time.Now()
			close(s.done)
		}()
		r := pace(s, 1, time.Second, func(_ int, stop func() bool, _ func(time.Duration, bool)) botResult {
			for !stop() {
				started++
			}
			return botResult{}
		})

		// The second update is due at the stop, but doesn't start.
		if started != 1 || len(r.lag) != 1 || r.due != 2 || r.missed() != 1 {
			t.Errorf("%d started, %d recorded, %d due, %d missed, want 1, 1, 2, 1", started, len(r.lag), r.due, r.missed())
		}
	})
}

// The stop comes before any bot is ready, so there is no first due time.
func TestPaceStopBeforeReady(t *testing.T) {
	s := newPacedStop()
	s.stop()
	r := pace(s, 1, time.Second, func(_ int, stop func() bool, _ func(time.Duration, bool)) botResult {
		if !stop() {
			t.Error("an update started after the stop")
		}
		return botResult{}
	})
	if r.bots.ran != (span{}) || r.window != 0 || r.due != 0 {
		t.Errorf("ran %v, %d due in %s, want zero values", r.bots.ran, r.due, r.window)
	}
}

func TestPacedP95(t *testing.T) {
	latency := make([]time.Duration, 20)
	for i := range latency {
		latency[i] = time.Duration(i + 1)
	}
	for name, tc := range map[string]struct {
		due  int
		want time.Duration
		ok   bool
	}{
		"all accepted":      {20, 20, true},
		"one not accepted":  {21, 20, true},
		"two not accepted":  {22, 0, false},
		"nothing was due":   {0, 0, false},
		"most not accepted": {100, 0, false},
	} {
		r := pacedResult{due: tc.due}
		if tc.due > 0 {
			r.latency = latency
		}
		if got, ok := r.p95(); got != tc.want || ok != tc.ok {
			t.Errorf("%s: p95 = %d, %t, want %d, %t", name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestRunPacedBots needs no store. Each local repository has only the branches of
// its own bots, so a bot that uses the wrong one fails.
func TestRunPacedBots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	remotes := []string{t.TempDir(), t.TempDir()}
	seeds := make([]string, len(remotes))
	for i, dir := range remotes {
		mustGit(t, dir, "init", "-q", "-b", "main")
		mustGit(t, dir, "commit", "-q", "--allow-empty", "-m", "seed")
		mustGit(t, dir, "branch", fmt.Sprintf("bot-%d", i))
		mustGit(t, dir, "branch", fmt.Sprintf("bot-%d", i+2))
		seeds[i] = mustGit(t, dir, "rev-parse", "main")
	}

	s := newPacedStop()
	defer s.stop()
	var r pacedResult
	var wg sync.WaitGroup
	wg.Go(func() { r = runPacedBots(t, s, remotes) })
	for i := range pacedBots {
		dir := remotes[i%2]
		for ctx.Err() == nil && mustGit(t, dir, "rev-parse", fmt.Sprintf("bot-%d", i)) == seeds[i%2] {
			time.Sleep(50 * time.Millisecond)
		}
	}
	timedOut := ctx.Err() != nil
	s.stop()
	wg.Wait()

	if timedOut {
		t.Fatal("not every bot pushed to its branch")
	}
	accepted := len(r.bots.stages[stagePushAccepted])
	if accepted < pacedBots || accepted != len(r.latency) || accepted != len(r.lag) || r.retries() != 0 {
		t.Errorf("%d accepted pushes, %d latencies, %d started, %d retries", accepted, len(r.latency), len(r.lag), r.retries())
	}

	// The fourth update isn't due before 3 seconds have passed.
	if r.window < 3*pacedInterval {
		t.Errorf("%d updates started within %s", len(r.lag), r.window)
	}
}
