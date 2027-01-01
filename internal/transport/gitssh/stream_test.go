package gitssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

func TestGitStream(t *testing.T) {
	runner := gitexectest.Runner()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := gitexec.Run(runner.Command(t.Context(), dir, gitexec.Write, nil, "init", "--bare", "--template=", "--object-format=sha1", dir)); err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []string{"version=0", "version=1", "version=2"} {
		var out bytes.Buffer
		c := Command{Action: authz.Read, Stdin: strings.NewReader("0000"), Stdout: &out, Abort: func() { t.Error("unexpected abort") }}
		git := runner.Command(t.Context(), dir, gitexec.Read, []string{"GIT_PROTOCOL=" + protocol}, "upload-pack", dir)
		report, commands, err := c.Stream().Run(git, nil)
		if err != nil || commands || report != nil || !strings.HasSuffix(out.String(), "0000") {
			t.Fatalf("fetch %s: %v, %q", protocol, err, out.String())
		}
		if protocol != "version=0" && !strings.HasPrefix(out.String(), "000eversion "+protocol[8:]+"\n") {
			t.Fatalf("unexpected %s advertisement", protocol)
		}
	}

	// Deleting a nonexistent ref needs no pack. Hold the input open
	// until the result has been delivered, as a Git client can do.
	zeros := strings.Repeat("0", 40)
	line := zeros + " " + zeros + " refs/heads/topic\x00report-status atomic\n"
	for _, request := range []string{"0000", fmt.Sprintf("%04x%s0000", len(line)+4, line)} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		var out bytes.Buffer
		r, w := io.Pipe()
		stop := context.AfterFunc(ctx, func() { _ = w.CloseWithError(ctx.Err()) })
		c := Command{Action: authz.Write, Stdin: io.MultiReader(strings.NewReader(request), r), Stdout: &out, Abort: cancel}
		s := c.Stream()
		git := runner.Command(ctx, dir, gitexec.Push, nil, "receive-pack", dir)
		report, commands, err := s.Run(git, func(r io.Reader) bool {
			p := make([]byte, len(request))
			_, e := io.ReadFull(r, p)
			return e == nil && strings.Contains(string(p), " atomic")
		})
		timely := stop()
		_ = w.Close()
		cancel()
		if !timely {
			t.Fatal("Git waited for client EOF")
		}
		want := request != "0000"
		if atomic, cert := s.PreReceive(); err != nil || commands != want || atomic != want || cert != nil || !strings.HasSuffix(out.String(), "0000") || strings.Contains(out.String(), "unpack ok") {
			t.Fatalf("push: commands %v, output %q, err %v", commands, out.String(), err)
		}
		if want && !bytes.Contains(report, []byte("unpack ok")) || !want && len(report) > 0 {
			t.Fatalf("push report %q", report)
		}
	}
}

func TestGitStreamRefused(t *testing.T) {
	for _, action := range []authz.Action{authz.Write, authz.Admin} {
		c := Command{Action: action}
		git := gitexectest.Runner().Command(t.Context(), "", gitexec.NoAccess, nil, "--version")
		if _, _, err := c.Stream().Run(git, nil); err == nil || git.Process != nil {
			t.Error("started Git with missing push inspection or unknown action")
		}
	}
}

func TestGitReport(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         error
	}{
		{"exit failure", "printf 0000report; exit 1", nil},
		{"no flush", "printf 0008data", io.ErrUnexpectedEOF},
		{"overflow", "printf 0000; dd if=/dev/zero bs=1048576 count=11", gitexec.ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			var out bytes.Buffer
			c := Command{Action: authz.Write, Stdin: strings.NewReader("0000"), Stdout: &out, Abort: func() { t.Error("unexpected abort") }}
			git := gitexectest.PassThrough(t).Command(t.Context(), dir, gitexec.Push, nil, "receive-pack", dir)
			report, _, err := c.Stream().Run(git, func(io.Reader) bool { return false })
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || report != nil || strings.Contains(out.String(), "report") {
				t.Fatalf("error %v, sent %d bytes, returned %d report bytes", err, out.Len(), len(report))
			}
		})
	}
}

func TestGitInput(t *testing.T) {
	for _, excess := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		data := "0008abcd"
		var want error
		if excess {
			data += "!"
			want = ErrInputTooLarge
		}
		s := Command{Action: authz.Write, Stdin: strings.NewReader(data), Abort: cancel}.Stream()
		in := s.input()
		if in.left != 2<<30 || (Command{Action: authz.Read}).Stream().input().left != 10<<20 {
			t.Fatal("wrong Git input limits")
		}
		in.left = 8
		got, err := io.ReadAll(in)
		if !errors.Is(err, want) || (ctx.Err() != nil) != excess || len(got) > 8 || !excess && string(got) != data {
			t.Fatalf("excess %v: got %q, %v", excess, got, err)
		}
		cancel()
	}
}

