package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/run"
)

const runUsage = `Usage: downbeat run [flags] -- COMMAND [ARGS...]

Runs COMMAND and reports it to a Downbeat check: a start ping before, then
its exit code with the last 10 KB of its output. The run time is measured
between the two. COMMAND keeps its stdin, stdout and stderr, and downbeat
exits with COMMAND's exit status. If Downbeat cannot be reached the job
still runs; the trouble is written to stderr.

A check with a heartbeat goes down when a run is quiet for that long: with
--check, run sends a log ping every half of it (or as --heartbeat says).
Metrics for the check's assertions go with the finish ping: from --metric,
and from name:number lines the job writes to the file $DOWNBEAT_METRICS.

Name the check with --check (needs DOWNBEAT_API_KEY) or give its ping URL
with --ping-url (no key needed), or set DOWNBEAT_CHECK or DOWNBEAT_PING_URL.

Examples:
  downbeat run --check "nightly backup" -- /usr/local/bin/backup.sh
  downbeat run --check import -- sh -c './import.sh && echo "rows:$(wc -l < done.csv)" >> "$DOWNBEAT_METRICS"'
  0 3 * * * DOWNBEAT_PING_URL=https://ping.downbeat.sh/ping/KEY downbeat run -- pg_dump ...
`

type target struct {
	check, pingURL, baseURL string
}

func (t *target) flags(fsAdd func(p *string, name, value, usage string)) {
	fsAdd(&t.check, "check", "", "check name or id (env DOWNBEAT_CHECK); needs DOWNBEAT_API_KEY")
	fsAdd(&t.pingURL, "ping-url", "", "the check's ping URL (env DOWNBEAT_PING_URL); needs no API key")
	fsAdd(&t.baseURL, "url", "", "Downbeat address (env DOWNBEAT_URL, default https://app.downbeat.sh)")
}

// resolve finds the ping URL: from --ping-url, --check, or the environment.
func (t *target) resolve(ctx context.Context, env Env) (string, error) {
	u, _, err := t.resolveCheck(ctx, env)
	return u, err
}

// resolveCheck is resolve that also returns the check when it was looked
// up by name or id (nil for a bare ping URL).
func (t *target) resolveCheck(ctx context.Context, env Env) (string, *api.Check, error) {
	if t.pingURL != "" && t.check != "" {
		return "", nil, usagef("give --check or --ping-url, not both")
	}
	if t.pingURL == "" && t.check == "" {
		t.pingURL = env.Getenv("DOWNBEAT_PING_URL")
		if t.pingURL == "" {
			t.check = env.Getenv("DOWNBEAT_CHECK")
		}
	}
	if t.pingURL != "" {
		if _, err := api.PingURL(t.pingURL, "", ""); err != nil {
			return "", nil, usagef("%v", err)
		}
		return t.pingURL, nil, nil
	}
	if t.check == "" {
		return "", nil, usagef("which check? give --check NAME or --ping-url URL")
	}
	ch, err := client(env, t.baseURL).FindCheck(ctx, t.check)
	if err != nil {
		return "", nil, err
	}
	return ch.PingURL, ch, nil
}

