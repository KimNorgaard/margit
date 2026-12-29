package metrics

import "time"

// WaitResult is how a wait ended. It is a label value.
type WaitResult string

// The ways that a wait ends.
const (
	Acquired WaitResult = "acquired"
	TimedOut WaitResult = "timeout"
	Canceled WaitResult = "canceled"
)

// Queue measures the waits for one kind of slot. A nil *Queue records nothing.
type Queue struct {
	name  string
	wait  *Histogram
	depth *Gauge
}

// NewQueue returns the Queue that records under name, which is a label value. wait
// has the labels queue and result, and depth has the label queue.
func NewQueue(name string, wait *Histogram, depth *Gauge) *Queue {
	depth.Set(0, name)
	return &Queue{name: name, wait: wait, depth: depth}
}

// Wait counts a caller as waiting. The caller calls done once, when its wait ends.
func (q *Queue) Wait() (done func(WaitResult)) {
	if q == nil {
		return func(WaitResult) {}
	}
	start := time.Now()
	q.depth.Add(1, q.name)
	return func(r WaitResult) {
		q.depth.Add(-1, q.name)
		q.wait.Observe(time.Since(start).Seconds(), q.name, string(r))
	}
}
