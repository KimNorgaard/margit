package tracing

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkerConfig(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://private")
	for _, cfg := range []Config{{}, {Percent: 1}} {
		r, err := New(cfg, nil)
		if err != nil || r != nil || r.Stop() != nil || r.Drops() != (DropCounts{}) {
			t.Fatal("enabled tracing by default")
		}
		if err := Validate(cfg); err != nil {
			t.Errorf("refused disabled tracing: %v", err)
		}
	}
	for _, cfg := range []Config{
		{Percent: 100},
		{Percent: 101},
		{Percent: 1, KeyFile: "private"},
		{Collector: "https://private"},
		{Collector: "https://private", Percent: 1},
	} {
		r, err := New(cfg, nil)
		if r != nil || err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("accepted or disclosed incomplete settings")
		}
		if got := Validate(cfg); got == nil || got.Error() != err.Error() {
			t.Errorf("Validate returned %v, New %v", got, err)
		}
	}
}

func TestValidateStartsNoWorker(t *testing.T) {
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	ca := makeIdentity(t, true, time.Now().Add(time.Hour))
	cfg := Config{Collector: "https://collector.invalid", CAFile: ca.cert, CertFile: client.cert, KeyFile: client.key, Percent: 1}

	// The bubble fails the test if a goroutine is still blocked when it ends.
	synctest.Test(t, func(t *testing.T) {
		if err := Validate(cfg); err != nil {
			t.Error(err)
		}
	})
}

func TestWorkerDrain(t *testing.T) {
	var calls atomic.Int32
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	cfg, _ := collectorServer(t, client, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", protobufType)
		switch calls.Add(1) {
		case 1:
			// A warning with zero rejections is a success.
			_, _ = w.Write([]byte("\x0a\x09\x12\x07private"))
		case 2, 3:
			http.Error(w, "private", http.StatusServiceUnavailable)
		case 4, 5:
			_, _ = w.Write([]byte("\x0a\x0b\x08\x01\x12\x07private"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	var buf bytes.Buffer
	r, err := New(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		tr := r.Start(forgeRequest)
		tr.Step("storage.call").End()
		tr.End("", false)
	}
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
	if r.Stop() != nil || calls.Load() != 6 || r.Drops() != (DropCounts{}) {
		t.Fatalf("got %d calls and drops %+v", calls.Load(), r.Drops())
	}
	out := buf.String()
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, "trace delivery unconfirmed") ||
		!strings.Contains(out, "collector rejected spans") || !strings.Contains(out, "rejected_spans=1") ||
		strings.Contains(out, "private") || strings.Contains(out, cfg.Collector) {
		t.Error("unexpected or unredacted diagnostics")
	}
}

func TestWorkerSaturation(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	client := makeIdentity(t, false, time.Now().Add(time.Hour))
	cfg, _ := collectorServer(t, client, func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Type", protobufType)
		_ = http.NewResponseController(w).Flush()
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-req.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	r, err := New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	r.Start(push).End("committed", false)
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("collector was not contacted")
	}
	for range queueLimit + 1 {
		tr := r.Start(fetch)
		tr.Step("git.upload-pack").End()
		tr.End("ok", false)
	}
	want := DropCounts{QueueFull: 2}
	if r.Drops() != want || calls.Load() != 1 || len(r.queue) != queueLimit {
		t.Fatalf("got %d calls, %d queued and drops %+v", calls.Load(), len(r.queue), r.Drops())
	}
	start := time.Now()
	err = r.Stop()
	if err == nil || err.Error() != "tracing: export shutdown timed out" || time.Since(start) > 4*time.Second {
		t.Fatal("shutdown missed the timeout")
	}
	select {
	case <-r.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not exit after cancellation")
	}
	if len(r.queue) != 0 || r.Drops() != want || r.Start(push).request != nil || !errors.Is(r.Stop(), err) {
		t.Fatal("shutdown kept or counted canceled work")
	}
}

func TestWorkerBlockedLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := makeIdentity(t, false, time.Now().Add(time.Hour))
		ca := makeIdentity(t, true, time.Now().Add(time.Hour))
		cfg := Config{Collector: "https://collector.invalid", CAFile: ca.cert, CertFile: client.cert, KeyFile: client.key, Percent: 1}
		sink, writer := io.Pipe()
		defer func() { _ = sink.Close() }()
		r, err := New(cfg, slog.New(slog.NewTextHandler(writer, nil)))
		if err != nil {
			t.Fatal(err)
		}
		// Fail encoding before dialing. The worker blocks writing its warning.
		r.queue <- &recording{root: span{start: time.Unix(-1, 0)}}
		synctest.Wait()
		r.queue <- &recording{}
		start := time.Now()
		err = r.Stop()
		if err == nil || time.Since(start) != 2*time.Second || len(r.queue) != 0 {
			t.Fatal("blocked log sink prevented bounded shutdown")
		}
		_ = sink.Close()
		<-r.done
	})
}

func TestWorkerWarningInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := makeIdentity(t, false, time.Now().Add(time.Hour))
		ca := makeIdentity(t, true, time.Now().Add(time.Hour))
		cfg := Config{Collector: "https://collector.invalid", CAFile: ca.cert, CertFile: client.cert, KeyFile: client.key, Percent: 1}
		var buf bytes.Buffer
		r, err := New(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Stop() }()
		check := func(want int) {
			t.Helper()
			// A pre-epoch trace fails encoding before any network access.
			r.queue <- &recording{root: span{start: time.Unix(-1, 0)}}
			synctest.Wait()
			if got := strings.Count(buf.String(), "trace delivery unconfirmed"); got != want {
				t.Fatalf("got %d warnings, want %d", got, want)
			}
		}
		check(1)
		time.Sleep(time.Minute - time.Nanosecond)
		check(1)
		time.Sleep(time.Nanosecond)
		check(2)
	})
}
