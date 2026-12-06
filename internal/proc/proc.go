// Package proc runs one child command, teeing its output to a log file and a
// live callback, with a timeout and clean cancellation.
package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Spec describes the command to run.
type Spec struct {
	Argv    []string
	Dir     string
	Env     []string
	Stdin   string
	LogPath string
	LogCmd  string // how the command is written at the top of the log
	Timeout time.Duration
	OnLine  func(string) // called for every output line as it arrives
}

// Result is what happened.
type Result struct {
	ExitCode    int
	Stdout      string
	Tail        []string // last lines of stdout and stderr, interleaved
	Err         error    // set when the command could not be started at all
	TimedOut    bool
	Interrupted bool
	Duration    time.Duration
}

const (
	maxStdout = 8 << 20
	tailLines = 400
)

type sink struct {
	mu     sync.Mutex
	log    *os.File
	stdout bytes.Buffer
	tail   []string
	onLine func(string)
}

func (s *sink) line(text string, isStdout bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log != nil {
		fmt.Fprintln(s.log, text)
	}
	if isStdout && s.stdout.Len() < maxStdout {
		s.stdout.WriteString(text)
		s.stdout.WriteByte('\n')
	}
	s.tail = append(s.tail, text)
	if len(s.tail) > tailLines {
		s.tail = s.tail[len(s.tail)-tailLines:]
	}
	if s.onLine != nil {
		s.onLine(text)
	}
}

// lineWriter splits a byte stream into lines. A carriage return also ends a
// line, so progress bars show up as updates instead of one endless line.
type lineWriter struct {
	s        *sink
	isStdout bool
	buf      []byte
	lastCR   bool
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\n\r")
		if i < 0 {
			break
		}
		delim := w.buf[i]
		line := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if delim == '\n' && line == "" && w.lastCR {
			w.lastCR = false // the \n of a \r\n pair
			continue
		}
		w.lastCR = delim == '\r'
		w.s.line(line, w.isStdout)
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.s.line(string(w.buf), w.isStdout)
		w.buf = nil
	}
}

// Run executes the command and waits for it. Cancelling ctx asks the child to
// stop (SIGTERM), then kills it if it has not exited after a few seconds.
func Run(ctx context.Context, sp Spec) Result {
	start := time.Now()
	var res Result
	s := &sink{onLine: sp.OnLine}
	if sp.LogPath != "" {
		if f, err := os.Create(sp.LogPath); err == nil {
			s.log = f
			defer f.Close()
			fmt.Fprintf(f, "$ %s\n\n", sp.LogCmd)
		}
	}

	runCtx := ctx
	if sp.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, sp.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(runCtx, sp.Argv[0], sp.Argv[1:]...)
	cmd.Dir, cmd.Env = sp.Dir, sp.Env
	if sp.Stdin != "" {
		cmd.Stdin = strings.NewReader(sp.Stdin)
	}
	so, se := &lineWriter{s: s, isStdout: true}, &lineWriter{s: s}
	cmd.Stdout, cmd.Stderr = so, se
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second

	err := cmd.Run()
	so.flush()
	se.flush()

	res.Duration = time.Since(start)
	res.Stdout = s.stdout.String()
	res.Tail = s.tail
	switch {
	case ctx.Err() != nil:
		res.Interrupted = true
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.TimedOut = true
	}
	if err != nil {
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			res.ExitCode = ee.ExitCode()
		case cmd.ProcessState != nil:
			res.ExitCode = cmd.ProcessState.ExitCode()
		default:
			res.Err, res.ExitCode = err, -1
		}
	}
	if s.log != nil {
		fmt.Fprintf(s.log, "\n[exit %d after %s]\n", res.ExitCode, res.Duration.Round(time.Millisecond))
	}
	return res
}
