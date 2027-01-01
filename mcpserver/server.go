// Package mcpserver is Downbeat as an MCP server: tools that let an AI
// agent do what the Downbeat API can do, and report runs, its own long runs
// included. The tools for checks are written by hand in this file; those for
// every other operation are made from the API's description (openapi.go). It
// speaks MCP over stdin and stdout.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/run"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options configure the server.
type Options struct {
	Client  *api.Client
	Pinger  *api.Pinger
	Version string
	// ReadOnly leaves out every tool that changes something, pings
	// included.
	ReadOnly bool
	// Only keeps the tools of these areas (see ParseAreas), and whoami. Empty
	// for all.
	Only []string
}

const aboutDownbeat = `Downbeat watches scheduled jobs (cron, Kubernetes CronJobs, CI, long agent runs). ` +
	`Each check expects pings on a cron schedule or at an interval and alerts when one is late, missing or reports failure. `

const aboutChecks = `A new check is watched at once: it goes down if its first run is not reported by next_deadline. ` +
	`Tools take a check by its name or id. To report a long task of your own, call report_run with event "start" ` +
	`before it, keep the run_id it returns, and call report_run with "success" or "fail" and that run_id after it. ` +
	`If start returns heartbeat_seconds, call report_run with "log" and the same run_id more often than that while you work. ` +
	`A check's ping_url and email_address are secrets: do not show them to others or write them into public places. `

const aboutOthers = `Other tools take ids: get them from the list tools, also check_ids and channel_ids. ` +
	`Ask the user before you delete, remove or revoke anything. ` +
	`Billing can be read here; only a person can change it, in the web app. The same goes for how people sign in. ` +
	`Areas of the tools offered: `

// Tools are the tools for an API description. One value can make any number of
// servers, also at the same time.
type Tools struct{ ops []*apiTool }

// Load makes the tools for description, an OpenAPI description of the Downbeat
// API in JSON. It fails on an operation that it has no rule for.
func Load(description []byte) (*Tools, error) {
	ops, err := apiTools(description)
	if err != nil {
		return nil, err
	}
	return &Tools{ops}, nil
}

// Server builds a server with the tools that o leaves in.
func (t *Tools) Server(o Options) *mcp.Server {
	ops := t.ops
	areas := o.Only
	if len(areas) == 0 {
		areas = areasOf(ops)
	}
	instructions := aboutDownbeat
	if slices.Contains(areas, checksArea) {
		instructions += aboutChecks
	}
	instructions += aboutOthers + strings.Join(areas, ", ") + "."
	s := mcp.NewServer(&mcp.Implementation{Name: "downbeat", Title: "Downbeat", Version: o.Version},
		&mcp.ServerOptions{Instructions: instructions})
	h := &handlers{o: o}
	f := false
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &f}
	mcp.AddTool(s, &mcp.Tool{Name: "whoami", Title: "Who am I",
		Description: "The Downbeat account and role of the API key this server uses.",
		Annotations: read}, h.whoami)
	if slices.Contains(areas, checksArea) {
		addCheckTools(s, h, read)
	}
	for _, t := range ops {
		if slices.Contains(areas, t.area) && (t.tool.Annotations.ReadOnlyHint || !o.ReadOnly) {
			mcp.AddTool(s, t.tool, func(ctx context.Context, _ *mcp.CallToolRequest, in map[string]json.RawMessage) (*mcp.CallToolResult, any, error) {
				out, err := t.call(ctx, o.Client, in)
				return nil, out, err
			})
		}
	}
	return s
}

