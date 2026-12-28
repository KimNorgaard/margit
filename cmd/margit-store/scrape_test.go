package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/metrics"
)

// The e2e and perf tests use the helpers in this file. It has no build tag, so
// `just race` runs their tests.

// fetchAdmin returns the body of path on the admin listener. Any status but 200 is an
// error, and so is a body that ends early, because a cut-off sample can still parse.
func fetchAdmin(ctx context.Context, admin, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+admin+path, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s = %d", path, resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("GET %s: read body: %w", path, err)
	}
	return string(b), nil
}

// sumSamples sums the samples in scrape whose series, the name with any labels, matches.
// found is false if there are none.
func sumSamples(scrape string, matches func(series string) bool) (sum float64, found bool, err error) {
	for line := range strings.SplitSeq(scrape, "\n") {
		series, v, ok := strings.Cut(line, " ")
		if !ok || !matches(series) {
			continue
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false, fmt.Errorf("metric %s: %w", line, err)
		}
		sum += f
		found = true
	}
	return sum, found, nil
}

// counterTotal sums the counter name, which has no labels, over one scrape per pod.
// A scrape without it is an error, because a renamed counter would otherwise read as 0.
func counterTotal(scrapes []string, name string) (float64, error) {
	var total float64
	for i, scrape := range scrapes {
		sum, found, err := sumSamples(scrape, func(series string) bool { return series == name })
		if err != nil {
			return 0, fmt.Errorf("pod %d: %w", i, err)
		}
		if !found {
			return 0, fmt.Errorf("pod %d doesn't report %s", i, name)
		}
		total += sum
	}
	return total, nil
}

func TestFetchAdmin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/complete":
			_, _ = io.WriteString(w, "retries_total 123\n")
		case "/cut":
			w.Header().Set("Content-Length", "18")
			_, _ = io.WriteString(w, "retries_total 12")
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	admin := srv.Listener.Addr().String()

	if body, err := fetchAdmin(t.Context(), admin, "/complete"); err != nil || body != "retries_total 123\n" {
		t.Errorf("complete body = %q, %v", body, err)
	}
	if body, err := fetchAdmin(t.Context(), admin, "/cut"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut-off body = %q, %v, want %v", body, err, io.ErrUnexpectedEOF)
	}
	if body, err := fetchAdmin(t.Context(), admin, "/starting"); err == nil {
		t.Errorf("status 503 = %q, want an error", body)
	}
}

func TestSumSamples(t *testing.T) {
	const scrape = "# TYPE pushes_total counter\npushes_total{result=\"committed\"} 5\npushes_total{result=\"conflict\"} 2\npushes_total{result=\"busy\"} 1\n"
	withLabel := func(match string) func(string) bool {
		return func(series string) bool {
			return strings.HasPrefix(series, "pushes_total{") && strings.Contains(series, match)
		}
	}
	for match, want := range map[string]float64{"": 8, `result="conflict"`: 2} {
		if sum, found, err := sumSamples(scrape, withLabel(match)); sum != want || !found || err != nil {
			t.Errorf("sum of %q = %v, %v, %v, want %v", match, sum, found, err, want)
		}
	}

	// The metric callers accept a histogram that has no samples yet.
	if sum, found, err := sumSamples(scrape, withLabel(`result="error"`)); sum != 0 || found || err != nil {
		t.Errorf("sum without a match = %v, %v, %v, want 0, false and no error", sum, found, err)
	}
}

func TestCounterTotal(t *testing.T) {
	const name = "retries_total"
	scrape := func(n float64) string {
		t.Helper()
		reg := metrics.NewRegistry()
		reg.Counter(name+"_other", "Another counter with the same prefix.").Add(100)
		reg.Counter("pushes_total", "A counter with labels.", "result").Add(100, "conflict")
		reg.Counter(name, "Retries.").Add(n)
		var b strings.Builder
		if _, err := reg.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if n, err := counterTotal([]string{scrape(0), scrape(3), scrape(4)}, name); err != nil || n != 7 {
		t.Errorf("total = %v, %v, want 7", n, err)
	}
	if n, err := counterTotal([]string{scrape(0), scrape(0)}, name); err != nil || n != 0 {
		t.Errorf("total without retries = %v, %v, want 0", n, err)
	}

	// The HELP and TYPE lines of a counter without a sample name it too.
	reg := metrics.NewRegistry()
	reg.Counter(name, "Retries.")
	var empty strings.Builder
	if _, err := reg.WriteTo(&empty); err != nil {
		t.Fatal(err)
	}
	for what, bad := range map[string]string{
		"no sample": empty.String(), "no counter": "", "only labels": name + "{pod=\"a\"} 1\n", "not a number": name + " x\n",
	} {
		if n, err := counterTotal([]string{scrape(3), bad}, name); err == nil {
			t.Errorf("%s in one of two pods: total = %v, want an error", what, n)
		}
	}
}
