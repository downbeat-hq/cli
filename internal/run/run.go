// Package run wraps a command: it pings start, runs the command with the
// same stdin, stdout and stderr, and pings its exit code with the tail of
// its output. Ping trouble never changes what the command does or the exit
// status it gets.
package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
)

// Options says how to run a command.
type Options struct {
	// PingURL is the check's ping URL; empty runs the command without
	// reporting.
	PingURL string
	Pinger  *api.Pinger
	// RunID ties the start and the finish together; random when empty.
	RunID string
	// NoStart skips the start ping (no run time is measured then).
	NoStart bool
	// NoOutput sends no output with the finish ping.
	NoOutput bool
	// Timeout kills the command after this long (0: no limit) and
	// reports failure.
	Timeout time.Duration
	// Stdin, Stdout and Stderr default to the process's own.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Log gets the wrapper's own warnings; default os.Stderr.
	Log io.Writer
	// PingTimeout bounds each ping including retries. Default 30s.
	PingTimeout time.Duration
}

// Result is how the command ended.
type Result struct {
	ExitCode int
	Duration time.Duration
	RunID    string
}

// Command runs argv as described by o and returns its exit code. The
// returned error is set only when the command could not be started; the
// failure is still reported to Downbeat (exit code 127 or 126, like a
// shell).
func Command(ctx context.Context, argv []string, o Options) (Result, error) {
	if len(argv) == 0 {
		return Result{ExitCode: 2}, errors.New("no command given")
	}
	if o.Stdin == nil {
		o.Stdin = os.Stdin
	}
	if o.Stdout == nil {
		o.Stdout = os.Stdout
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.Log == nil {
		o.Log = os.Stderr
	}
	if o.PingTimeout <= 0 {
		o.PingTimeout = 30 * time.Second
	}
	if o.RunID == "" {
		o.RunID = NewRunID()
	}
	res := Result{RunID: o.RunID}

	ping := func(k api.Kind, body []byte) {
		if o.PingURL == "" {
			return
		}
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.PingTimeout)
		defer cancel()
		if err := o.Pinger.Ping(pctx, o.PingURL, k, o.RunID, body); err != nil {
			fmt.Fprintf(o.Log, "downbeat: could not report %s: %v\n", k, err)
		}
	}

	if !o.NoStart {
		ping("start", nil)
	}

	tail := newTail(api.MaxPingBody)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = o.Stdin
	// A job that leaves a background process behind holding its output
	// open must not keep the wrapper (and the report) waiting.
	cmd.WaitDelay = time.Second
	if o.NoOutput {
		cmd.Stdout, cmd.Stderr = o.Stdout, o.Stderr
	} else {
		cmd.Stdout = io.MultiWriter(o.Stdout, tail)
		cmd.Stderr = io.MultiWriter(o.Stderr, tail)
	}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		res.ExitCode = 127
		if errors.Is(err, os.ErrPermission) {
			res.ExitCode = 126
		}
		res.Duration = time.Since(start)
		ping(api.ExitCode(res.ExitCode), []byte("downbeat: "+err.Error()+"\n"))
		return res, err
	}

	// Pass signals on to the command, so Ctrl-C or a scheduler's SIGTERM
	// stops the job and the wrapper still reports how it ended.
	sigs := make(chan os.Signal, 4)
	if len(forwardedSignals) > 0 {
		signal.Notify(sigs, forwardedSignals...)
	}
	signal.Ignore(ignoredSignals...)
	defer signal.Stop(sigs)
	defer signal.Reset(ignoredSignals...)

	var timeout <-chan time.Time
	if o.Timeout > 0 {
		t := time.NewTimer(o.Timeout)
		defer t.Stop()
		timeout = t.C
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timedOut := false
	var waitErr error
wait:
	for {
		select {
		case waitErr = <-done:
			break wait
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		case <-timeout:
			timedOut = true
			fmt.Fprintf(o.Log, "downbeat: %s timed out after %s; stopping it\n", argv[0], o.Timeout)
			stop(cmd.Process)
			timeout = nil
		}
	}
	res.Duration = time.Since(start)
	res.ExitCode = exitCode(cmd, waitErr)
	if timedOut {
		if res.ExitCode == 0 {
			res.ExitCode = 124
		}
		fmt.Fprintf(tail, "\ndownbeat: timed out after %s\n", o.Timeout)
	}

	var body []byte
	if !o.NoOutput {
		body = tail.Bytes()
	}
	ping(api.ExitCode(res.ExitCode), body)
	return res, nil
}

// stop asks the process to end and kills it if it is still there after
// ten seconds.
func stop(p *os.Process) {
	if err := p.Signal(syscall.SIGTERM); err != nil {
		_ = p.Kill()
		return
	}
	go func() {
		time.Sleep(10 * time.Second)
		_ = p.Kill()
	}()
}

func exitCode(cmd *exec.Cmd, err error) int {
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return 0
	}
	ps := cmd.ProcessState
	if ps == nil {
		return 1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if c := ps.ExitCode(); c > 0 {
		return c
	}
	return 1
}

// NewRunID returns a random run id.
func NewRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// tail keeps the last n bytes written to it.
type tail struct {
	mu  sync.Mutex
	n   int
	buf []byte
}

func newTail(n int) *tail { return &tail{n: n} }

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.n; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tail) Bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.buf...)
}