// addCheckTools adds the tools written by hand, except whoami. Each stands in
// for the operations that leftOut names it for.
func addCheckTools(s *mcp.Server, h *handlers, read *mcp.ToolAnnotations) {
	t, f := true, false
	mcp.AddTool(s, &mcp.Tool{Name: "list_checks", Title: "List checks",
		Description: "All checks of the account with status (new, up, running, down, paused), schedule and last ping. " +
			"new: waiting for a run that is not overdue. down: until a run succeeds, so also while the next run is in progress (run_started_at is set then). Optionally filter by status or by text in the name.",
		Annotations: read}, h.listChecks)
	mcp.AddTool(s, &mcp.Tool{Name: "get_check", Title: "Get a check",
		Description: "One check in full, by name or id, including its ping URL, alert settings, next deadline and the start of a run in progress (run_started_at). last_ping_at is null until the job first reports a run.",
		Annotations: read}, h.getCheck)
	mcp.AddTool(s, &mcp.Tool{Name: "list_pings", Title: "List a check's pings",
		Description: "Recent pings of a check, newest first: id, kind, exit code, run time, run id, and has_body when the job sent output (read it with get_output). " +
			"broken_assertion says which rule made a reported success a fail, and the value, e.g. rows > 1000, got 412. A ping with test true was sent from Downbeat, not by the job, and changed nothing about the check.",
		Annotations: read}, h.listPings)
	mcp.AddTool(s, &mcp.Tool{Name: "get_output", Title: "Get a run's output",
		Description: "What a job sent with a ping: the output that downbeat run captured (its last 10 KB) or a message. Without ping_id, the newest ping that has output. Use it to see why a job failed.",
		Annotations: read}, h.getOutput)
	mcp.AddTool(s, &mcp.Tool{Name: "list_events", Title: "List a check's events",
		Description: "Recent times a check went down or came back up, newest first. Reasons: missed (no run by the deadline), failed, runtime (a run took too long), stalled (no heartbeat), assertion (detail says which rule), " +
			"recovered (a success, or a pause while down: see detail), maintenance (still down when no maintenance window covers it any more), " +
			"flapping (alerts stop after 20 events in an hour; this one follows if the check is still down when it is under that again). New reasons can be added. muted: no alert was sent for this event; otherwise alerts says how it went for each address and channel.",
		Annotations: read}, h.listEvents)
	if h.o.ReadOnly {
		return
	}

	mcp.AddTool(s, &mcp.Tool{Name: "create_check", Title: "Create a check",
		Description: "Make a check. Give cron (with time_zone) or interval_seconds. The check is watched at once: it goes down and alerts if no run is reported by next_deadline, the first expected run plus the grace period.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}}, h.createCheck)
	mcp.AddTool(s, &mcp.Tool{Name: "update_check", Title: "Change a check",
		Description: "Change only the fields given. Giving cron makes it a cron check, interval_seconds an interval check. alert_emails, channel_ids, assertions and email_keywords replace what is there.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, h.updateCheck)
	mcp.AddTool(s, &mcp.Tool{Name: "pause_check", Title: "Pause a check",
		Description: "Stop expecting pings and alerting for a check, e.g. during maintenance. Pings are still stored. Pausing a check that is down ends the outage, without an alert.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, h.pause(true))
	mcp.AddTool(s, &mcp.Tool{Name: "resume_check", Title: "Resume a check",
		Description: "Expect pings again for a paused check. It is up if its last run succeeded, otherwise new until its next success. Refused while the check's Kubernetes CronJob is suspended or the plan has no room for it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, h.pause(false))
	mcp.AddTool(s, &mcp.Tool{Name: "delete_check", Title: "Delete a check",
		Description: "Delete a check with all its pings and events; its ping URL stops working. Cannot be undone. confirm_name must equal the check's name exactly. Ask the user before calling this.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &t, IdempotentHint: true, OpenWorldHint: &f}}, h.deleteCheck)
	mcp.AddTool(s, &mcp.Tool{Name: "report_run", Title: "Report a run",
		Description: "Send a ping to a check: start before a job (returns a run_id), then success, fail or exit_code after it with the same run_id, or log to store a message. " +
			"The run time is measured from the last start: overlapping runs of one check are not kept apart. " +
			"A fail or non-zero exit code takes the check down and alerts its channels at once.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}}, h.reportRun)
}

type handlers struct{ o Options }

// ---- inputs and outputs ----

// CheckRef names one check.
type CheckRef struct {
	Check string `json:"check" jsonschema:"the check's name (exact) or id"`
}

type listChecksIn struct {
	Status string `json:"status,omitempty" jsonschema:"only checks with this status: new, up, running, down or paused"`
	Search string `json:"search,omitempty" jsonschema:"only checks whose name contains this text (case ignored)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most checks to return, 1 to 500 (default 100); down checks come first"`
}

// CheckSummary is a check without its secrets, for lists.
type CheckSummary struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Status       string     `json:"status"`
	Cron         string     `json:"cron,omitempty"`
	TimeZone     string     `json:"time_zone,omitempty"`
	Interval     int64      `json:"interval_seconds,omitempty"`
	LastPingAt   *time.Time `json:"last_ping_at,omitempty"`
	RunStartedAt *time.Time `json:"run_started_at,omitempty"`
	NextDeadline *time.Time `json:"next_deadline,omitempty"`
}

type listChecksOut struct {
	Checks  []CheckSummary `json:"checks"`
	Matched int            `json:"matched" jsonschema:"how many checks matched; more than returned when the limit cut the list"`
	Counts  map[string]int `json:"counts" jsonschema:"how many checks of the whole account have each status"`
}

type checkOut struct {
	Check *api.Check `json:"check"`
}

type historyIn struct {
	Check string `json:"check" jsonschema:"the check's name (exact) or id"`
	Limit int    `json:"limit,omitempty" jsonschema:"how many, newest first, 1 to 100 (default 20)"`
}

type pingsOut struct {
	Pings []api.Ping `json:"pings"`
}

type outputIn struct {
	Check  string `json:"check" jsonschema:"the check's name (exact) or id"`
	PingID int64  `json:"ping_id,omitempty" jsonschema:"a ping's id from list_pings; default the newest ping that has output"`
}

type outputOut struct {
	Ping *api.PingDetail `json:"ping"`
}

type eventsOut struct {
	Events []api.Event `json:"events"`
}

type createIn struct {
	Name              string             `json:"name" jsonschema:"what the job is, 1 to 200 characters"`
	Cron              string             `json:"cron,omitempty" jsonschema:"cron expression (five fields or a macro such as @daily); give this or interval_seconds"`
	IntervalSeconds   int64              `json:"interval_seconds,omitempty" jsonschema:"expected seconds between pings; give this or cron"`
	TimeZone          string             `json:"time_zone,omitempty" jsonschema:"IANA time zone for cron, default UTC"`
	GraceSeconds      *int64             `json:"grace_seconds,omitempty" jsonschema:"how many seconds a ping may be late before the check goes down, default 300"`
	MaxRuntimeSeconds int64              `json:"max_runtime_seconds,omitempty" jsonschema:"longest a run may take after its start ping; 0 for no limit"`
	HeartbeatSeconds  int64              `json:"heartbeat_seconds,omitempty" jsonschema:"during a run, longest time without any ping (log pings count) before the check goes down as stalled; 30 to 86400, 0 for off"`
	Assertions        []api.Assertion    `json:"assertions,omitempty" jsonschema:"rules on values the job reports with its success (report_run metrics), at most 10; a success that breaks one counts as a failure"`
	AlertEmails       []string           `json:"alert_emails,omitempty" jsonschema:"addresses that get alerts"`
	ChannelIDs        []int64            `json:"channel_ids,omitempty" jsonschema:"ids of Slack, Telegram, ntfy, Pushover and webhook channels to alert, from list_channels"`
	EmailKeywords     *api.EmailKeywords `json:"email_keywords,omitempty" jsonschema:"for jobs that report by email (to the check's email_address): words in the subject that say what it reports; without any, every email is a success"`
}

type updateIn struct {
	Check             string             `json:"check" jsonschema:"the check's name (exact) or id"`
	Name              *string            `json:"name,omitempty" jsonschema:"new name"`
	Cron              *string            `json:"cron,omitempty" jsonschema:"new cron expression; makes it a cron check"`
	IntervalSeconds   *int64             `json:"interval_seconds,omitempty" jsonschema:"new interval in seconds; makes it an interval check"`
	TimeZone          *string            `json:"time_zone,omitempty" jsonschema:"new IANA time zone"`
	GraceSeconds      *int64             `json:"grace_seconds,omitempty" jsonschema:"new grace period in seconds"`
	MaxRuntimeSeconds *int64             `json:"max_runtime_seconds,omitempty" jsonschema:"new maximum run time in seconds; 0 removes the limit"`
	HeartbeatSeconds  *int64             `json:"heartbeat_seconds,omitempty" jsonschema:"new heartbeat in seconds (30 to 86400); 0 turns it off"`
	Assertions        *[]api.Assertion   `json:"assertions,omitempty" jsonschema:"replaces the rules on reported values; empty for none"`
	AlertEmails       *[]string          `json:"alert_emails,omitempty" jsonschema:"replaces the addresses that get alerts; empty for none"`
	ChannelIDs        *[]int64           `json:"channel_ids,omitempty" jsonschema:"replaces the Slack, Telegram, ntfy, Pushover and webhook channels to alert, by id from list_channels; empty for none"`
	EmailKeywords     *api.EmailKeywords `json:"email_keywords,omitempty" jsonschema:"replaces all three lists of words in the subject of an email to the check's email_address that say what it reports; a list left out is cleared, so {} makes every email a success"`
}

type deleteIn struct {
	Check       string `json:"check" jsonschema:"the check's name (exact) or id"`
	ConfirmName string `json:"confirm_name" jsonschema:"the check's name, exactly, to confirm"`
}

type deleteOut struct {
	Deleted string `json:"deleted" jsonschema:"the id of the deleted check"`
	Name    string `json:"name"`
}

type reportIn struct {
	Check    string             `json:"check" jsonschema:"the check's name (exact) or id"`
	Event    string             `json:"event" jsonschema:"start, success, fail, exit_code or log"`
	ExitCode *int               `json:"exit_code,omitempty" jsonschema:"for event exit_code: 0 is success, anything else failure"`
	RunID    string             `json:"run_id,omitempty" jsonschema:"ties a start to its finish; start makes one when left out"`
	Message  string             `json:"message,omitempty" jsonschema:"text stored with the ping, e.g. a summary or the error (the last 10 KB are kept)"`
	Metrics  map[string]float64 `json:"metrics,omitempty" jsonschema:"numbers the run reports, by name (lower-case letters, digits, _), e.g. {\"rows\": 1200}; the check's assertions are tested against them on success"`
}

type reportOut struct {
	Check string `json:"check" jsonschema:"the check's name"`
	Sent  string `json:"sent" jsonschema:"the ping kind sent"`
	RunID string `json:"run_id,omitempty" jsonschema:"pass this with the finishing report_run"`
	// HeartbeatSeconds tells the agent how often to report during a run.
	HeartbeatSeconds int64 `json:"heartbeat_seconds,omitempty" jsonschema:"during a run the check goes down as stalled if no ping comes for this long: send event log (same run_id) more often than this"`
}

type whoamiOut struct {
	Me *api.Me `json:"me"`
}

// ---- handlers ----

func (h *handlers) whoami(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, whoamiOut, error) {
	me, err := h.o.Client.Me(ctx)
	if err != nil {
		return nil, whoamiOut{}, err
	}
	return nil, whoamiOut{Me: me}, nil
}

func (h *handlers) listChecks(ctx context.Context, _ *mcp.CallToolRequest, in listChecksIn) (*mcp.CallToolResult, listChecksOut, error) {
	checks, err := h.o.Client.ListChecks(ctx)
	if err != nil {
		return nil, listChecksOut{}, err
	}
	out := listChecksOut{Checks: []CheckSummary{}, Counts: map[string]int{}}
	search := strings.ToLower(in.Search)
	for _, c := range checks {
		out.Counts[c.Status]++
		if in.Status != "" && c.Status != in.Status {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(c.Name), search) {
			continue
		}
		out.Checks = append(out.Checks, CheckSummary{
			ID: c.ID, Name: c.Name, Status: c.Status, Cron: c.Cron, TimeZone: c.TimeZone,
			Interval: c.IntervalSeconds, LastPingAt: c.LastPingAt,
			RunStartedAt: c.RunStartedAt, NextDeadline: c.NextDeadline,
		})
	}
	out.Matched = len(out.Checks)
	// Down checks first: they are what an agent is usually asked about.
	sort.SliceStable(out.Checks, func(i, j int) bool {
		return out.Checks[i].Status == "down" && out.Checks[j].Status != "down"
	})
	n := in.Limit
	if n <= 0 {
		n = 100
	}
	if n < len(out.Checks) {
		out.Checks = out.Checks[:n]
	}
	return nil, out, nil
}

func (h *handlers) getCheck(ctx context.Context, _ *mcp.CallToolRequest, in CheckRef) (*mcp.CallToolResult, checkOut, error) {
	c, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, checkOut{}, err
	}
	return nil, checkOut{Check: c}, nil
}

func (h *handlers) listPings(ctx context.Context, _ *mcp.CallToolRequest, in historyIn) (*mcp.CallToolResult, pingsOut, error) {
	c, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, pingsOut{}, err
	}
	pings, err := h.o.Client.ListPings(ctx, c.ID, limit(in.Limit))
	if pings == nil {
		pings = []api.Ping{}
	}
	return nil, pingsOut{Pings: pings}, err
}

func (h *handlers) getOutput(ctx context.Context, _ *mcp.CallToolRequest, in outputIn) (*mcp.CallToolResult, outputOut, error) {
	c, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, outputOut{}, err
	}
	var p *api.PingDetail
	if in.PingID > 0 {
		p, err = h.o.Client.GetPing(ctx, c.ID, in.PingID)
	} else {
		p, err = h.o.Client.LatestOutput(ctx, c.ID)
	}
	if err != nil {
		return nil, outputOut{}, err
	}
	return nil, outputOut{Ping: p}, nil
}

func (h *handlers) listEvents(ctx context.Context, _ *mcp.CallToolRequest, in historyIn) (*mcp.CallToolResult, eventsOut, error) {
	c, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, eventsOut{}, err
	}
	events, err := h.o.Client.ListEvents(ctx, c.ID, limit(in.Limit))
	if events == nil {
		events = []api.Event{}
	}
	return nil, eventsOut{Events: events}, err
}

func limit(n int) int {
	if n <= 0 {
		return 20
	}
	return n
}

// keywords sends a list left out as an empty one, which is what the API takes
// it for.
func keywords(k *api.EmailKeywords) *api.EmailKeywords {
	if k == nil {
		return nil
	}
	list := func(l []string) []string { return append([]string{}, l...) }
	return &api.EmailKeywords{Success: list(k.Success), Fail: list(k.Fail), Start: list(k.Start)}
}

func (h *handlers) createCheck(ctx context.Context, _ *mcp.CallToolRequest, in createIn) (*mcp.CallToolResult, checkOut, error) {
	if (in.Cron == "") == (in.IntervalSeconds == 0) {
		return nil, checkOut{}, errors.New("give cron or interval_seconds, one of them")
	}
	c, err := h.o.Client.CreateCheck(ctx, api.NewCheck{
		Name: in.Name, Cron: in.Cron, IntervalSeconds: in.IntervalSeconds, TimeZone: in.TimeZone,
		GraceSeconds: in.GraceSeconds, MaxRuntimeSeconds: in.MaxRuntimeSeconds,
		HeartbeatSeconds: in.HeartbeatSeconds, Assertions: in.Assertions,
		AlertEmails: in.AlertEmails, ChannelIDs: in.ChannelIDs, EmailKeywords: keywords(in.EmailKeywords),
	})
	if err != nil {
		return nil, checkOut{}, err
	}
	return nil, checkOut{Check: c}, nil
}

func (h *handlers) updateCheck(ctx context.Context, _ *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, checkOut, error) {
	p := api.CheckPatch{
		Name: in.Name, Cron: in.Cron, IntervalSeconds: in.IntervalSeconds, TimeZone: in.TimeZone,
		GraceSeconds: in.GraceSeconds, MaxRuntimeSeconds: in.MaxRuntimeSeconds,
		HeartbeatSeconds: in.HeartbeatSeconds, Assertions: in.Assertions,
		AlertEmails: in.AlertEmails, ChannelIDs: in.ChannelIDs, EmailKeywords: keywords(in.EmailKeywords),
	}
	if p == (api.CheckPatch{}) {
		return nil, checkOut{}, errors.New("nothing to change: give at least one field besides check")
	}
	found, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, checkOut{}, err
	}
	c, err := h.o.Client.UpdateCheck(ctx, found.ID, p)
	if err != nil {
		return nil, checkOut{}, err
	}
	return nil, checkOut{Check: c}, nil
}

func (h *handlers) pause(pause bool) mcp.ToolHandlerFor[CheckRef, checkOut] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in CheckRef) (*mcp.CallToolResult, checkOut, error) {
		found, err := h.o.Client.FindCheck(ctx, in.Check)
		if err != nil {
			return nil, checkOut{}, err
		}
		c, err := h.o.Client.PauseCheck(ctx, found.ID, pause)
		if err != nil {
			return nil, checkOut{}, err
		}
		return nil, checkOut{Check: c}, nil
	}
}

func (h *handlers) deleteCheck(ctx context.Context, _ *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, deleteOut, error) {
	found, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, deleteOut{}, err
	}
	if in.ConfirmName != found.Name {
		return nil, deleteOut{}, fmt.Errorf("not deleted: confirm_name must be %q exactly", found.Name)
	}
	if err := h.o.Client.DeleteCheck(ctx, found.ID); err != nil {
		return nil, deleteOut{}, err
	}
	return nil, deleteOut{Deleted: found.ID, Name: found.Name}, nil
}

func (h *handlers) reportRun(ctx context.Context, _ *mcp.CallToolRequest, in reportIn) (*mcp.CallToolResult, reportOut, error) {
	at := time.Now()
	var kind api.Kind
	switch in.Event {
	case "start", "success", "fail", "log":
		kind = api.Kind(in.Event)
	case "exit_code":
		if in.ExitCode == nil {
			return nil, reportOut{}, errors.New("event exit_code needs exit_code")
		}
		if *in.ExitCode < 0 || *in.ExitCode > 255 {
			return nil, reportOut{}, errors.New("exit_code must be 0 to 255")
		}
		kind = api.ExitCode(*in.ExitCode)
	default:
		return nil, reportOut{}, fmt.Errorf("unknown event %q: use start, success, fail, exit_code or log", in.Event)
	}
	rid := in.RunID
	if rid == "" && kind == "start" {
		rid = run.NewRunID()
	}
	found, err := h.o.Client.FindCheck(ctx, in.Check)
	if err != nil {
		return nil, reportOut{}, err
	}
	var body []byte
	if in.Message != "" {
		body = []byte(in.Message)
	}
	names := make([]string, 0, len(in.Metrics))
	for n := range in.Metrics {
		names = append(names, n)
	}
	sort.Strings(names)
	var metrics []string
	for _, n := range names {
		m := n + ":" + strconv.FormatFloat(in.Metrics[n], 'g', -1, 64)
		if !api.ValidMetric(m) {
			return nil, reportOut{}, fmt.Errorf("bad metric name %q: use lower-case letters, digits and _, starting with a letter", n)
		}
		metrics = append(metrics, m)
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := h.o.Pinger.PingAt(pctx, at, found.PingURL, kind, rid, body, metrics); err != nil {
		return nil, reportOut{}, err
	}
	return nil, reportOut{Check: found.Name, Sent: string(kind), RunID: rid, HeartbeatSeconds: found.HeartbeatSeconds}, nil
}
