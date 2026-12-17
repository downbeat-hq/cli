// Package cli is the downbeat command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
)

// Version is set at build time with -ldflags "-X ...cli.Version=1.2.3".
var Version = "dev"

// UserAgent is sent with every request.
func UserAgent() string { return "downbeat-cli/" + Version }

// Env is what a command reads from its surroundings, so tests can fake it.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Getenv         func(string) string
	// IsTerminal reports whether stdin is a terminal (for confirmations).
	IsTerminal bool
}

// exitError carries an exit status out of a command without printing.
type exitError struct{ code int }

func (e exitError) Error() string { return "exit " + strconv.Itoa(e.code) }

// usageError is printed with a hint to use --help and exits 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

const mainUsage = `downbeat: report jobs to Downbeat and manage checks.

Usage:
  downbeat run [flags] -- COMMAND [ARGS...]   run a job and report it
  downbeat ping KIND [flags]                   send one ping
  downbeat checks SUBCOMMAND [flags]           list, create, change and delete checks
  downbeat whoami                              who the API key is
  downbeat mcp [--read-only]                   MCP server on stdin/stdout for AI agents
  downbeat version

Settings:
  DOWNBEAT_API_KEY    API key (dbk_...) of a service account; needed for checks,
                      whoami, mcp, and for run/ping with --check
  DOWNBEAT_URL        Downbeat address (default https://app.downbeat.sh)
  DOWNBEAT_CHECK      default check (name or id) for run and ping
  DOWNBEAT_PING_URL   default ping URL for run and ping; needs no API key

Run "downbeat COMMAND --help" for a command's flags.
`

// Main runs the command line args (without the program name) and returns
// the exit status.
func Main(ctx context.Context, args []string, env Env) int {
	err := dispatch(ctx, args, env)
	if err == nil {
		return 0
	}
	var ee exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ue usageError
	if errors.As(err, &ue) {
		fmt.Fprintf(env.Stderr, "downbeat: %s\n", ue.msg)
		return 2
	}
	fmt.Fprintf(env.Stderr, "downbeat: %v\n", err)
	return 1
}

func dispatch(ctx context.Context, args []string, env Env) error {
	if len(args) == 0 {
		fmt.Fprint(env.Stderr, mainUsage)
		return exitError{2}
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "run":
		return cmdRun(ctx, rest, env)
	case "ping":
		return cmdPing(ctx, rest, env)
	case "checks", "check":
		return cmdChecks(ctx, rest, env)
	case "whoami":
		return cmdWhoami(ctx, rest, env)
	case "mcp":
		return cmdMCP(ctx, rest, env)
	case "version", "--version", "-v":
		fmt.Fprintf(env.Stdout, "downbeat %s\n", Version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(env.Stdout, mainUsage)
		return nil
	}
	return usagef("unknown command %q (see downbeat --help)", cmd)
}

// newFlags makes a flag set that prints its usage to env.Stderr.
func newFlags(name, usage string, env Env) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	fs.Usage = func() {
		fmt.Fprint(env.Stderr, usage)
		var has bool
		fs.VisitAll(func(*flag.Flag) { has = true })
		if has {
			fmt.Fprintln(env.Stderr, "\nFlags:")
			fs.PrintDefaults()
		}
	}
	return fs
}

// parse parses flags that may come before, between or after positional
// arguments and returns the positional arguments. Commands that take a
// command line after "--" split it off first (splitDashDash).
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, exitError{2}
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// splitDashDash splits args at the first "--".
func splitDashDash(args []string) (before, after []string, found bool) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:], true
		}
	}
	return args, nil, false
}

func client(env Env, baseURL string) *api.Client {
	if baseURL == "" {
		baseURL = env.Getenv("DOWNBEAT_URL")
	}
	return api.New(baseURL, env.Getenv("DOWNBEAT_API_KEY"), UserAgent())
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ParseSeconds reads a duration as Go writes them (90s, 10m, 1h30m), with
// d for days, or a bare number of seconds.
func ParseSeconds(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration")
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("negative duration %q", s)
		}
		return n, nil
	}
	var days int64
	if i := strings.IndexByte(s, 'd'); i > 0 {
		n, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		days, s = n, s[i+1:]
	}
	var d time.Duration
	if s != "" {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("bad duration %q: use e.g. 90s, 10m, 2h or 1d", s)
		}
	}
	total := days*86400 + int64(d/time.Second)
	if total < 0 {
		return 0, fmt.Errorf("negative duration %q", s)
	}
	return total, nil
}

// FormatSeconds writes n seconds compactly: 45s, 10m, 2h30m, 1d.
func FormatSeconds(n int64) string {
	if n == 0 {
		return "0s"
	}
	var b strings.Builder
	for _, u := range []struct {
		s string
		n int64
	}{{"d", 86400}, {"h", 3600}, {"m", 60}, {"s", 1}} {
		if n >= u.n {
			fmt.Fprintf(&b, "%d%s", n/u.n, u.s)
			n %= u.n
		}
	}
	return b.String()
}

// stringList is a repeatable flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*l = append(*l, p)
		}
	}
	return nil
}

// int64List is a repeatable flag of numbers.
type int64List []int64

func (l *int64List) String() string {
	parts := make([]string, len(*l))
	for i, n := range *l {
		parts[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(parts, ",")
}
func (l *int64List) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return fmt.Errorf("not a channel id: %q", p)
		}
		*l = append(*l, n)
	}
	return nil
}

// OSEnv is the real environment.
func OSEnv() Env {
	fi, err := os.Stdin.Stat()
	return Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		Getenv:     os.Getenv,
		IsTerminal: err == nil && fi.Mode()&os.ModeCharDevice != 0,
	}
}
