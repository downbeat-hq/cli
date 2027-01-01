// Package mcpserver is Downbeat as an MCP server: tools that let an AI
// agent do what the Downbeat API can do, and report runs, its own long runs
// included. The tools for checks are written by hand; those for every other
// operation are made from the API's description.
//
// It is for the command downbeat mcp, which serves one person over stdin and
// stdout, and for a server that serves many callers over HTTP. It is public so
// that Downbeat's own code in another module can import it: its interface may
// change with any 0.x version.
//
// [Load] makes the tools from a description, and [Tools.Server] builds a server
// for the SDK's transports. The package sends nothing about the machine it runs
// on: keys, addresses and names come from [Options].
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options configure a server. Give Key or Transport, or both.
type Options struct {
	// Key returns the API key, or another bearer token, of whoever makes this
	// call of a tool. It is asked at every call, and what it returns is used for
	// that call only. Its error, and an empty or blank key, end the call before
	// anything is sent; the caller sees the error.
	//
	// A server over HTTP finds the caller in req.Extra.Header. What its
	// middleware put in the request's context is in ctx, but only with the
	// Stateless option of the SDK's handler: otherwise every call of a session
	// has the context of its first request.
	//
	// Without Key, requests carry no Authorization header, for a Transport that
	// knows the caller from the request's context.
	Key func(ctx context.Context, req *mcp.CallToolRequest) (string, error)
	// Transport sends the requests to the API and to the ping URLs. Their
	// context comes from the context of the tool call. Redirects are not
	// followed: they are an error. The caller sees the errors. When nil it is
	// http.DefaultTransport, which takes a proxy from the environment.
	Transport http.RoundTripper
	// BaseURL is the address of the API, https://app.downbeat.sh when empty.
	BaseURL string
	// UserAgent goes with every request. Downbeat shows it with a ping.
	UserAgent string
	// Once makes report_run send its ping once. Otherwise it tries up to four
	// times, seconds apart, when Downbeat cannot be reached or is overloaded.
	Once bool
	// Panicked hears of a panic: in which tool, or which MCP method when it was
	// not in a tool, what it was, and the stack. The panic ends that call only,
	// and the caller learns no more than that something went wrong. Nil ignores
	// the details, and a panic of Panicked itself is ignored too.
	//
	// Not caught, so the end of the process: a panic in middleware added after
	// Server returned, which runs around all this, and one in another goroutine
	// than the one that handles the request, such as one that Transport starts.
	Panicked func(ctx context.Context, where string, value any, stack []byte)
	// Shared is for a server with many callers, over HTTP. It tells clients that
	// the list of tools never changes while the server runs, so that they do
	// not wait for news: subscriptions/listen ends at once instead of holding a
	// connection open. And it marks that list and the instructions as private
	// to the caller, because a server for another role has others.
	Shared bool
	// Version is the server's own version, for clients to show.
	Version string
	// Allowed says whether an operation of the API, by its operationId, is for
	// the callers of this server, such as those with one role: the description
	// gives roles only in its prose. A tool is left out unless every operation
	// it calls is allowed. It is asked while the server is built. Nil allows
	// all. This is no access control: the API must still check every request.
	//
	// The API needs no key for pings (ping, pingStart and so on, behind
	// report_run), so decide those on purpose.
	Allowed func(operationID string) bool
	// ReadOnly leaves out every tool that changes something, pings
	// included.
	ReadOnly bool
	// Only keeps the tools of these areas (see Tools.Areas), and whoami. Empty
	// for all.
	Only []string
}

const aboutDownbeat = `Downbeat watches scheduled jobs (cron, Kubernetes CronJobs, CI, long agent runs). ` +
	`Each check expects pings on a cron schedule or at an interval and alerts when one is late, missing or reports failure. `

const aboutChecks = `A new check is watched at once: it goes down if its first run is not reported by next_deadline. ` +
	`Tools take a check by its name or id. `

const aboutReporting = `To report a long task of your own, call report_run with event "start" ` +
	`before it, keep the run_id it returns, and call report_run with "success" or "fail" and that run_id after it. ` +
	`If start returns heartbeat_seconds, call report_run with "log" and the same run_id more often than that while you work. `

const aboutSecrets = `A check's ping_url and email_address are secrets: do not show them to others or write them into public places. `

