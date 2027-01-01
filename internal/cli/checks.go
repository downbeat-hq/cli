package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
)

const checksUsage = `Usage: downbeat checks SUBCOMMAND [flags]

Subcommands:
  list                     all checks with their status
  get CHECK                one check, with its ping URL
  create --name NAME (--cron EXPR | --every DURATION) [flags]
                           a check is watched at once: without a first run by
                           its next deadline it goes down and alerts
  update CHECK [flags]     change only the flags given
  pause CHECK              stop expecting pings and alerting
  resume CHECK             expect pings again
  delete CHECK [--yes]     delete a check and its history
  pings CHECK [--limit N]  recent pings
  output CHECK [--ping ID] what the job sent with its newest ping that has
                           output (a run's output, a message), or with ping ID
  events CHECK [--limit N] recent up and down changes

CHECK is a check's name or id. Needs DOWNBEAT_API_KEY: reading needs a
viewer key, the rest an editor key. Add --json for machine-readable output.
`

func cmdChecks(ctx context.Context, args []string, env Env) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(env.Stderr, checksUsage)
		if len(args) == 0 {
			return exitError{2}
		}
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		return checksList(ctx, rest, env)
	case "get", "show":
		return checksGet(ctx, rest, env)
	case "create", "new":
		return checksSave(ctx, rest, env, true)
	case "update", "edit":
		return checksSave(ctx, rest, env, false)
	case "pause":
		return checksPause(ctx, rest, env, true)
	case "resume":
		return checksPause(ctx, rest, env, false)
	case "delete", "rm":
		return checksDelete(ctx, rest, env)
	case "pings":
		return checksHistory(ctx, rest, env, "pings")
	case "events":
		return checksHistory(ctx, rest, env, "events")
	case "output", "logs":
		return checksOutput(ctx, rest, env)
	}
	return usagef("unknown checks subcommand %q (see downbeat checks --help)", sub)
}

// common adds --json and --url and returns them.
func common(fs *flag.FlagSet) (asJSON *bool, baseURL *string) {
	asJSON = fs.Bool("json", false, "print JSON")
	baseURL = fs.String("url", "", "Downbeat address (env DOWNBEAT_URL)")
	return
}

// oneCheck parses fs and returns the single CHECK argument.
func oneCheck(fs *flag.FlagSet, args []string) (string, error) {
	pos, err := parse(fs, args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		fs.Usage()
		return "", exitError{2}
	}
	return pos[0], nil
}

func checksList(ctx context.Context, args []string, env Env) error {
	fs := newFlags("checks list", "Usage: downbeat checks list [--json]\n", env)
	asJSON, baseURL := common(fs)
	if _, err := parse(fs, args); err != nil {
		return err
	}
	checks, err := client(env, *baseURL).ListChecks(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, map[string]any{"checks": checks})
	}
	if len(checks) == 0 {
		fmt.Fprintln(env.Stdout, "No checks yet. Make one with: downbeat checks create --name NAME --cron '0 3 * * *'")
		return nil
	}
	tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATUS\tSCHEDULE\tLAST PING\tID")
	now := time.Now()
	for _, c := range checks {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.Name, c.Status, schedule(&c), ago(c.LastPingAt, now), c.ID)
	}
	return tw.Flush()
}

func schedule(c *api.Check) string {
	if c.Cron != "" {
		if c.TimeZone != "" && c.TimeZone != "UTC" {
			return c.Cron + " (" + c.TimeZone + ")"
		}
		return c.Cron
	}
	if c.IntervalSeconds > 0 {
		return "every " + FormatSeconds(c.IntervalSeconds)
	}
	return "-"
}

func ago(t *time.Time, now time.Time) string {
	if t == nil {
		return "never"
	}
	d := now.Sub(*t)
	switch {
	case d < 0:
		d = 0
	case d >= time.Hour:
		d = d.Truncate(time.Minute)
	}
	return FormatSeconds(int64(d/time.Second)) + " ago"
}

func checksGet(ctx context.Context, args []string, env Env) error {
	fs := newFlags("checks get", "Usage: downbeat checks get CHECK [--json]\n", env)
	asJSON, baseURL := common(fs)
	ref, err := oneCheck(fs, args)
	if err != nil {
		return err
	}
	c, err := client(env, *baseURL).FindCheck(ctx, ref)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, c)
	}
	printCheck(env, c)
	return nil
}