func cmdRun(ctx context.Context, args []string, env Env) error {
	before, argv, found := splitDashDash(args)
	var err error
	fs := newFlags("run", runUsage, env)
	var t target
	t.flags(fs.StringVar)
	rid := fs.String("rid", "", "run id sent with both pings (default: random)")
	noStart := fs.Bool("no-start", false, "send no start ping (no run time is measured)")
	noOutput := fs.Bool("no-output", false, "send none of the command's output to Downbeat")
	timeout := fs.Duration("timeout", 0, "stop the command after this long and report failure, e.g. 2h")
	heartbeat := fs.String("heartbeat", "", "send a log ping this often while the command runs, e.g. 5m; 0 for none (default: half the check's heartbeat, when --check names one that has it)")
	var metrics stringList
	fs.Var(&metrics, "metric", "value to report with the finish ping, name:number (e.g. rows:1200); repeat for more")
	var pos []string
	if found {
		if pos, err = parse(fs, before); err != nil {
			return err
		}
	} else {
		// "downbeat run [flags] cmd args": flags end at the command.
		if err = fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return err
			}
			return exitError{2}
		}
		argv = fs.Args()
	}
	if len(pos) > 0 {
		return usagef("unexpected %q before --", pos[0])
	}
	if len(argv) == 0 {
		fs.Usage()
		return exitError{2}
	}
	for _, m := range metrics {
		if !api.ValidMetric(m) {
			return usagef("--metric %q: use name:number, e.g. rows:1200", m)
		}
	}
	var beat time.Duration
	beatSet := *heartbeat != ""
	if beatSet {
		n, err := ParseSeconds(*heartbeat)
		if err != nil {
			return usagef("--heartbeat: %v", err)
		}
		beat = time.Duration(n) * time.Second
	}
	pingURL, ch, err := t.resolveCheck(ctx, env)
	if err != nil {
		var ue usageError
		if errors.As(err, &ue) {
			return err
		}
		// The job matters more than the report: run it anyway.
		fmt.Fprintf(env.Stderr, "downbeat: cannot find the check, running without reporting: %v\n", err)
		res, rerr := run.Command(ctx, argv, run.Options{
			Timeout: *timeout, Stdin: env.Stdin, Stdout: env.Stdout, Stderr: env.Stderr, Log: env.Stderr,
		})
		if rerr != nil {
			fmt.Fprintf(env.Stderr, "downbeat: %v\n", rerr)
		}
		return exitError{res.ExitCode}
	}
	if !beatSet && ch != nil && ch.HeartbeatSeconds > 0 {
		beat = time.Duration(ch.HeartbeatSeconds) * time.Second / 2
	}
	res, err := run.Command(ctx, argv, run.Options{
		PingURL: pingURL, Pinger: api.NewPinger(UserAgent()), RunID: *rid,
		NoStart: *noStart, NoOutput: *noOutput, Timeout: *timeout,
		Heartbeat: beat, Metrics: metrics,
		Stdin: env.Stdin, Stdout: env.Stdout, Stderr: env.Stderr, Log: env.Stderr,
	})
	if err != nil {
		fmt.Fprintf(env.Stderr, "downbeat: %v\n", err)
	}
	return exitError{res.ExitCode}
}

const pingUsage = `Usage: downbeat ping KIND [flags]

Sends one ping. KIND is start, success, fail, log, or an exit code 0-255.
A message (-m, or - to read stdin) is stored with the ping.

Examples:
  downbeat ping start --check "nightly backup" --rid "$RUN"
  downbeat ping $? --check "nightly backup" --rid "$RUN"
  journalctl -u backup -n 50 | downbeat ping log --ping-url "$URL" -m -
`

func cmdPing(ctx context.Context, args []string, env Env) error {
	fs := newFlags("ping", pingUsage, env)
	var t target
	t.flags(fs.StringVar)
	rid := fs.String("rid", "", "run id, to tie a start to its finish; overlapping runs of a check are not kept apart")
	msg := fs.String("m", "", "message stored with the ping; - reads stdin")
	var metrics stringList
	fs.Var(&metrics, "metric", "value to report, name:number (e.g. rows:1200); repeat for more")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return exitError{2}
	}
	kind := api.Kind(strings.ToLower(pos[0]))
	if !api.ValidKind(kind) {
		return usagef("unknown ping kind %q: use start, success, fail, log or 0-255", pos[0])
	}
	for _, m := range metrics {
		if !api.ValidMetric(m) {
			return usagef("--metric %q: use name:number, e.g. rows:1200", m)
		}
	}
	var body []byte
	switch *msg {
	case "":
	case "-":
		b, err := io.ReadAll(io.LimitReader(env.Stdin, 1<<20))
		if err != nil {
			return err
		}
		body = b
	default:
		body = []byte(*msg)
	}
	at := time.Now() // before the check is looked up, after all of stdin
	pingURL, err := t.resolve(ctx, env)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return api.NewPinger(UserAgent()).PingAt(pctx, at, pingURL, kind, *rid, body, metrics)
}

func cmdWhoami(ctx context.Context, args []string, env Env) error {
	fs := newFlags("whoami", "Usage: downbeat whoami [--json]\n\nShows the account and role of DOWNBEAT_API_KEY.\n", env)
	asJSON := fs.Bool("json", false, "print JSON")
	baseURL := fs.String("url", "", "Downbeat address (env DOWNBEAT_URL)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	me, err := client(env, *baseURL).Me(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, me)
	}
	who := me.Email
	if me.Kind == "service_account" {
		who = fmt.Sprintf("service account %q (key %s)", me.ServiceAccount, me.KeyID)
	}
	fmt.Fprintf(env.Stdout, "%s, %s of %s\n", who, me.Role, me.Account)
	return nil
}
