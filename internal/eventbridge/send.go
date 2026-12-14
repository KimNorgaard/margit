package eventbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	// SendTimeout bounds one delivery, as GitHub's own limit does.
	SendTimeout = 10 * time.Second

	maxResponse = 64 << 10
)

// ErrRefused means the receiver answered with a status other than 2xx.
var ErrRefused = errors.New("eventbridge: receiver refused the event")

// Sender posts push events to webhooks.
type Sender struct {
	client    *http.Client
	userAgent string
}

// NewSender returns a Sender that identifies itself as margit-store/version.
// It follows no redirect, so a receiver can't send it to another address.
func NewSender(version string) *Sender {
	return &Sender{
		client: &http.Client{
			Timeout: SendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		userAgent: "margit-store/" + version,
	}
}

// Send posts body to w as the event with ID id, signed with w's secret. Only a
// 2xx answer is success. Errors name the webhook, never its URL, its secret or
// the body.
func (s *Sender) Send(ctx context.Context, w Webhook, id string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("eventbridge: webhook %q: %w", w.Name, hideURL(err))
	}
	sig := signature(w.secret, body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", s.userAgent)
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-Hub-Signature-256", sig)
	req.Header.Set("X-Signature", sig)
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("eventbridge: webhook %q: %w", w.Name, hideURL(err))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: webhook %q answered %s", ErrRefused, w.Name, resp.Status)
	}
	return nil
}

// hideURL drops the URL a url.Error quotes, because its path may hold a
// receiver token.
func hideURL(err error) error {
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