func TestGitInspection(t *testing.T) {
	// Even when the inspector reads up to its cutoff, Git must get
	// the entire prefix followed by the remaining input.
	src := strings.NewReader(strings.Repeat("1000"+strings.Repeat("x", 4092), 2560) + "0000tail")
	s := Command{Action: authz.Write, Stdin: src, Abort: func() { t.Error("unexpected abort") }}.Stream()
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	go s.input().feed(w, func(prefix io.Reader) bool {
		n, err := io.Copy(io.Discard, prefix)
		return err == nil && n == 10<<20
	})
	var first [1]byte
	if _, err := io.ReadFull(r, first[:]); err != nil || first[0] != '1' {
		t.Fatalf("wrong inspection or input before inspection: %v", err)
	}
	if atomic, cert := s.PreReceive(); !atomic || cert != nil {
		t.Fatal("wrong inspection")
	}
	if _, err := io.CopyN(io.Discard, r, (10<<20)-1); err != nil {
		t.Fatal(err)
	}
	if tail, err := io.ReadAll(r); err != nil || string(tail) != "0000tail" {
		t.Errorf("tail %q, err %v", tail, err)
	}
}

func TestGitLateCertificate(t *testing.T) {
	// Through the first 10 MiB the request looks unsigned. The next
	// ordinary command starts streaming before the late marker arrives.
	prefix := strings.Repeat("1000"+strings.Repeat("x", 4092), 2561)
	s := Command{Action: authz.Write, Stdin: strings.NewReader(prefix + "000epush-cert\x000000")}.Stream()
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	go s.input().feed(w, func(io.Reader) bool { return true })
	n, err := io.Copy(io.Discard, r)
	if err != nil || n != int64(len(prefix)) || !errors.Is(s.inputErr, pushcert.ErrInvalid) {
		t.Fatalf("sent %d bytes, copy %v, input %v", n, err, s.inputErr)
	}
}

func TestGitInputIdle(t *testing.T) {
	for _, mode := range []string{"timeout", "hook", "eof", "finished"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reader, writer := io.Pipe()
				defer func() { _ = writer.Close() }()
				s := Command{Action: authz.Write, Stdin: reader, Stdout: io.Discard, Abort: cancel}.Stream()
				out := gitOutput{stream: s}
				go func() { _, _ = io.Copy(io.Discard, &gitInput{stream: s, left: 1024}) }()
				time.Sleep(6 * time.Minute)
				_, _ = out.Write([]byte("advertise"))
				time.Sleep(4 * time.Minute)
				_, _ = out.Write([]byte("more"))
				time.Sleep(4 * time.Minute)
				_, _ = writer.Write([]byte("input"))
				time.Sleep(4 * time.Minute)
				if ctx.Err() != nil {
					t.Fatal("deadline before advertisement or despite progress")
				}
				switch mode {
				case "timeout":
					start := time.Now()
					<-ctx.Done()
					if time.Since(start) != time.Minute {
						t.Fatal("wrong stall deadline")
					}
				case "hook":
					s.PreReceive()
				case "eof":
					_ = writer.Close()
				case "finished":
					s.mu.Lock()
					s.done, s.disarmed = true, true
					s.watch()
					s.mu.Unlock()
					_ = writer.CloseWithError(io.ErrClosedPipe)
				}
				time.Sleep(6 * time.Minute)
				if mode != "timeout" && ctx.Err() != nil {
					t.Fatal("deadline did not disarm")
				}
			})
		})
	}
}

func FuzzReceiveAdvertisement(f *testing.F) {
	for _, data := range []string{"0000", "0008data0000", "0004000800000000", "0003", "fff1", "ff", "oops"} {
		f.Add(data, uint8(2))
	}
	f.Fuzz(func(t *testing.T, data string, split uint8) {
		var out bytes.Buffer
		c := Command{Action: authz.Write, Stdout: &out, Abort: func() {}}
		o := gitOutput{stream: c.Stream(), report: gitexec.NewBuffer(maxReport)}
		a := min(int(split), len(data))
		for _, p := range []string{data[:a], data[a:], "report"} {
			if _, err := o.Write([]byte(p)); err != nil {
				if data == "0004000800000000" {
					t.Fatal(err)
				}
				return
			}
		}
		switch data {
		case "0003", "fff1", "ff", "oops":
			t.Error("accepted a malformed header")
		}
		if !o.overflow && out.String()+string(o.report.Bytes()) != data+"report" {
			t.Fatal("lost output")
		}
		if data == "0004000800000000" && string(o.report.Bytes()) != "report" {
			t.Fatal("split at payload instead of flush")
		}
	})
}
