package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/fake"
	"github.com/downbeat-hq/cli/internal/openapi"
	"github.com/downbeat-hq/cli/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connect returns a session with the tools for checks.
func connect(t *testing.T, f *fake.Server, readOnly bool) *mcp.ClientSession {
	t.Helper()
	return connectTo(t, server(t, openapi.JSON, mcpserver.Options{BaseURL: f.URL, Version: "test",
		ReadOnly: readOnly, Only: []string{"checks"}}))
}

// call calls a tool and decodes its structured result into out. It fails
// the test unless the tool's error state is wantErr.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, wantErr bool, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if res.IsError != wantErr {
		t.Fatalf("%s: IsError=%v: %s", name, res.IsError, text)
	}
	if out != nil && !wantErr {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return text
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func TestTools(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, false)

	has(t, toolNames(t, cs), append(append([]string{"whoami"}, byHandRead...), byHandChange...), []string{"create_channel"})

	var created struct{ Check api.Check }
	call(t, cs, "create_check", map[string]any{"name": "agent: refactor", "interval_seconds": 3600, "grace_seconds": 120}, false, &created)
	if created.Check.IntervalSeconds != 3600 || created.Check.GraceSeconds != 120 {
		t.Fatalf("created %+v", created.Check)
	}
	call(t, cs, "create_check", map[string]any{"name": "neither"}, true, nil)

	var list struct {
		Checks []api.Check
		Counts map[string]int
	}
	f.AddCheck("nightly backup")
	call(t, cs, "list_checks", map[string]any{"search": "BACKUP"}, false, &list)
	if len(list.Checks) != 1 || list.Checks[0].Name != "nightly backup" || list.Counts["new"] != 2 {
		t.Fatalf("list %+v", list)
	}
	var all struct {
		Checks  []api.Check
		Matched int
	}
	call(t, cs, "list_checks", map[string]any{"limit": 1}, false, &all)
	if len(all.Checks) != 1 || all.Matched != 2 {
		t.Fatalf("list %+v", list)
	}

	// A long run: start returns a run id, the finish uses it.
	var rep struct {
		Check, Sent string
		RunID       string `json:"run_id"`
	}
	call(t, cs, "report_run", map[string]any{"check": "agent: refactor", "event": "start"}, false, &rep)
	if rep.Sent != "start" || rep.RunID == "" {
		t.Fatalf("start %+v", rep)
	}
	rid := rep.RunID
	call(t, cs, "report_run", map[string]any{"check": created.Check.ID, "event": "exit_code", "exit_code": 2, "run_id": rid, "message": "tests failed"}, false, &rep)
	p := f.Pings()
	if len(p) != 2 || p[0].Kind != "start" || p[1].Kind != "2" || p[1].RunID != rid || p[1].Body != "tests failed" {
		t.Fatalf("pings %+v", p)
	}
	call(t, cs, "report_run", map[string]any{"check": "agent: refactor", "event": "exit_code"}, true, nil)
	call(t, cs, "report_run", map[string]any{"check": "agent: refactor", "event": "done"}, true, nil)

	var got struct{ Check api.Check }
	call(t, cs, "get_check", map[string]any{"check": "agent: refactor"}, false, &got)
	if got.Check.Status != "down" {
		t.Fatalf("status %q", got.Check.Status)
	}
	var pings struct{ Pings []api.Ping }
	call(t, cs, "list_pings", map[string]any{"check": "agent: refactor", "limit": 5}, false, &pings)
	if len(pings.Pings) != 2 || *pings.Pings[0].ExitCode != 2 {
		t.Fatalf("pings %+v", pings)
	}
	var out struct{ Ping api.PingDetail }
	call(t, cs, "get_output", map[string]any{"check": "agent: refactor"}, false, &out)
	if out.Ping.Body != "tests failed" || *out.Ping.ExitCode != 2 {
		t.Fatalf("get_output %+v", out)
	}
	call(t, cs, "get_output", map[string]any{"check": "agent: refactor", "ping_id": 99}, true, nil)
	var events struct{ Events []api.Event }
	call(t, cs, "list_events", map[string]any{"check": "agent: refactor"}, false, &events)
	if len(events.Events) != 1 {
		t.Fatalf("events %+v", events)
	}

	got = struct{ Check api.Check }{}
	call(t, cs, "update_check", map[string]any{"check": "agent: refactor", "cron": "*/5 * * * *", "alert_emails": []string{}}, false, &got)
	if got.Check.Cron != "*/5 * * * *" || got.Check.IntervalSeconds != 0 {
		t.Fatalf("updated %+v", got.Check)
	}
	call(t, cs, "update_check", map[string]any{"check": "agent: refactor"}, true, nil)
	call(t, cs, "pause_check", map[string]any{"check": "agent: refactor"}, false, &got)
	if got.Check.Status != "paused" {
		t.Fatal("not paused")
	}
	call(t, cs, "resume_check", map[string]any{"check": "agent: refactor"}, false, &got)

	// Delete needs the exact name.
	if msg := call(t, cs, "delete_check", map[string]any{"check": "agent: refactor", "confirm_name": "agent"}, true, nil); !strings.Contains(msg, "confirm_name") {
		t.Fatalf("delete message %q", msg)
	}
	call(t, cs, "delete_check", map[string]any{"check": "agent: refactor", "confirm_name": "agent: refactor"}, false, nil)
	if f.Check(created.Check.ID) != nil {
		t.Fatal("not deleted")
	}
	if msg := call(t, cs, "get_check", map[string]any{"check": "agent: refactor"}, true, nil); !strings.Contains(msg, "no check named") {
		t.Fatalf("message %q", msg)
	}

	var me struct{ Me api.Me }
	call(t, cs, "whoami", nil, false, &me)
	if me.Me.Role != "editor" {
		t.Fatalf("me %+v", me)
	}
}

