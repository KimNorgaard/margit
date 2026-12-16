package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

// Variables, so tests can lower them.
var (
	// storeIdle bounds the time a store request may make no progress: between
	// two pieces of the request body, from its end to the response headers, and
	// in each read of the response body. A whole request has no bound here,
	// because a large pack takes as long as it takes.
	storeIdle = 60 * time.Second

	// credentialTimeout bounds each HTTP request for cloud credentials. Store
	// requests wait for it, and their contexts don't reach it.
	credentialTimeout = 30 * time.Second
)

// errStalled means the store made no progress for storeIdle. It hides the
// cancellation behind it, so nobody takes it for the caller giving up.
var errStalled = errors.New("object store request stalled")

// stallGuard sends requests with next and cancels each one that makes no
// progress for idle. The store clients set no timeout of their own.
type stallGuard struct {
	next func(*http.Request) (*http.Response, error)
	idle time.Duration
}

func (g stallGuard) Do(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(r.Context())
	s := &stall{ctx: ctx, cancel: cancel, idle: g.idle}
	s.timer = time.AfterFunc(g.idle, func() { cancel(errStalled) })

	r = r.WithContext(ctx)
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &sentBody{r.Body, s}
		if get := r.GetBody; get != nil {
			r.GetBody = func() (io.ReadCloser, error) {
				b, err := get()
				if err != nil {
					return nil, err
				}
				return &sentBody{b, s}, nil
			}
		}
	}

	resp, err := g.next(r)
	s.timer.Stop()
	if err != nil {
		err = s.cause(err)
		cancel(nil)
		return nil, err
	}
	resp.Body = &receivedBody{resp.Body, s}
	return resp, nil
}

type stall struct {
	ctx    context.Context //nolint:containedctx // The bodies outlive the call that made it.
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   time.Duration
}

// cause returns errStalled for an error that the stall timer caused.
func (s *stall) cause(err error) error {
	if errors.Is(context.Cause(s.ctx), errStalled) {
		return errStalled
	}
	return err
}

// sentBody restarts the timer each time the transport takes more of the
// request body.
type sentBody struct {
	io.ReadCloser
	s *stall
}

func (b *sentBody) Read(p []byte) (int, error) {
	b.s.timer.Reset(b.s.idle)
	return b.ReadCloser.Read(p)
}

// receivedBody runs the timer only during a read, so a caller that is slow to
// read isn't taken for a stalled store.
type receivedBody struct {
	io.ReadCloser
	s *stall
}

func (b *receivedBody) Read(p []byte) (int, error) {
	b.s.timer.Reset(b.s.idle)
	n, err := b.ReadCloser.Read(p)
	b.s.timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		err = b.s.cause(err)
	}
	return n, err
}

func (b *receivedBody) Close() error {
	err := b.ReadCloser.Close()
	b.s.timer.Stop()
	b.s.cancel(nil)
	return err
}