func printCheck(env Env, c *api.Check) {
	tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
	row := func(k, v string) { fmt.Fprintf(tw, "%s\t%s\n", k, v) }
	row("Name", c.Name)
	row("ID", c.ID)
	row("Status", c.Status)
	if c.RunStartedAt != nil {
		row("Run started", ago(c.RunStartedAt, time.Now()))
	}
	row("Schedule", schedule(c))
	row("Grace", FormatSeconds(c.GraceSeconds))
	if c.MaxRuntimeSeconds > 0 {
		row("Max run time", FormatSeconds(c.MaxRuntimeSeconds))
	}
	if c.HeartbeatSeconds > 0 {
		row("Heartbeat", FormatSeconds(c.HeartbeatSeconds))
	}
	if len(c.Assertions) > 0 {
		rules := make([]string, len(c.Assertions))
		for i, a := range c.Assertions {
			rules[i] = a.String()
		}
		row("Assertions", strings.Join(rules, ", "))
	}
	row("Ping URL", c.PingURL)
	if len(c.AlertEmails) > 0 {
		row("Alert emails", strings.Join(c.AlertEmails, ", "))
	}
	if len(c.UnconfirmedEmails) > 0 {
		row("Unconfirmed", strings.Join(c.UnconfirmedEmails, ", ")+" (no alerts until confirmed)")
	}
	if len(c.ChannelIDs) > 0 {
		ids := int64List(c.ChannelIDs)
		row("Channels", ids.String())
	}
	now := time.Now()
	row("Last ping", ago(c.LastPingAt, now))
	if c.NextDeadline != nil {
		row("Next deadline", c.NextDeadline.Local().Format(time.RFC3339))
	}
	if k := c.Kubernetes; k != nil {
		row("CronJob", fmt.Sprintf("%s/%s on %s", k.Namespace, k.Name, k.Cluster))
	}
	tw.Flush()
}

const saveUsage = `Usage: downbeat checks create --name NAME (--cron EXPR | --every DURATION) [flags]
       downbeat checks update CHECK [flags]

Durations look like 90s, 10m, 2h or 1d. On update only the flags given
change; --email, --channel and --assert replace the whole list ("" for
none). An assertion is a rule on a value the job reports with its success
(downbeat run --metric, or ping --metric): a success that breaks one counts
as a failure. duration is the run time, measured by Downbeat.

A new check is watched at once: it goes down and alerts if no run is
reported by its next deadline, the first expected run plus the grace period.
`

func checksSave(ctx context.Context, args []string, env Env, create bool) error {
	name := "checks update"
	if create {
		name = "checks create"
	}
	fs := newFlags(name, saveUsage, env)
	asJSON, baseURL := common(fs)
	var (
		emails   stringList
		channels int64List
		asserts  stringList
	)
	nameF := fs.String("name", "", "what the job is")
	cron := fs.String("cron", "", "cron expression, e.g. '0 3 * * *' or @daily")
	every := fs.String("every", "", "expected time between pings instead of a cron schedule, e.g. 1h")
	tz := fs.String("tz", "", "IANA time zone of the cron expression (default UTC)")
	grace := fs.String("grace", "", "how late a ping may be before the check goes down (default 5m)")
	maxRun := fs.String("max-runtime", "", "longest a run may take after its start ping; 0 for no limit")
	heartbeat := fs.String("heartbeat", "", "during a run, longest time without a ping before the check goes down (stalled), 30s-1d; 0 for off")
	fs.Var(&asserts, "assert", "rule on a value the job reports, e.g. 'rows > 0' or 'duration < 30m'; repeat or comma-separate")
	fs.Var(&emails, "email", "address that gets alerts; repeat or comma-separate")
	fs.Var(&channels, "channel", "alert channel id; repeat or comma-separate")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if *cron != "" && *every != "" {
		return usagef("give --cron or --every, not both")
	}
	var everyS, graceS, maxS, beatS int64
	for _, d := range []struct {
		flag string
		in   *string
		out  *int64
	}{{"every", every, &everyS}, {"grace", grace, &graceS}, {"max-runtime", maxRun, &maxS}, {"heartbeat", heartbeat, &beatS}} {
		if set[d.flag] {
			if *d.out, err = ParseSeconds(*d.in); err != nil {
				return usagef("--%s: %v", d.flag, err)
			}
		}
	}
	rules, err := api.ParseAssertions(strings.Join(asserts, ","))
	if err != nil {
		return usagef("--assert %v", err)
	}
	c := client(env, *baseURL)
	var out *api.Check
	if create {
		if len(pos) != 0 {
			return usagef("unexpected %q: create takes no CHECK argument", pos[0])
		}
		if *nameF == "" || (*cron == "" && *every == "") {
			fs.Usage()
			return exitError{2}
		}
		n := api.NewCheck{
			Name: *nameF, Cron: *cron, IntervalSeconds: everyS, TimeZone: *tz,
			MaxRuntimeSeconds: maxS, HeartbeatSeconds: beatS, Assertions: rules, AlertEmails: emails, ChannelIDs: channels,
		}
		if set["grace"] {
			n.GraceSeconds = &graceS
		}
		if out, err = c.CreateCheck(ctx, n); err != nil {
			return err
		}
	} else {
		if len(pos) != 1 {
			fs.Usage()
			return exitError{2}
		}
		var p api.CheckPatch
		if set["name"] {
			p.Name = nameF
		}
		if set["cron"] {
			p.Cron = cron
		}
		if set["every"] {
			p.IntervalSeconds = &everyS
		}
		if set["tz"] {
			p.TimeZone = tz
		}
		if set["grace"] {
			p.GraceSeconds = &graceS
		}
		if set["max-runtime"] {
			p.MaxRuntimeSeconds = &maxS
		}
		if set["heartbeat"] {
			p.HeartbeatSeconds = &beatS
		}
		if set["assert"] {
			p.Assertions = &rules
		}
		if set["email"] {
			e := []string(emails)
			if e == nil {
				e = []string{}
			}
			p.AlertEmails = &e
		}
		if set["channel"] {
			ch := []int64(channels)
			if ch == nil {
				ch = []int64{}
			}
			p.ChannelIDs = &ch
		}
		changes := 0
		for k := range set {
			if k != "json" && k != "url" {
				changes++
			}
		}
		if changes == 0 {
			return usagef("nothing to change: give flags such as --cron, --grace or --name")
		}
		found, err := c.FindCheck(ctx, pos[0])
		if err != nil {
			return err
		}
		if out, err = c.UpdateCheck(ctx, found.ID, p); err != nil {
			return err
		}
	}
	if *asJSON {
		return printJSON(env.Stdout, out)
	}
	printCheck(env, out)
	return nil
}