const aboutOthers = `Other tools take ids: get them from the list tools, also check_ids and channel_ids. ` +
	`Ask the user before you delete, remove or revoke anything. ` +
	`Billing can be read here; only a person can change it, in the web app. The same goes for how people sign in. ` +
	`Areas of the tools offered: `

// Tools are the tools for an API description. One value can make any number of
// servers, also at the same time.
type Tools struct {
	d   description
	ops []*apiTool
}

// Load makes the tools for description, an OpenAPI description of the Downbeat
// API in JSON. It fails on an operation that it has no rule for.
func Load(description []byte) (*Tools, error) {
	t := &Tools{}
	if err := json.Unmarshal(description, &t.d); err != nil {
		return nil, fmt.Errorf("the API description: %w", err)
	}
	ops, err := t.d.tools()
	if err != nil {
		return nil, err
	}
	t.ops = ops
	return t, nil
}

// Server builds a server with the tools that o leaves in. It can serve any
// number of callers at the same time.
func (t *Tools) Server(o Options) (*mcp.Server, error) {
	if o.Key == nil && o.Transport == nil {
		return nil, errors.New("mcpserver: give a Key, or a Transport that knows the caller")
	}
	for _, a := range o.Only {
		if err := t.known(a); err != nil {
			return nil, fmt.Errorf("mcpserver: %w", err)
		}
	}
	b := &builder{o: o, areas: o.Only, filled: map[string]bool{}, added: map[string]bool{}, client: newClient(o)}
	if len(b.areas) == 0 {
		b.areas = t.Areas()
	}
	f := false
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &f}
	addByHand(b, "", &mcp.Tool{Name: "whoami", Title: "Who am I",
		Description: "The Downbeat account and role of the API key this server uses.",
		Annotations: read}, whoami)
	b.addCheckTools(read)
	for _, op := range t.ops {
		add(b, op.area, op.calls(), op.tool, op.call)
	}

	areas := slices.DeleteFunc(slices.Clone(b.areas), func(a string) bool { return !b.filled[a] })
	instructions := aboutDownbeat
	if slices.Contains(areas, checksArea) {
		instructions += aboutChecks
		if b.added["report_run"] {
			instructions += aboutReporting
		}
		instructions += aboutSecrets
	}
	instructions += aboutOthers + strings.Join(areas, ", ") + "."
	so := &mcp.ServerOptions{Instructions: instructions}
	if o.Shared {
		// The library's default promises to tell of changes to the tools, and
		// to send logs, which this server never does.
		so.Capabilities = &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
		so.SetCacheable = func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope = "private" }
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "downbeat", Title: "Downbeat", Version: o.Version}, so)
	s.AddReceivingMiddleware(o.catch)
	for _, addTo := range b.tools {
		addTo(s)
	}
	return s, nil
}

// catch turns a panic into an answer. The MCP library does not, so one would
// end the process.
func (o Options) catch(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (res mcp.Result, err error) {
		done := false
		defer func() {
			value := recover()
			if done { // not value == nil: GODEBUG can make that a panic too
				return
			}
			stack := debug.Stack()
			where := method
			broken := errors.New("something went wrong inside Downbeat. If this was to change something, check whether it did before you try again")
			if call, ok := req.(*mcp.CallToolRequest); ok {
				if call != nil && call.Params != nil {
					where = call.Params.Name
				}
				failed := &mcp.CallToolResult{}
				failed.SetError(broken)
				res, err = failed, nil
			} else {
				res, err = nil, broken
			}
			if o.Panicked != nil {
				defer func() { _ = recover() }()
				o.Panicked(ctx, where, value, stack)
			}
		}()
		res, err = next(ctx, method, req)
		done = true
		return res, err
	}
}

// A builder collects the tools of a server.
type builder struct {
	o      Options
	areas  []string        // those asked for
	filled map[string]bool // those with a tool
	added  map[string]bool // the tools by name
	tools  []func(*mcp.Server)
	client client // without a key
}

func (b *builder) allowed(operations []string) bool {
	return b.o.Allowed == nil || !slices.ContainsFunc(operations, func(id string) bool { return !b.o.Allowed(id) })
}

// A client calls the API for one caller.
type client struct {
	api.Client
	pinger *api.Pinger
}

func newClient(o Options) client {
	c := client{*api.New(o.BaseURL, "", o.UserAgent), api.NewPinger(o.UserAgent)}
	c.HTTP.Transport, c.pinger.HTTP.Transport = o.Transport, o.Transport
	// Another address must not get the key, nor the same request a second time.
	stay := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTP.CheckRedirect, c.pinger.HTTP.CheckRedirect = stay, stay
	c.NoKey = o.Key == nil
	if o.Once {
		c.pinger.Attempts = 1
	}
	return c
}

