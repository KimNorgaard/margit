package tracing

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Config names one collector origin and the PEM files for mutual TLS.
// With a collector, Percent must be between 1 and 100.
type Config struct {
	Collector, CAFile, CertFile, KeyFile string
	Percent                              int
}

// Validate makes the checks of New without starting a worker. It reads the PEM
// files but doesn't contact the collector.
func Validate(cfg Config) error {
	_, _, err := prepare(cfg)
	return err
}

// prepare returns a nil recorder and transport if cfg disables tracing.
func prepare(cfg Config) (*Recorder, *collectorTransport, error) {
	if cfg == (Config{}) || cfg == (Config{Percent: 1}) {
		return nil, nil, nil
	}
	r, err := newRecorder(cfg.Percent)
	if err != nil {
		return nil, nil, err
	}
	c, err := newCollector(cfg.Collector, cfg.CAFile, cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, nil, err
	}
	if c == nil {
		return nil, nil, errors.New("tracing: sampling requires a collector")
	}
	return r, c, nil
}

// New checks local settings and starts one worker. An empty Config or just
// the default percentage (1) disables tracing and returns a nil recorder.
func New(cfg Config, log *slog.Logger) (*Recorder, error) {
	r, c, err := prepare(cfg)
	if err != nil || r == nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	// Cancellation of the server must leave time for the worker to drain.
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	go r.export(ctx, c, log)
	return r, nil
}

func (r *Recorder) export(ctx context.Context, c *collectorTransport, log *slog.Logger) {
	defer close(r.done)
	var unconfirmed, rejected time.Time
	for d := range r.queue {
		if ctx.Err() != nil {
			return
		}
		n, ok := c.send(ctx, d)
		if ctx.Err() != nil {
			return
		}
		// A collector outage must not hide a distinct partial rejection.
		now := time.Now()
		switch {
		case !ok && !now.Before(unconfirmed):
			unconfirmed = now.Add(time.Minute)
			log.WarnContext(ctx, "trace delivery unconfirmed")
		case n > 0 && !now.Before(rejected):
			rejected = now.Add(time.Minute)
			log.WarnContext(ctx, "collector rejected spans", "rejected_spans", n)
		}
	}
}

// Stop ends recording and allows two seconds to drain queued traces. Call
// alongside server shutdown and report the fixed error if the worker times out.
func (r *Recorder) Stop() error {
	if r == nil || r.queue == nil {
		return nil
	}
	r.stop.Do(func() {
		r.mu.Lock()
		r.stopped = true
		close(r.queue)
		r.mu.Unlock()

		if r.done == nil {
			return
		}
		select {
		case <-r.done:
			r.cancel()
		case <-time.After(2 * time.Second):
			// Don't wait for the worker or its log sink after this deadline.
			r.cancel()
			r.stopErr = errors.New("tracing: export shutdown timed out")
			for range r.queue {
				// Release queued recordings even if the logger is blocked.
			}
		}
	})
	return r.stopErr
}