const pauseHelp = `Stops expecting pings and alerting. Pings are still stored. Pausing a check
that is down ends the outage, without an alert.
`

const resumeHelp = `Expects pings again; the next deadline counts from now. The check is up if
its last run succeeded. Otherwise it is new until its next success, which
sends no alert. Downbeat refuses to resume a check while its Kubernetes
CronJob is suspended or the plan has no room for it.
`

func checksPause(ctx context.Context, args []string, env Env, pause bool) error {
	verb, help := "resume", resumeHelp
	if pause {
		verb, help = "pause", pauseHelp
	}
	fs := newFlags("checks "+verb, "Usage: downbeat checks "+verb+" CHECK [--json]\n\n"+help, env)
	asJSON, baseURL := common(fs)
	ref, err := oneCheck(fs, args)
	if err != nil {
		return err
	}
	c := client(env, *baseURL)
	found, err := c.FindCheck(ctx, ref)
	if err != nil {
		return err
	}
	out, err := c.PauseCheck(ctx, found.ID, pause)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, out)
	}
	fmt.Fprintf(env.Stdout, "%s: %s\n", out.Name, out.Status)
	return nil
}

func checksDelete(ctx context.Context, args []string, env Env) error {
	fs := newFlags("checks delete", "Usage: downbeat checks delete CHECK [--yes]\n\nDeletes the check with its pings and events; its ping URL stops working. This cannot be undone.\n", env)
	_, baseURL := common(fs)
	yes := fs.Bool("yes", false, "do not ask")
	ref, err := oneCheck(fs, args)
	if err != nil {
		return err
	}
	c := client(env, *baseURL)
	found, err := c.FindCheck(ctx, ref)
	if err != nil {
		return err
	}
	if !*yes {
		if !env.IsTerminal {
			return usagef("not deleting %q without --yes", found.Name)
		}
		fmt.Fprintf(env.Stderr, "Delete %q (%s) with all its history? Type its name to confirm: ", found.Name, found.ID)
		line, _ := bufio.NewReader(env.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != found.Name {
			return fmt.Errorf("not deleted")
		}
	}
	if err := c.DeleteCheck(ctx, found.ID); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "Deleted %s.\n", found.Name)
	return nil
}

const eventsHelp = `
An event marked (muted) sent no alert, for example because of a maintenance
window, or because the check was paused or already had 20 events in an hour.
A check that is still down once the window or that limit is over alerts once,
with the reason maintenance or flapping.
`