// add adds a tool that calls these operations, unless the options leave it
// out. A tool without an area is in all. Each call of it gets a client of its
// own, so that no call can meet the key of another.
func add[In, Out any](b *builder, area string, operations []string, t *mcp.Tool, call func(context.Context, *client, In) (Out, error)) {
	if area != "" && !slices.Contains(b.areas, area) || b.o.ReadOnly && !t.Annotations.ReadOnlyHint || !b.allowed(operations) {
		return
	}
	b.filled[area], b.added[t.Name] = true, true
	handler := func(ctx context.Context, req *mcp.CallToolRequest, in In) (_ *mcp.CallToolResult, out Out, err error) {
		cl := b.client
		if b.o.Key != nil {
			if cl.APIKey, err = b.o.Key(ctx, req); err != nil {
				return nil, out, err
			}
			if strings.TrimSpace(cl.APIKey) == "" {
				return nil, out, errors.New("this call came without an API key")
			}
		}
		out, err = call(ctx, &cl, in)
		return nil, out, err
	}
	b.tools = append(b.tools, func(s *mcp.Server) { mcp.AddTool(s, t, handler) })
}

func addByHand[In, Out any](b *builder, area string, t *mcp.Tool, call func(context.Context, *client, In) (Out, error)) {
	add(b, area, calls(t.Name), t, call)
}

// calls lists the operations that a tool written by hand calls: those it stands
// for, and those that find a check by its name or the newest output.
func calls(tool string) []string {
	var ids []string
	for id, e := range leftOut {
		if e.tool == tool {
			ids = append(ids, id)
		}
	}
	switch tool {
	case "whoami", "list_checks", "create_check":
		return ids
	case "get_output":
		ids = append(ids, "listPings")
	}
	return append(ids, "getCheck", "listChecks")
}

