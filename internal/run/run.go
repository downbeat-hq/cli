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
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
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
	// Heartbeat, when set, sends a log ping this often while the command
	// runs, for checks that go down when a run is quiet for too long.
	Heartbeat time.Duration
	// Metrics (name:number) go with the finish ping.
	Metrics []string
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

	ping := func(k api.Kind, body []byte, metrics []string) {
		if o.PingURL == "" {
			return
		}
		at := time.Now()
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.PingTimeout)
		defer cancel()
		err := o.Pinger.PingAt(pctx, at, o.PingURL, k, o.RunID, body, metrics)
		var ae *api.Error
		if err != nil && len(metrics) > 0 && errors.As(err, &ae) && ae.Status == http.StatusBadRequest {
			// The run's result matters more than its metrics.
			fmt.Fprintf(o.Log, "downbeat: Downbeat refused the metrics (%v); reporting the run without them\n", err)
			err = o.Pinger.PingAt(pctx, at, o.PingURL, k, o.RunID, body, nil)
		}
		if err != nil {
			fmt.Fprintf(o.Log, "downbeat: could not report %s: %v\n", k, err)
		}
	}

	if !o.NoStart {
		ping("start", nil, nil)
	}

	tail := newTail(api.MaxPingBody)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = o.Stdin
	// The job can report metrics by writing name:number lines to the file
	// named by $DOWNBEAT_METRICS.
	var metricsFile string
	if o.PingURL != "" {
		if f, err := os.CreateTemp("", "downbeat-metrics-*"); err == nil {
			metricsFile = f.Name()
			f.Close()
			defer os.Remove(metricsFile)
			cmd.Env = append(os.Environ(), MetricsEnv+"="+metricsFile)
		}
	}
	if metricsFile == "" {
		// Nothing to report to: the job's writes go nowhere.
		cmd.Env = append(os.Environ(), MetricsEnv+"="+os.DevNull)
	}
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
		ping(api.ExitCode(res.ExitCode), []byte("downbeat: "+err.Error()+"\n"), nil)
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

	var beat <-chan time.Time
	if o.Heartbeat > 0 && o.PingURL != "" {
		t := time.NewTicker(o.Heartbeat)
		defer t.Stop()
		beat = t.C
	}
	beats := make(chan struct{}, 1) // at most one heartbeat in flight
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
		case <-beat:
			select {
			case beats <- struct{}{}:
				msg := fmt.Sprintf("downbeat: still running after %s\n", time.Since(start).Round(time.Second))
				go func() {
					ping("log", []byte(msg), nil)
					<-beats
				}()
			default: // the last heartbeat is still being sent
			}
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
	metrics := o.Metrics
	if metricsFile != "" {
		metrics = mergeMetrics(metrics, readMetrics(metricsFile, o.Log), o.Log)
	}
	ping(api.ExitCode(res.ExitCode), body, metrics)
	return res, nil
}

// mergeMetrics joins the --metric values and the job's own; for a name in
// both, the job's value wins. Past api.MaxMetrics the rest are dropped.
func mergeMetrics(a, b []string, log io.Writer) []string {
	var names []string
	vals := map[string]string{}
	for _, m := range append(a[:len(a):len(a)], b...) {
		name, _, _ := strings.Cut(m, ":")
		if _, seen := vals[name]; !seen {
			names = append(names, name)
		}
		vals[name] = m
	}
	if len(names) > api.MaxMetrics {
		fmt.Fprintf(log, "downbeat: %d metrics, sending the first %d\n", len(names), api.MaxMetrics)
		names = names[:api.MaxMetrics]
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, vals[n])
	}
	return out
}

// MetricsEnv names the file a job writes its metrics to, one name:number
// (or name=number) a line.
const MetricsEnv = "DOWNBEAT_METRICS"

// readMetrics reads the metrics a job wrote; bad lines are skipped with a
// warning, and a later value of a name replaces an earlier one.
func readMetrics(path string, log io.Writer) []string {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	if len(b) > 64<<10 {
		b = b[:64<<10]
	}
	var names []string
	vals := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, num, ok := strings.Cut(line, ":")
		if !ok {
			name, num, _ = strings.Cut(line, "=")
		}
		name, num = strings.TrimSpace(name), strings.TrimSpace(num)
		m := name + ":" + num
		if !api.ValidMetric(m) {
			fmt.Fprintf(log, "downbeat: skipping metric %q from $%s: use name:number, e.g. rows:1200\n", line, MetricsEnv)
			continue
		}
		if _, seen := vals[name]; !seen {
			names = append(names, name)
		}
		vals[name] = m
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, vals[n])
	}
	return out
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