func TestReadOnly(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, true)
	has(t, toolNames(t, cs), append([]string{"whoami"}, byHandRead...), byHandChange)
	if s := cs.InitializeResult().Instructions; strings.Contains(s, "report_run") || !strings.Contains(s, "by its name or id") {
		t.Errorf("instructions %s", s)
	}
}

// A run is over when the tool is called, not once its check is found.
func TestReportThatWaited(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, false)
	f.AddCheck("job")
	f.Took = 50 * time.Millisecond
	for _, event := range []string{"start", "success"} {
		call(t, cs, "report_run", map[string]any{"check": "job", "event": event}, false, nil)
	}
	p := f.Pings()
	if ago, _ := strconv.ParseFloat(p[1].Ago, 64); ago < .05 || p[0].Ago != "" || p[0].PID == p[1].PID {
		t.Fatalf("pings %+v", p)
	}
}

func TestHeartbeatAndMetrics(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, false)

	var created struct{ Check api.Check }
	call(t, cs, "create_check", map[string]any{"name": "agent: migrate", "interval_seconds": 86400, "heartbeat_seconds": 600}, false, &created)
	if created.Check.HeartbeatSeconds != 600 {
		t.Fatalf("created %+v", created.Check)
	}
	var rep struct {
		RunID     string `json:"run_id"`
		Heartbeat int64  `json:"heartbeat_seconds"`
	}
	call(t, cs, "report_run", map[string]any{"check": "agent: migrate", "event": "start"}, false, &rep)
	if rep.Heartbeat != 600 || rep.RunID == "" {
		t.Fatalf("start %+v", rep)
	}
	call(t, cs, "report_run", map[string]any{"check": "agent: migrate", "event": "log", "run_id": rep.RunID, "message": "half done"}, false, nil)
	call(t, cs, "report_run", map[string]any{"check": "agent: migrate", "event": "success", "run_id": rep.RunID,
		"metrics": map[string]any{"tables": 42, "lag_s": 0.25}}, false, nil)
	p := f.Pings()
	if len(p) != 3 || p[1].Kind != "log" || p[1].RunID != rep.RunID {
		t.Fatalf("pings %+v", p)
	}
	if m := p[2].Metrics; len(m) != 2 || m[0] != "lag_s:0.25" || m[1] != "tables:42" {
		t.Fatalf("metrics %v", m)
	}
	var pings struct{ Pings []api.Ping }
	call(t, cs, "list_pings", map[string]any{"check": "agent: migrate"}, false, &pings)
	if pings.Pings[0].Metrics["tables"] != 42 {
		t.Fatalf("list_pings %+v", pings.Pings[0])
	}
	call(t, cs, "report_run", map[string]any{"check": "agent: migrate", "event": "success", "metrics": map[string]any{"Bad Name": 1}}, true, nil)

	call(t, cs, "update_check", map[string]any{"check": "agent: migrate", "heartbeat_seconds": 0,
		"assertions": []map[string]any{{"metric": "tables", "op": ">", "value": 0}}}, false, &created)
	if c := f.Check(created.Check.ID); c.HeartbeatSeconds != 0 || len(c.Assertions) != 1 || c.Assertions[0].Metric != "tables" {
		t.Fatalf("updated %+v", c)
	}
	call(t, cs, "update_check", map[string]any{"check": "agent: migrate", "assertions": []any{}}, false, &created)
	if len(f.Check(created.Check.ID).Assertions) != 0 {
		t.Fatal("assertions not cleared")
	}
}

