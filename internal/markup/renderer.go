package markup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"time"
)

// limits are what a child may use.
type limits struct {
	wait, text, page time.Duration
	output           int64
}

// maxChildren is how many children run at once.
const maxChildren = 2

var (
	errStart  = errors.New("start child")
	errBusy   = errors.New("all children are busy")
	errOutput = errors.New("too much output")
	errTime   = errors.New("out of time")
)

// Renderer renders texts in child processes.
type Renderer struct {
	command []string
	log     *slog.Logger
	slots   chan struct{}
	limits  limits
}

// NewRenderer returns a Renderer whose children are the running binary with the
// argument arg, which must make it call Child.
func NewRenderer(log *slog.Logger, arg string) *Renderer {
	binary, err := os.Executable()
	if err != nil {
		// Every child then fails to start, which leaves text unformatted.
		log.Error("find own binary", "error", err)
	}
	return &Renderer{command: []string{binary, arg}, log: log, slots: make(chan struct{}, maxChildren), limits: limits{
		wait: 200 * time.Millisecond, text: 300 * time.Millisecond, page: time.Second, output: 8 << 20,
	}}
}

// Render returns a result for each text of a page, in their order. route names
// the kind of page in the log.
func (r *Renderer) Render(ctx context.Context, route string, texts []Text) []Result {
	results := make([]Result, len(texts))
	known := map[string]bool{}
	var (
		send []Text
		at   []int
	)
	for i, t := range texts {
		// Code in an unknown language needs no child. A diff has many texts of one
		// file, so its name is looked up once.
		if t.Kind == Code {
			if _, ok := known[t.Name]; !ok {
				known[t.Name] = fileLexer(t.Name) != nil
			}
			if !known[t.Name] {
				continue
			}
		}
		send, at = append(send, t), append(at, i)
	}
	if len(send) > 0 {
		for i, res := range r.runAll(ctx, route, send) {
			results[at[i]] = res
		}
	}
	return results
}

// runAll is Render for texts that need a child.
func (r *Renderer) runAll(visitor context.Context, route string, texts []Text) []Result {
	results := make([]Result, len(texts))
	for i := range results {
		results[i].Failed = true
	}
	ctx, cancel := context.WithTimeout(visitor, r.limits.page)
	defer cancel()
	wait := time.NewTimer(r.limits.wait)
	defer wait.Stop()
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-wait.C:
		r.log.WarnContext(ctx, "render text", "route", route, "error", errBusy)
		return results
	case <-ctx.Done():
		return results
	}

	left := r.limits.output
	for next := 0; next < len(texts) && ctx.Err() == nil; {
		done, err := r.run(ctx, texts[next:], results[next:], &left)
		next += done
		if err == nil {
			continue
		}
		if errors.Is(visitor.Err(), context.Canceled) {
			break // The visitor left.
		}
		r.log.WarnContext(ctx, "render text", "route", route, "error", err)
		if errors.Is(err, errStart) || left <= 0 {
			break
		}
		next++ // the text that failed
	}
	return results
}

// run starts a child for texts and stores what it returns until one fails. It
// returns the number of results, and an error if the text after them failed.
func (r *Renderer) run(ctx context.Context, texts []Text, results []Result, left *int64) (int, error) {
	in, err := json.Marshal(texts)
	if err != nil {
		return 0, fmt.Errorf("write texts: %w", err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, r.command[0], r.command[1:]...) // #nosec G204 -- The command is margit's own binary, set by main.
	cmd.Env = []string{"GOMAXPROCS=1"}
	cmd.Stdin = bytes.NewReader(in)
	var stderr head
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errStart, err)
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("%w: %w", errStart, err)
	}
	timer := time.AfterFunc(r.limits.text, func() { cancel(errTime) })
	defer timer.Stop()

	done, failure := 0, error(nil)
	limited := &io.LimitedReader{R: out}
	lines := bufio.NewReader(limited)
	for ; done < len(texts); done++ {
		limited.N = max(*left-int64(lines.Buffered()), 0)
		line, err := lines.ReadBytes('\n')
		var res Result
		if err == nil {
			err = json.Unmarshal(line, &res)
		}
		if err != nil {
			failure = err
			if limited.N <= 0 {
				failure = errOutput
			}
			break
		}
		*left -= int64(len(line))
		results[done] = res
		if !timer.Reset(r.limits.text) {
			// The time ran out after this result, so the next text isn't to blame.
			done++
			break
		}
	}
	timer.Stop()
	cause := context.Cause(ctx)
	cancel(nil)
	waitErr := cmd.Wait()
	switch {
	case failure == nil, errors.Is(failure, errOutput):
	case cause != nil:
		failure = cause
	case bytes.Contains(stderr, []byte(errMemory.Error())):
		failure = errMemory
	case bytes.Contains(stderr, []byte(errLimits.Error())):
		failure = errLimits
	case waitErr != nil:
		failure = waitErr
	}
	return done, failure
}

// head keeps the start of what a child writes to stderr. It can hold a part of a
// text, so it never goes to the log.
type head []byte

func (h *head) Write(p []byte) (int, error) {
	*h = append(*h, p[:min(len(p), 1024-len(*h))]...)
	return len(p), nil
}