func checksHistory(ctx context.Context, args []string, env Env, what string) error {
	usage := "Usage: downbeat checks " + what + " CHECK [--limit N] [--json]\n"
	if what == "events" {
		usage += eventsHelp
	}
	fs := newFlags("checks "+what, usage, env)
	asJSON, baseURL := common(fs)
	limit := fs.Int("limit", 20, "how many, newest first (1-100)")
	ref, err := oneCheck(fs, args)
	if err != nil {
		return err
	}
	c := client(env, *baseURL)
	found, err := c.FindCheck(ctx, ref)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
	if what == "pings" {
		pings, err := c.ListPings(ctx, found.ID, *limit)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(env.Stdout, map[string]any{"pings": pings})
		}
		// The last column is there only when a ping in the list broke a rule.
		broken := slices.ContainsFunc(pings, func(p api.Ping) bool { return p.BrokenAssertion != "" })
		header := "ID\tTIME\tKIND\tEXIT\tRUN TIME\tRUN ID\tOUTPUT\tMETRICS"
		if broken {
			header += "\tBROKEN ASSERTION"
		}
		fmt.Fprintln(tw, header)
		for _, p := range pings {
			exit, dur, rid := "-", "-", "-"
			if p.ExitCode != nil {
				exit = fmt.Sprint(*p.ExitCode)
			}
			if p.DurationMS != nil {
				dur = (time.Duration(*p.DurationMS) * time.Millisecond).Round(time.Millisecond).String()
			}
			if p.RunID != nil && *p.RunID != "" {
				rid = *p.RunID
			}
			out := "-"
			if p.HasBody {
				out = "yes"
			}
			metrics := "-"
			if len(p.Metrics) > 0 {
				names := make([]string, 0, len(p.Metrics))
				for n := range p.Metrics {
					names = append(names, n)
				}
				sort.Strings(names)
				for i, n := range names {
					names[i] = n + "=" + strconv.FormatFloat(p.Metrics[n], 'g', -1, 64)
				}
				metrics = strings.Join(names, " ")
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s", p.ID, p.ReceivedAt.Local().Format(time.DateTime), p.Kind, exit, dur, rid, out, metrics)
			if broken {
				rule := p.BrokenAssertion
				if rule == "" {
					rule = "-"
				}
				fmt.Fprint(tw, "\t"+rule)
			}
			fmt.Fprintln(tw)
		}
		return tw.Flush()
	}
	events, err := c.ListEvents(ctx, found.ID, *limit)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, map[string]any{"events": events})
	}
	// The last column is there only when an event in the list sent alerts.
	alerted := slices.ContainsFunc(events, func(e api.Event) bool { return len(e.Alerts) > 0 })
	header := "TIME\tKIND\tREASON"
	if alerted {
		header += "\tALERTS"
	}
	fmt.Fprintln(tw, header)
	for _, e := range events {
		reason := e.Reason
		if e.Detail != "" {
			reason += ": " + e.Detail
		}
		if e.Muted {
			reason += " (muted)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s", e.At.Local().Format(time.DateTime), e.Kind, reason)
		if alerted {
			fmt.Fprint(tw, "\t"+deliveries(e.Alerts))
		}
		fmt.Fprintln(tw)
	}
	return tw.Flush()
}

// deliveries says how an event's alerts went: "ops@example.com sent,
// channel 3 failed: the server answered HTTP 500".
func deliveries(alerts []api.Delivery) string {
	if len(alerts) == 0 {
		return "-"
	}
	out := make([]string, len(alerts))
	for i, a := range alerts {
		to := a.Email
		if to == "" {
			to = fmt.Sprintf("channel %d", a.ChannelID)
		}
		out[i] = to + " " + a.Status
		if a.Error != "" {
			out[i] += ": " + a.Error
		}
	}
	return strings.Join(out, ", ")
}

func checksOutput(ctx context.Context, args []string, env Env) error {
	fs := newFlags("checks output", `Usage: downbeat checks output CHECK [--ping ID] [--json]

Prints what the job sent with a ping: the output downbeat run captured
(its last 10 KB) or a message. Without --ping, the newest ping that has
one. Ping ids are in "downbeat checks pings CHECK".
`, env)
	asJSON, baseURL := common(fs)
	pingID := fs.Int64("ping", 0, "the ping's id (default: the newest with output)")
	ref, err := oneCheck(fs, args)
	if err != nil {
		return err
	}
	c := client(env, *baseURL)
	found, err := c.FindCheck(ctx, ref)
	if err != nil {
		return err
	}
	var p *api.PingDetail
	if *pingID > 0 {
		p, err = c.GetPing(ctx, found.ID, *pingID)
	} else {
		p, err = c.LatestOutput(ctx, found.ID)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(env.Stdout, p)
	}
	what := p.Kind
	if p.ExitCode != nil {
		what = fmt.Sprintf("exit code %d", *p.ExitCode)
	}
	if p.BrokenAssertion != "" {
		what += ", broke " + p.BrokenAssertion
	}
	fmt.Fprintf(env.Stderr, "# %s, ping %d, %s\n", what, p.ID, p.ReceivedAt.Local().Format(time.DateTime))
	fmt.Fprint(env.Stdout, p.Body)
	if p.Body != "" && !strings.HasSuffix(p.Body, "\n") {
		fmt.Fprintln(env.Stdout)
	}
	return nil
}