func TestStateFields(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, false)

	var got struct{ Check api.Check }
	call(t, cs, "create_check", map[string]any{"name": "import", "interval_seconds": 3600,
		"assertions": []map[string]any{{"metric": "rows", "op": ">", "value": 1000}}}, false, &got)
	id := got.Check.ID
	if got.Check.NextDeadline == nil || got.Check.LastPingAt != nil {
		t.Fatalf("new check %+v", got.Check)
	}
	call(t, cs, "report_run", map[string]any{"check": id, "event": "success", "metrics": map[string]any{"rows": 412}}, false, nil)
	call(t, cs, "report_run", map[string]any{"check": id, "event": "start"}, false, nil)

	var list struct{ Checks []api.Check }
	call(t, cs, "list_checks", map[string]any{"status": "down"}, false, &list)
	if len(list.Checks) != 1 || list.Checks[0].RunStartedAt == nil {
		t.Fatalf("down with a run in progress: %+v", list)
	}
	var pings struct{ Pings []api.Ping }
	call(t, cs, "list_pings", map[string]any{"check": id}, false, &pings)
	if p := pings.Pings; len(p) != 2 || p[1].Kind != "fail" || p[1].BrokenAssertion != "rows > 1000, got 412" {
		t.Fatalf("pings %+v", p)
	}

	call(t, cs, "pause_check", map[string]any{"check": id}, false, nil)
	var events struct{ Events []api.Event }
	call(t, cs, "list_events", map[string]any{"check": id}, false, &events)
	if e := events.Events; len(e) != 2 || !e[0].Muted || e[0].Detail != "the check was paused" || e[1].Reason != "assertion" {
		t.Fatalf("events %+v", e)
	}
	f.Suspend(id)
	if msg := call(t, cs, "resume_check", map[string]any{"check": id}, true, nil); !strings.Contains(msg, "its CronJob is suspended") {
		t.Fatalf("resume: %q", msg)
	}
}

// Downbeat can add statuses, kinds and reasons: the tools pass them on.
func TestUnknownValues(t *testing.T) {
	f := fake.New()
	defer f.Close()
	cs := connect(t, f, true)
	c := f.AddCheck("job")
	f.SetStatus(c.ID, "sleeping")
	f.AddPing(fake.Ping{CheckID: c.ID, Kind: "retry"})
	f.AddEvent(c.ID, api.Event{Kind: "sideways", Reason: "moonphase"})

	var list struct {
		Checks []api.Check
		Counts map[string]int
	}
	call(t, cs, "list_checks", map[string]any{"status": "sleeping"}, false, &list)
	if len(list.Checks) != 1 || list.Counts["sleeping"] != 1 {
		t.Fatalf("list %+v", list)
	}
	var pings struct{ Pings []api.Ping }
	call(t, cs, "list_pings", map[string]any{"check": "job"}, false, &pings)
	var events struct{ Events []api.Event }
	call(t, cs, "list_events", map[string]any{"check": "job"}, false, &events)
	if pings.Pings[0].Kind != "retry" || events.Events[0].Reason != "moonphase" {
		t.Fatalf("%+v %+v", pings, events)
	}
}

// internal/importer tests panics in tools.
func TestPanicOutsideTools(t *testing.T) {
	var heard string
	o := mcpserver.Options{Panicked: func(_ context.Context, where string, value any, _ []byte) { heard = where + ": " + value.(string) }}
	res, err := o.Catch(func(context.Context, string, mcp.Request) (mcp.Result, error) { panic("oops") })(t.Context(), "tools/list", nil)
	if res != nil || err == nil || strings.Contains(err.Error(), "oops") || heard != "tools/list: oops" {
		t.Errorf("%v, %v, heard %q", res, err, heard)
	}
}

// Whatever the request is, the panic ends here.
func TestPanicInOddCall(t *testing.T) {
	for _, req := range []mcp.Request{&mcp.CallToolRequest{}, (*mcp.CallToolRequest)(nil)} {
		var heard string
		o := mcpserver.Options{Panicked: func(_ context.Context, where string, _ any, _ []byte) { heard = where }}
		res, err := o.Catch(func(context.Context, string, mcp.Request) (mcp.Result, error) { panic("oops") })(t.Context(), "tools/call", req)
		if r, ok := res.(*mcp.CallToolResult); err != nil || !ok || !r.IsError || heard != "tools/call" {
			t.Errorf("%v, %v, heard %q", res, err, heard)
		}
	}
}

// Old programs can still have a panic that recover returns nil for.
func TestPanicWithNil(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	heard := false
	o := mcpserver.Options{Panicked: func(context.Context, string, any, []byte) { heard = true }}
	_, err := o.Catch(func(context.Context, string, mcp.Request) (mcp.Result, error) { panic(nil) })(t.Context(), "tools/list", nil)
	if err == nil || !heard {
		t.Errorf("%v, heard %v", err, heard)
	}
}

// The key that the example takes from a call.
func TestBearerKey(t *testing.T) {
	for header, want := range map[string]string{"": "", "Bearer dbk_1": "dbk_1", "bearer  dbk_1 ": "dbk_1", "Basic dXNlcjpwYXNz": "", "dbk_1": "", "Bearer": "", "Bearerdbk_1": ""} {
		req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: http.Header{"Authorization": {header}}}}
		if got, err := bearerKey(t.Context(), req); got != want || err != nil {
			t.Errorf("%q: %q, %v", header, got, err)
		}
	}
	if got, err := bearerKey(t.Context(), &mcp.CallToolRequest{}); got != "" || err != nil {
		t.Errorf("no extra: %q, %v", got, err)
	}
}