// addCheckTools adds the tools written by hand, except whoami. Each stands in
// for the operations that leftOut names it for.
func (b *builder) addCheckTools(read *mcp.ToolAnnotations) {
	t, f := true, false
	addByHand(b, checksArea, &mcp.Tool{Name: "list_checks", Title: "List checks",
		Description: "All checks of the account with status (new, up, running, down, paused), schedule and last ping. " +
			"new: waiting for a run that is not overdue. down: until a run succeeds, so also while the next run is in progress (run_started_at is set then). Optionally filter by status or by text in the name.",
		Annotations: read}, listChecks)
	addByHand(b, checksArea, &mcp.Tool{Name: "get_check", Title: "Get a check",
		Description: "One check in full, by name or id, including its ping URL, alert settings, next deadline and the start of a run in progress (run_started_at). last_ping_at is null until the job first reports a run.",
		Annotations: read}, getCheck)
	addByHand(b, checksArea, &mcp.Tool{Name: "list_pings", Title: "List a check's pings",
		Description: "Recent pings of a check, newest first: id, kind, exit code, run time, run id, and has_body when the job sent output (read it with get_output). " +
			"broken_assertion says which rule made a reported success a fail, and the value, e.g. rows > 1000, got 412. A ping with test true was sent from Downbeat, not by the job, and changed nothing about the check.",
		Annotations: read}, listPings)
	addByHand(b, checksArea, &mcp.Tool{Name: "get_output", Title: "Get a run's output",
		Description: "What a job sent with a ping: the output that downbeat run captured (its last 10 KB) or a message. Without ping_id, the newest ping that has output. Use it to see why a job failed.",
		Annotations: read}, getOutput)
	addByHand(b, checksArea, &mcp.Tool{Name: "list_events", Title: "List a check's events",
		Description: "Recent times a check went down or came back up, newest first. Reasons: missed (no run by the deadline), failed, runtime (a run took too long), stalled (no heartbeat), assertion (detail says which rule), " +
			"recovered (a success, or a pause while down: see detail), maintenance (still down when no maintenance window covers it any more), " +
			"flapping (alerts stop after 20 events in an hour; this one follows if the check is still down when it is under that again). New reasons can be added. muted: no alert was sent for this event; otherwise alerts says how it went for each address and channel.",
		Annotations: read}, listEvents)
	addByHand(b, checksArea, &mcp.Tool{Name: "create_check", Title: "Create a check",
		Description: "Make a check. Give cron (with time_zone) or interval_seconds. The check is watched at once: it goes down and alerts if no run is reported by next_deadline, the first expected run plus the grace period.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}}, createCheck)
	addByHand(b, checksArea, &mcp.Tool{Name: "update_check", Title: "Change a check",
		Description: "Change only the fields given. Giving cron makes it a cron check, interval_seconds an interval check. alert_emails, channel_ids, assertions and email_keywords replace what is there.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, updateCheck)
	addByHand(b, checksArea, &mcp.Tool{Name: "pause_check", Title: "Pause a check",
		Description: "Stop expecting pings and alerting for a check, e.g. during maintenance. Pings are still stored. Pausing a check that is down ends the outage, without an alert.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, pauseCheck(true))
	addByHand(b, checksArea, &mcp.Tool{Name: "resume_check", Title: "Resume a check",
		Description: "Expect pings again for a paused check. It is up if its last run succeeded, otherwise new until its next success. Refused while the check's Kubernetes CronJob is suspended or the plan has no room for it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, IdempotentHint: true, OpenWorldHint: &f}}, pauseCheck(false))
	addByHand(b, checksArea, &mcp.Tool{Name: "delete_check", Title: "Delete a check",
		Description: "Delete a check with all its pings and events; its ping URL stops working. Cannot be undone. confirm_name must equal the check's name exactly. Ask the user before calling this.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &t, IdempotentHint: true, OpenWorldHint: &f}}, deleteCheck)
	addByHand(b, checksArea, &mcp.Tool{Name: "report_run", Title: "Report a run",
		Description: "Send a ping to a check: start before a job (returns a run_id), then success, fail or exit_code after it with the same run_id, or log to store a message. " +
			"The run time is measured from the last start: overlapping runs of one check are not kept apart. " +
			"A fail or non-zero exit code takes the check down and alerts its channels at once.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}}, reportRun)
}

// ---- inputs and outputs ----

// checkRef names one check.
type checkRef struct {
	Check string `json:"check" jsonschema:"the check's name (exact) or id"`
}

type listChecksIn struct {
	Status string `json:"status,omitempty" jsonschema:"only checks with this status: new, up, running, down or paused"`
	Search string `json:"search,omitempty" jsonschema:"only checks whose name contains this text (case ignored)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most checks to return, 1 to 500 (default 100); down checks come first"`
}

// checkSummary is a check without its secrets, for lists.
type checkSummary struct {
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
	Checks  []checkSummary `json:"checks"`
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

func whoami(ctx context.Context, cl *client, _ struct{}) (whoamiOut, error) {
	me, err := cl.Me(ctx)
	if err != nil {
		return whoamiOut{}, err
	}
	return whoamiOut{Me: me}, nil
}

func listChecks(ctx context.Context, cl *client, in listChecksIn) (listChecksOut, error) {
	checks, err := cl.ListChecks(ctx)
	if err != nil {
		return listChecksOut{}, err
	}
	out := listChecksOut{Checks: []checkSummary{}, Counts: map[string]int{}}
	search := strings.ToLower(in.Search)
	for _, c := range checks {
		out.Counts[c.Status]++
		if in.Status != "" && c.Status != in.Status {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(c.Name), search) {
			continue
		}
		out.Checks = append(out.Checks, checkSummary{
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
	return out, nil
}

func getCheck(ctx context.Context, cl *client, in checkRef) (checkOut, error) {
	c, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return checkOut{}, err
	}
	return checkOut{Check: c}, nil
}

func listPings(ctx context.Context, cl *client, in historyIn) (pingsOut, error) {
	c, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return pingsOut{}, err
	}
	pings, err := cl.ListPings(ctx, c.ID, limit(in.Limit))
	if pings == nil {
		pings = []api.Ping{}
	}
	return pingsOut{Pings: pings}, err
}

func getOutput(ctx context.Context, cl *client, in outputIn) (outputOut, error) {
	c, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return outputOut{}, err
	}
	var p *api.PingDetail
	if in.PingID > 0 {
		p, err = cl.GetPing(ctx, c.ID, in.PingID)
	} else {
		p, err = cl.LatestOutput(ctx, c.ID)
	}
	if err != nil {
		return outputOut{}, err
	}
	return outputOut{Ping: p}, nil
}

func listEvents(ctx context.Context, cl *client, in historyIn) (eventsOut, error) {
	c, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return eventsOut{}, err
	}
	events, err := cl.ListEvents(ctx, c.ID, limit(in.Limit))
	if events == nil {
		events = []api.Event{}
	}
	return eventsOut{Events: events}, err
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

func createCheck(ctx context.Context, cl *client, in createIn) (checkOut, error) {
	if (in.Cron == "") == (in.IntervalSeconds == 0) {
		return checkOut{}, errors.New("give cron or interval_seconds, one of them")
	}
	c, err := cl.CreateCheck(ctx, api.NewCheck{
		Name: in.Name, Cron: in.Cron, IntervalSeconds: in.IntervalSeconds, TimeZone: in.TimeZone,
		GraceSeconds: in.GraceSeconds, MaxRuntimeSeconds: in.MaxRuntimeSeconds,
		HeartbeatSeconds: in.HeartbeatSeconds, Assertions: in.Assertions,
		AlertEmails: in.AlertEmails, ChannelIDs: in.ChannelIDs, EmailKeywords: keywords(in.EmailKeywords),
	})
	if err != nil {
		return checkOut{}, err
	}
	return checkOut{Check: c}, nil
}

func updateCheck(ctx context.Context, cl *client, in updateIn) (checkOut, error) {
	p := api.CheckPatch{
		Name: in.Name, Cron: in.Cron, IntervalSeconds: in.IntervalSeconds, TimeZone: in.TimeZone,
		GraceSeconds: in.GraceSeconds, MaxRuntimeSeconds: in.MaxRuntimeSeconds,
		HeartbeatSeconds: in.HeartbeatSeconds, Assertions: in.Assertions,
		AlertEmails: in.AlertEmails, ChannelIDs: in.ChannelIDs, EmailKeywords: keywords(in.EmailKeywords),
	}
	if p == (api.CheckPatch{}) {
		return checkOut{}, errors.New("nothing to change: give at least one field besides check")
	}
	found, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return checkOut{}, err
	}
	c, err := cl.UpdateCheck(ctx, found.ID, p)
	if err != nil {
		return checkOut{}, err
	}
	return checkOut{Check: c}, nil
}

func pauseCheck(pause bool) func(context.Context, *client, checkRef) (checkOut, error) {
	return func(ctx context.Context, cl *client, in checkRef) (checkOut, error) {
		found, err := cl.FindCheck(ctx, in.Check)
		if err != nil {
			return checkOut{}, err
		}
		c, err := cl.PauseCheck(ctx, found.ID, pause)
		if err != nil {
			return checkOut{}, err
		}
		return checkOut{Check: c}, nil
	}
}

func deleteCheck(ctx context.Context, cl *client, in deleteIn) (deleteOut, error) {
	found, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return deleteOut{}, err
	}
	if in.ConfirmName != found.Name {
		return deleteOut{}, fmt.Errorf("not deleted: confirm_name must be %q exactly", found.Name)
	}
	if err := cl.DeleteCheck(ctx, found.ID); err != nil {
		return deleteOut{}, err
	}
	return deleteOut{Deleted: found.ID, Name: found.Name}, nil
}

func reportRun(ctx context.Context, cl *client, in reportIn) (reportOut, error) {
	at := time.Now()
	var kind api.Kind
	switch in.Event {
	case "start", "success", "fail", "log":
		kind = api.Kind(in.Event)
	case "exit_code":
		if in.ExitCode == nil {
			return reportOut{}, errors.New("event exit_code needs exit_code")
		}
		if *in.ExitCode < 0 || *in.ExitCode > 255 {
			return reportOut{}, errors.New("exit_code must be 0 to 255")
		}
		kind = api.ExitCode(*in.ExitCode)
	default:
		return reportOut{}, fmt.Errorf("unknown event %q: use start, success, fail, exit_code or log", in.Event)
	}
	rid := in.RunID
	if rid == "" && kind == "start" {
		rid = api.NewRunID()
	}
	found, err := cl.FindCheck(ctx, in.Check)
	if err != nil {
		return reportOut{}, err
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
			return reportOut{}, fmt.Errorf("bad metric name %q: use lower-case letters, digits and _, starting with a letter", n)
		}
		metrics = append(metrics, m)
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cl.pinger.PingAt(pctx, at, found.PingURL, kind, rid, body, metrics); err != nil {
		return reportOut{}, err
	}
	return reportOut{Check: found.Name, Sent: string(kind), RunID: rid, HeartbeatSeconds: found.HeartbeatSeconds}, nil
}
