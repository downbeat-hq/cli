//go:build e2e

// Package e2e tests the downbeat binary end to end against a real Downbeat:
// every command and the MCP server, with different settings, checking each
// result through the API independently of the CLI's own output.
//
//	DOWNBEAT_URL=https://app.downbeat.sh DOWNBEAT_API_KEY=dbk_... \
//	  go test -tags e2e -count=1 -v ./e2e
//
// The key needs the editor role. DOWNBEAT_BIN may name a built binary;
// otherwise the test builds one. Every check it makes is named
// "e2e test (delete me) ..." and has no alert channels, and is deleted at
// the end. The missed-ping test waits a little over a minute; -short skips
// it.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	bin    string
	client *api.Client
	prefix = "e2e test (delete me) " + time.Now().UTC().Format("150405")
)

func TestMain(m *testing.M) {
	if os.Getenv("DOWNBEAT_API_KEY") == "" || os.Getenv("DOWNBEAT_URL") == "" {
		fmt.Println("e2e: set DOWNBEAT_URL and DOWNBEAT_API_KEY")
		os.Exit(1)
	}
	client = api.New(os.Getenv("DOWNBEAT_URL"), os.Getenv("DOWNBEAT_API_KEY"), "downbeat-cli-e2e")
	bin = os.Getenv("DOWNBEAT_BIN")
	if bin == "" {
		dir, err := os.MkdirTemp("", "downbeat-e2e")
		if err != nil {
			panic(err)
		}
		bin = filepath.Join(dir, "downbeat")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		out, err := exec.Command("go", "build", "-o", bin, "../cmd/downbeat").CombinedOutput()
		if err != nil {
			fmt.Printf("e2e: build: %v\n%s", err, out)
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
	}
	code := m.Run()
	sweep()
	os.Exit(code)
}

// sweep deletes every check this run made, also after a failed test.
func sweep() {
	checks, err := client.ListChecks(context.Background())
	if err != nil {
		fmt.Printf("e2e: sweep: %v\n", err)
		return
	}
	for _, c := range checks {
		if strings.HasPrefix(c.Name, prefix) {
			if err := client.DeleteCheck(context.Background(), c.ID); err != nil {
				fmt.Printf("e2e: sweep %s: %v\n", c.Name, err)
			}
		}
	}
}

type res struct {
	code           int
	stdout, stderr string
}

// cli runs the binary with extra environment variables ("K=V").
func cli(t *testing.T, env []string, stdin string, args ...string) res {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	t.Logf("$ downbeat %s -> %d", strings.Join(args, " "), code)
	return res{code, out.String(), errb.String()}
}

func ok(t *testing.T, r res) res {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	return r
}

func name(s string) string { return prefix + " " + s }

func get(t *testing.T, id string) *api.Check {
	t.Helper()
	c, err := client.GetCheck(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return c
}

func createJSON(t *testing.T, args ...string) *api.Check {
	t.Helper()
	r := ok(t, cli(t, nil, "", append([]string{"checks", "create", "--json"}, args...)...))
	var c api.Check
	if err := json.Unmarshal([]byte(r.stdout), &c); err != nil {
		t.Fatalf("create output: %v\n%s", err, r.stdout)
	}
	// Make sure a failure in a test alerts nobody.
	if len(c.ChannelIDs) > 0 || len(c.AlertEmails) > 0 && !slices.Contains(args, "--email") {
		empty, none := []int64{}, []string{}
		if _, err := client.UpdateCheck(context.Background(), c.ID, api.CheckPatch{ChannelIDs: &empty, AlertEmails: &none}); err != nil {
			t.Fatal(err)
		}
	}
	return &c
}

func pings(t *testing.T, id string) []api.Ping {
	t.Helper()
	p, err := client.ListPings(context.Background(), id, 100)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func events(t *testing.T, id string) []api.Event {
	t.Helper()
	e, err := client.ListEvents(context.Background(), id, 100)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func wantStatus(t *testing.T, id, want string) {
	t.Helper()
	if got := get(t, id).Status; got != want {
		t.Fatalf("status %q, want %q", got, want)
	}
}

func TestWhoami(t *testing.T) {
	r := ok(t, cli(t, nil, "", "whoami", "--json"))
	var me api.Me
	if err := json.Unmarshal([]byte(r.stdout), &me); err != nil {
		t.Fatal(err)
	}
	if me.Role != "editor" && me.Role != "admin" {
		t.Fatalf("the e2e key needs editor or admin, has %q", me.Role)
	}
	if r := ok(t, cli(t, nil, "", "whoami")); !strings.Contains(r.stdout, me.Role) {
		t.Fatalf("whoami: %s", r.stdout)
	}
	r = cli(t, []string{"DOWNBEAT_API_KEY=dbk_wrong"}, "", "whoami")
	if r.code != 1 || !strings.Contains(r.stderr, "401") {
		t.Fatalf("wrong key: %+v", r)
	}
}

func TestCreateSettings(t *testing.T) {
	c := createJSON(t, "--name", name("cron"), "--cron", "30 2 * * 1-5", "--tz", "Asia/Tbilisi",
		"--grace", "15m", "--max-runtime", "2h", "--email", "e2e-1@example.com,e2e-2@example.com")
	got := get(t, c.ID)
	if got.Cron != "30 2 * * 1-5" || got.TimeZone != "Asia/Tbilisi" || got.GraceSeconds != 900 ||
		got.MaxRuntimeSeconds != 7200 || !slices.Equal(got.AlertEmails, []string{"e2e-1@example.com", "e2e-2@example.com"}) ||
		got.Status != "new" || got.IntervalSeconds != 0 {
		t.Fatalf("cron check %+v", got)
	}
	// Watched from the start, before any run.
	if got.NextDeadline == nil || !got.NextDeadline.After(time.Now()) || got.LastPingAt != nil || got.RunStartedAt != nil {
		t.Fatalf("new check %s", js(got))
	}

	c = createJSON(t, "--name", name("interval"), "--every", "1d12h")
	got = get(t, c.ID)
	if got.IntervalSeconds != 129600 || got.Cron != "" || got.GraceSeconds != 300 || got.TimeZone != "UTC" {
		t.Fatalf("interval check %+v", got)
	}
	if d := got.NextDeadline; d == nil || d.Sub(got.CreatedAt).Round(time.Minute) != 36*time.Hour+5*time.Minute {
		t.Fatalf("first deadline %s", js(got))
	}

	c = createJSON(t, "--name", name("macro"), "--cron", "@daily", "--grace", "0")
	if got = get(t, c.ID); got.Cron != "@daily" || got.GraceSeconds != 0 {
		t.Fatalf("macro check %+v", got)
	}

	for _, bad := range [][]string{
		{"--name", name("bad cron"), "--cron", "61 * * * *"},
		{"--name", name("bad tz"), "--cron", "0 3 * * *", "--tz", "Mars/Olympus"},
		{"--name", name("short"), "--every", "10s"},
		{"--name", name("bad email"), "--every", "1h", "--email", "not-an-address"},
	} {
		if r := cli(t, nil, "", append([]string{"checks", "create"}, bad...)...); r.code != 1 || !strings.Contains(r.stderr, "422") {
			t.Errorf("%v: %+v", bad, r)
		}
	}
	for _, bad := range [][]string{
		{"--name", name("both"), "--cron", "0 3 * * *", "--every", "1h"},
		{"--name", name("none")},
		{"--cron", "0 3 * * *"},
		{"--name", name("dur"), "--every", "soon"},
	} {
		if r := cli(t, nil, "", append([]string{"checks", "create"}, bad...)...); r.code != 2 {
			t.Errorf("%v: %+v", bad, r)
		}
	}
}

func TestListGetUpdate(t *testing.T) {
	c := createJSON(t, "--name", name("edit me"), "--cron", "0 3 * * *")

	r := ok(t, cli(t, nil, "", "checks", "list"))
	if !strings.Contains(r.stdout, c.Name) || !strings.Contains(r.stdout, c.ID) {
		t.Fatalf("list does not show the check:\n%s", r.stdout)
	}
	r = ok(t, cli(t, nil, "", "checks", "list", "--json"))
	var list struct{ Checks []api.Check }
	if err := json.Unmarshal([]byte(r.stdout), &list); err != nil || !slices.ContainsFunc(list.Checks, func(x api.Check) bool { return x.ID == c.ID }) {
		t.Fatalf("list --json: %v", err)
	}
	for _, ref := range []string{c.Name, c.ID} {
		if r := ok(t, cli(t, nil, "", "checks", "get", ref)); !strings.Contains(r.stdout, c.PingURL) {
			t.Fatalf("get %s:\n%s", ref, r.stdout)
		}
	}

	steps := []struct {
		args  []string
		check func(*api.Check) bool
	}{
		{[]string{"--every", "2h"}, func(c *api.Check) bool { return c.IntervalSeconds == 7200 && c.Cron == "" }},
		{[]string{"--cron", "*/10 * * * *", "--tz", "Europe/Berlin"}, func(c *api.Check) bool {
			return c.Cron == "*/10 * * * *" && c.IntervalSeconds == 0 && c.TimeZone == "Europe/Berlin"
		}},
		{[]string{"--grace", "45m", "--max-runtime", "20m"}, func(c *api.Check) bool { return c.GraceSeconds == 2700 && c.MaxRuntimeSeconds == 1200 }},
		{[]string{"--max-runtime", "0"}, func(c *api.Check) bool { return c.MaxRuntimeSeconds == 0 && c.GraceSeconds == 2700 }},
		{[]string{"--email", "e2e-3@example.com"}, func(c *api.Check) bool { return slices.Equal(c.AlertEmails, []string{"e2e-3@example.com"}) }},
		{[]string{"--email", ""}, func(c *api.Check) bool { return len(c.AlertEmails) == 0 }},
		{[]string{"--channel", ""}, func(c *api.Check) bool { return len(c.ChannelIDs) == 0 }},
		{[]string{"--name", c.Name + " renamed"}, func(x *api.Check) bool { return x.Name == c.Name+" renamed" }},
	}
	ref := c.Name
	for _, s := range steps {
		ok(t, cli(t, nil, "", append([]string{"checks", "update", ref}, s.args...)...))
		got := get(t, c.ID)
		if !s.check(got) {
			t.Fatalf("after update %v: %+v", s.args, got)
		}
		ref = got.Name
	}
	if r := cli(t, nil, "", "checks", "update", ref, "--tz", "Nowhere/Land"); r.code != 1 {
		t.Fatalf("bad tz update: %+v", r)
	}
	if r := cli(t, nil, "", "checks", "update", ref); r.code != 2 {
		t.Fatalf("empty update: %+v", r)
	}
	if r := cli(t, nil, "", "checks", "get", name("no such check")); r.code != 1 || !strings.Contains(r.stderr, "no check named") {
		t.Fatalf("missing check: %+v", r)
	}
}

func TestPauseResume(t *testing.T) {
	c := createJSON(t, "--name", name("pause"), "--every", "1h")
	ok(t, cli(t, nil, "", "ping", "success", "--check", c.ID))
	wantStatus(t, c.ID, "up")
	if r := ok(t, cli(t, nil, "", "checks", "pause", c.Name)); !strings.Contains(r.stdout, "paused") {
		t.Fatal(r.stdout)
	}
	got := get(t, c.ID)
	if got.Status != "paused" || got.NextDeadline != nil {
		t.Fatalf("paused: %+v", got)
	}
	ok(t, cli(t, nil, "", "checks", "pause", c.Name)) // twice changes nothing
	ok(t, cli(t, nil, "", "checks", "resume", c.Name))
	got = get(t, c.ID)
	if got.Status != "up" || got.NextDeadline == nil || time.Until(*got.NextDeadline) < 55*time.Minute {
		t.Fatalf("resumed: %+v", got)
	}

	// Paused while down: the outage ends with an event that alerts nobody,
	// and the check waits for a success that makes no event.
	ok(t, cli(t, nil, "", "ping", "fail", "--check", c.ID))
	ok(t, cli(t, nil, "", "checks", "pause", c.Name))
	if e := events(t, c.ID); len(e) != 2 || e[0].Kind != "up" || !e[0].Muted || e[0].Detail != "the check was paused" {
		t.Fatalf("events %s", js(e))
	}
	if r := ok(t, cli(t, nil, "", "checks", "events", c.Name)); !strings.Contains(r.stdout, "the check was paused (muted)") {
		t.Fatalf("events table:\n%s", r.stdout)
	}
	ok(t, cli(t, nil, "", "checks", "resume", c.Name))
	wantStatus(t, c.ID, "new")
	ok(t, cli(t, nil, "", "ping", "success", "--check", c.ID))
	wantStatus(t, c.ID, "up")
	if e := events(t, c.ID); len(e) != 2 {
		t.Fatalf("events %s", js(e))
	}
}

func TestDownWhileRunning(t *testing.T) {
	c := createJSON(t, "--name", name("down running"), "--every", "1h")
	ok(t, cli(t, nil, "", "ping", "log", "--check", c.ID, "-m", "not a run"))
	if got := get(t, c.ID); got.LastPingAt != nil || got.Status != "new" {
		t.Fatalf("after a log ping %s", js(got))
	}
	ok(t, cli(t, nil, "", "ping", "fail", "--check", c.ID))
	ok(t, cli(t, nil, "", "ping", "start", "--check", c.ID))
	if got := get(t, c.ID); got.Status != "down" || got.RunStartedAt == nil {
		t.Fatalf("a run after a failure %s", js(got))
	}
	if r := ok(t, cli(t, nil, "", "checks", "get", c.ID)); !strings.Contains(r.stdout, "Run started") {
		t.Fatalf("get:\n%s", r.stdout)
	}
	ok(t, cli(t, nil, "", "ping", "success", "--check", c.ID))
	if got := get(t, c.ID); got.Status != "up" || got.RunStartedAt != nil {
		t.Fatalf("after the run %s", js(got))
	}
}

func TestRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	c := createJSON(t, "--name", name("run"), "--every", "1h", "--max-runtime", "1h")

	// Success: start and exit 0 with one run id and a run time.
	r := ok(t, cli(t, nil, "", "run", "--check", c.Name, "--", "sh", "-c", "echo out; sleep 1"))
	if r.stdout != "out\n" {
		t.Fatalf("stdout %q", r.stdout)
	}
	wantStatus(t, c.ID, "up")
	p := pings(t, c.ID)
	if len(p) != 2 || p[1].Kind != "start" || p[0].Kind != "success" || p[0].ExitCode == nil || *p[0].ExitCode != 0 ||
		p[0].RunID == nil || p[1].RunID == nil || *p[0].RunID != *p[1].RunID || p[0].DurationMS == nil || *p[0].DurationMS < 1000 {
		t.Fatalf("success pings %s", js(p))
	}

	// Failure keeps the exit status and takes the check down.
	r = cli(t, nil, "", "run", "--check", c.ID, "--rid", "e2e-fail", "--", "sh", "-c", "echo boom >&2; exit 3")
	if r.code != 3 || !strings.Contains(r.stderr, "boom") {
		t.Fatalf("%+v", r)
	}
	wantStatus(t, c.ID, "down")
	p = pings(t, c.ID)
	if p[0].Kind != "fail" || *p[0].ExitCode != 3 || *p[0].RunID != "e2e-fail" {
		t.Fatalf("fail ping %s", js(p[0]))
	}
	if e := events(t, c.ID); len(e) == 0 || e[0].Kind != "down" || e[0].Reason != "failed" {
		t.Fatalf("events %s", js(e))
	}
	// The output went with the exit code and reads back.
	if !p[0].HasBody {
		t.Fatalf("fail ping has no body: %s", js(p[0]))
	}
	if r := ok(t, cli(t, nil, "", "checks", "output", c.ID)); !strings.Contains(r.stdout, "boom") {
		t.Fatalf("output %+v", r)
	}
	if r := ok(t, cli(t, nil, "", "checks", "output", c.ID, "--ping", fmt.Sprint(p[0].ID), "--json")); !strings.Contains(r.stdout, `"body": "boom`) {
		t.Fatalf("output --json %+v", r)
	}

	// Recovery.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--", "true"))
	wantStatus(t, c.ID, "up")
	if e := events(t, c.ID); e[0].Kind != "up" || e[0].Reason != "recovered" {
		t.Fatalf("events %s", js(e))
	}

	// Timeout: stopped with SIGTERM, reported as 143.
	r = cli(t, nil, "", "run", "--check", c.ID, "--timeout", "2s", "--", "sleep", "30")
	if r.code != 143 || !strings.Contains(r.stderr, "timed out") {
		t.Fatalf("%+v", r)
	}
	if p = pings(t, c.ID); *p[0].ExitCode != 143 {
		t.Fatalf("timeout ping %s", js(p[0]))
	}

	// A command that does not exist: 127, reported.
	if r = cli(t, nil, "", "run", "--check", c.ID, "--", "/no/such/command"); r.code != 127 {
		t.Fatalf("%+v", r)
	}
	if p = pings(t, c.ID); *p[0].ExitCode != 127 {
		t.Fatalf("127 ping %s", js(p[0]))
	}

	// Ping URL only, no API key, no start ping, no output.
	n := len(pings(t, c.ID))
	ok(t, cli(t, []string{"DOWNBEAT_API_KEY=", "DOWNBEAT_PING_URL=" + c.PingURL}, "", "run", "--no-start", "--no-output", "--", "echo", "secret"))
	p = pings(t, c.ID)
	if len(p) != n+1 || p[0].Kind != "success" || p[0].DurationMS != nil {
		t.Fatalf("ping-url run %s", js(p[0]))
	}
	wantStatus(t, c.ID, "up")

	// DOWNBEAT_CHECK and no "--".
	ok(t, cli(t, []string{"DOWNBEAT_CHECK=" + c.Name}, "", "run", "sh", "-c", "exit 0"))
	if p = pings(t, c.ID); len(p) != n+3 {
		t.Fatalf("env check run: %d pings, want %d", len(p), n+3)
	}

	// An unknown check: the job still runs with its exit status.
	r = cli(t, nil, "", "run", "--check", name("no such check"), "--", "sh", "-c", "echo ran; exit 5")
	if r.code != 5 || r.stdout != "ran\n" || !strings.Contains(r.stderr, "running without reporting") {
		t.Fatalf("%+v", r)
	}
}

func TestPingKinds(t *testing.T) {
	c := createJSON(t, "--name", name("pings"), "--every", "1h")
	steps := []struct {
		args   []string
		stdin  string
		status string
		kind   string
		exit   int
	}{
		{[]string{"start", "--rid", "r1"}, "", "running", "start", -1},
		{[]string{"log", "-m", "half way"}, "", "running", "log", -1},
		{[]string{"success", "--rid", "r1"}, "", "up", "success", -1},
		{[]string{"fail"}, "", "down", "fail", -1},
		{[]string{"0"}, "", "up", "success", 0},
		{[]string{"42", "-m", "-"}, "piped output\n", "down", "fail", 42},
		{[]string{"255"}, "", "down", "fail", 255},
		{[]string{"success"}, "", "up", "success", -1},
	}
	for _, s := range steps {
		ok(t, cli(t, nil, s.stdin, append([]string{"ping"}, append(s.args, "--check", c.Name)...)...))
		got := get(t, c.ID)
		p := pings(t, c.ID)[0]
		if got.Status != s.status || p.Kind != s.kind || (s.exit >= 0) != (p.ExitCode != nil) || (s.exit >= 0 && *p.ExitCode != s.exit) {
			t.Fatalf("after ping %v: status %s, ping %s", s.args, got.Status, js(p))
		}
	}
	if p := pings(t, c.ID); p[len(p)-3].DurationMS == nil {
		t.Fatalf("start/success with rid r1 has no run time: %s", js(p[len(p)-3]))
	}
	for _, bad := range []string{"256", "done", "-1"} {
		if r := cli(t, nil, "", "ping", bad, "--check", c.Name); r.code != 2 {
			t.Errorf("ping %s: %+v", bad, r)
		}
	}
	r := ok(t, cli(t, nil, "", "checks", "pings", c.Name, "--limit", "3"))
	if lines := strings.Count(r.stdout, "\n"); lines != 4 || !strings.Contains(r.stdout, "success") {
		t.Fatalf("pings table:\n%s", r.stdout)
	}
	r = ok(t, cli(t, nil, "", "checks", "events", c.Name))
	if !strings.Contains(r.stdout, "failed") || !strings.Contains(r.stdout, "recovered") {
		t.Fatalf("events table:\n%s", r.stdout)
	}
}

func TestMaxRuntime(t *testing.T) {
	c := createJSON(t, "--name", name("max runtime"), "--every", "1h")
	sec := int64(3)
	if _, err := client.UpdateCheck(context.Background(), c.ID, api.CheckPatch{MaxRuntimeSeconds: &sec}); err != nil {
		t.Fatal(err)
	}
	r := cli(t, nil, "", "run", "--check", c.ID, "--", "sleep", "8")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	e := events(t, c.ID)
	if len(e) < 2 || e[1].Reason != "runtime" || e[0].Reason != "recovered" {
		t.Fatalf("events %s", js(e))
	}
}

func TestMissed(t *testing.T) {
	if testing.Short() {
		t.Skip("waits over a minute")
	}
	c := createJSON(t, "--name", name("missed"), "--every", "1m", "--grace", "0")
	never := createJSON(t, "--name", name("never ran"), "--every", "1m", "--grace", "0")
	ok(t, cli(t, nil, "", "ping", "success", "--check", c.ID))
	deadline := time.Now().Add(90 * time.Second)
	for get(t, c.ID).Status != "down" || get(t, never.ID).Status != "down" {
		if time.Now().After(deadline) {
			t.Fatal("checks did not go down after a missed ping")
		}
		time.Sleep(3 * time.Second)
	}
	if e := events(t, c.ID); e[0].Reason != "missed" || e[0].Detail != "" {
		t.Fatalf("events %s", js(e))
	}
	// A job that never reported at all goes down too, and the event says so.
	if e := events(t, never.ID); len(e) != 1 || e[0].Reason != "missed" || e[0].Detail == "" {
		t.Fatalf("events %s", js(e))
	}
}

func TestAssertions(t *testing.T) {
	c := createJSON(t, "--name", name("assertions"), "--every", "1h", "--assert", "rows > 0", "--assert", "duration < 1h")
	if len(c.Assertions) != 2 || c.Assertions[1].Value != 3600 {
		t.Fatalf("created %s", js(c.Assertions))
	}
	if r := ok(t, cli(t, nil, "", "checks", "get", c.ID)); !strings.Contains(r.stdout, "rows > 0, duration < 1h") {
		t.Fatalf("get:\n%s", r.stdout)
	}
	// Holds: up, and the ping keeps the metric.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--metric", "rows:5", "--", "true"))
	wantStatus(t, c.ID, "up")
	if p := pings(t, c.ID); p[0].Metrics["rows"] != 5 {
		t.Fatalf("pings %s", js(p[:2]))
	}
	// Broken: the success counts as a failure.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--metric", "rows:0", "--", "true"))
	wantStatus(t, c.ID, "down")
	if e := events(t, c.ID); e[0].Reason != "assertion" || !strings.Contains(e[0].Detail, "rows > 0") {
		t.Fatalf("events %s", js(e))
	}
	if p := pings(t, c.ID); p[0].Kind != "fail" || p[0].BrokenAssertion != "rows > 0, got 0" || p[2].BrokenAssertion != "" {
		t.Fatalf("pings %s", js(p[:3]))
	}
	if r := ok(t, cli(t, nil, "", "checks", "pings", c.ID)); !strings.Contains(r.stdout, "rows > 0, got 0") {
		t.Fatalf("pings:\n%s", r.stdout)
	}
	// The job reports its own value through $DOWNBEAT_METRICS: recovered.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--", "sh", "-c", `echo rows:12 >> "$DOWNBEAT_METRICS"`))
	wantStatus(t, c.ID, "up")
	if e := events(t, c.ID); e[0].Reason != "recovered" {
		t.Fatalf("events %s", js(e))
	}
	if p := pings(t, c.ID); p[0].Metrics["rows"] != 12 {
		t.Fatalf("pings %s", js(p[:2]))
	}
	// Not reported at all: broken too.
	ok(t, cli(t, nil, "", "ping", "success", "--check", c.ID))
	wantStatus(t, c.ID, "down")
	if e := events(t, c.ID); e[0].Reason != "assertion" || !strings.Contains(e[0].Detail, "not reported") {
		t.Fatalf("events %s", js(e))
	}
	// Pings by hand: a metric but no start ping, so no run time for
	// "duration < 1h": still broken.
	ok(t, cli(t, nil, "", "ping", "0", "--check", c.ID, "--metric", "rows:1"))
	wantStatus(t, c.ID, "down")
	// With a start ping and the same run id, it holds.
	ok(t, cli(t, nil, "", "ping", "start", "--check", c.ID, "--rid", "a1"))
	ok(t, cli(t, nil, "", "ping", "0", "--check", c.ID, "--rid", "a1", "--metric", "rows:1"))
	wantStatus(t, c.ID, "up")
	if r := ok(t, cli(t, nil, "", "checks", "pings", c.ID, "--limit", "1")); !strings.Contains(r.stdout, "rows=1") {
		t.Fatalf("pings:\n%s", r.stdout)
	}
	// Downbeat refuses bad rules.
	if r := cli(t, nil, "", "checks", "update", c.ID, "--assert", "duration > 0, rows > 1, a > 1, b > 1, c > 1, d > 1, e > 1, f > 1, g > 1, h > 1, i > 1"); r.code == 0 {
		t.Fatal("11 assertions accepted")
	}
	// Cleared.
	ok(t, cli(t, nil, "", "checks", "update", c.ID, "--assert", ""))
	if a := get(t, c.ID).Assertions; len(a) != 0 {
		t.Fatalf("not cleared: %s", js(a))
	}
}

func TestHeartbeat(t *testing.T) {
	if r := cli(t, nil, "", "checks", "create", "--name", name("heartbeat bad"), "--every", "1h", "--heartbeat", "10s"); r.code == 0 {
		t.Fatal("heartbeat 10s accepted")
	}
	c := createJSON(t, "--name", name("heartbeat"), "--every", "1h", "--heartbeat", "30s")
	if c.HeartbeatSeconds != 30 {
		t.Fatalf("created %s", js(c))
	}
	if r := ok(t, cli(t, nil, "", "checks", "get", c.ID)); !strings.Contains(r.stdout, "Heartbeat") {
		t.Fatalf("get:\n%s", r.stdout)
	}
	if testing.Short() {
		t.Skip("the rest waits for heartbeats")
	}
	// 40 s with heartbeats every 15 s: never stalled.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--", "sleep", "40"))
	wantStatus(t, c.ID, "up")
	logs := 0
	for _, p := range pings(t, c.ID) {
		if p.Kind == "log" {
			logs++
		}
	}
	if logs < 2 {
		t.Fatalf("%d heartbeat pings", logs)
	}
	for _, e := range events(t, c.ID) {
		if e.Reason == "stalled" {
			t.Fatalf("stalled while sending heartbeats: %s", js(e))
		}
	}
	// A quiet run goes down as stalled.
	ok(t, cli(t, nil, "", "run", "--check", c.ID, "--heartbeat", "0", "--", "sleep", "45"))
	e := events(t, c.ID)
	if len(e) < 2 || e[1].Reason != "stalled" || e[0].Reason != "recovered" {
		t.Fatalf("events %s", js(e))
	}
	ok(t, cli(t, nil, "", "checks", "update", c.ID, "--heartbeat", "0"))
	if get(t, c.ID).HeartbeatSeconds != 0 {
		t.Fatal("heartbeat not turned off")
	}
}

func TestDelete(t *testing.T) {
	c := createJSON(t, "--name", name("delete"), "--every", "1h")
	if r := cli(t, nil, "", "checks", "delete", c.Name); r.code != 2 || get(t, c.ID) == nil {
		t.Fatalf("delete without --yes: %+v", r)
	}
	if r := ok(t, cli(t, nil, "", "checks", "delete", c.Name, "--yes")); !strings.Contains(r.stdout, "Deleted") {
		t.Fatal(r.stdout)
	}
	if _, err := client.GetCheck(context.Background(), c.ID); !api.IsNotFound(err) {
		t.Fatalf("still there: %v", err)
	}
	if r := cli(t, nil, "", "ping", "success", "--ping-url", c.PingURL); r.code != 1 || !strings.Contains(r.stderr, "404") {
		t.Fatalf("ping after delete: %+v", r)
	}
}

func TestMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	connect := func(args ...string) *mcp.ClientSession {
		cmd := exec.Command(bin, append([]string{"mcp"}, args...)...)
		cmd.Env = os.Environ()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).
			Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	tools := func(cs *mcp.ClientSession) []string {
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, tl := range res.Tools {
			n = append(n, tl.Name)
		}
		slices.Sort(n)
		return n
	}
	call := func(cs *mcp.ClientSession, tool string, args map[string]any, wantErr bool, out any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		var text string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		t.Logf("mcp %s -> error=%v", tool, res.IsError)
		if res.IsError != wantErr {
			t.Fatalf("%s: IsError=%v: %s", tool, res.IsError, text)
		}
		if out != nil {
			b, _ := json.Marshal(res.StructuredContent)
			if err := json.Unmarshal(b, out); err != nil {
				t.Fatal(err)
			}
		}
		return text
	}

	ro := connect("--read-only", "--only", "checks")
	if got := tools(ro); !slices.Contains(got, "list_checks") || slices.Contains(got, "create_check") || slices.Contains(got, "report_run") || slices.Contains(got, "list_channels") {
		t.Fatalf("read-only tools %v", got)
	}
	cs := connect()
	if got := tools(cs); len(got) <= 12 || !slices.Contains(got, "create_maintenance_window") {
		t.Fatalf("tools %v", got)
	}

	var me struct{ Me api.Me }
	call(cs, "whoami", nil, false, &me)
	if me.Me.Role == "" {
		t.Fatal("whoami without role")
	}

	var cr struct{ Check api.Check }
	n := name("mcp agent run")
	call(cs, "create_check", map[string]any{"name": n, "interval_seconds": 86400, "grace_seconds": 600, "max_runtime_seconds": 3600}, false, &cr)
	id := cr.Check.ID
	if got := get(t, id); got.IntervalSeconds != 86400 || got.GraceSeconds != 600 || got.MaxRuntimeSeconds != 3600 {
		t.Fatalf("mcp created %+v", got)
	}
	if empty := []int64{}; len(cr.Check.ChannelIDs) > 0 {
		if _, err := client.UpdateCheck(ctx, id, api.CheckPatch{ChannelIDs: &empty}); err != nil {
			t.Fatal(err)
		}
	}
	call(cs, "create_check", map[string]any{"name": name("mcp bad")}, true, nil)
	call(cs, "create_check", map[string]any{"name": name("mcp bad tz"), "cron": "0 3 * * *", "time_zone": "Mars/Base"}, true, nil)

	// Tools made from the API description: a window that is over before it
	// would begin.
	var window struct {
		ID, Name string
		CheckIDs []string `json:"check_ids"`
	}
	begins := time.Now().Add(24 * time.Hour).UTC()
	call(cs, "create_maintenance_window", map[string]any{"name": n, "starts_at": begins, "ends_at": begins.Add(time.Hour), "check_ids": []string{id}}, false, &window)
	wid := window.ID
	deleteWindow := map[string]any{"id": wid, "confirm_name": n + " 2"}
	call(cs, "delete_maintenance_window", deleteWindow, true, nil)
	call(cs, "update_maintenance_window", map[string]any{"id": wid, "name": n + " 2"}, false, &window)
	if window.Name != n+" 2" || !slices.Equal(window.CheckIDs, []string{id}) {
		t.Errorf("window %+v", window)
	}
	call(cs, "delete_maintenance_window", deleteWindow, false, nil)
	call(cs, "get_maintenance_window", map[string]any{"id": wid}, true, nil)
	call(cs, "create_maintenance_window", map[string]any{"name": n, "starts_at": begins, "ends_at": begins, "check_ids": []string{id}}, true, nil)

	var rep struct {
		RunID string `json:"run_id"`
		Sent  string
	}
	call(cs, "report_run", map[string]any{"check": n, "event": "start"}, false, &rep)
	if rep.RunID == "" || get(t, id).Status != "running" {
		t.Fatalf("start: %+v", rep)
	}
	rid := rep.RunID
	call(cs, "report_run", map[string]any{"check": n, "event": "log", "run_id": rid, "message": "step 2 of 3"}, false, nil)
	call(cs, "report_run", map[string]any{"check": id, "event": "success", "run_id": rid, "message": "done"}, false, nil)
	p := pings(t, id)
	if len(p) != 3 || p[0].Kind != "success" || p[0].DurationMS == nil || *p[0].RunID != rid || p[1].Kind != "log" {
		t.Fatalf("mcp pings %s", js(p))
	}
	call(cs, "report_run", map[string]any{"check": n, "event": "exit_code", "exit_code": 9}, false, nil)
	wantStatus(t, id, "down")
	call(cs, "report_run", map[string]any{"check": n, "event": "exit_code", "exit_code": 0}, false, nil)
	call(cs, "report_run", map[string]any{"check": n, "event": "fail", "message": "agent gave up"}, false, nil)
	wantStatus(t, id, "down")
	call(cs, "report_run", map[string]any{"check": n, "event": "exit_code", "exit_code": 300}, true, nil)
	call(cs, "report_run", map[string]any{"check": n, "event": "finished"}, true, nil)

	// Heartbeat and assertions through MCP.
	call(cs, "update_check", map[string]any{"check": id, "heartbeat_seconds": 120,
		"assertions": []map[string]any{{"metric": "files", "op": ">=", "value": 3}}}, false, nil)
	if got := get(t, id); got.HeartbeatSeconds != 120 || len(got.Assertions) != 1 || got.Assertions[0].Op != ">=" {
		t.Fatalf("mcp update %s", js(got))
	}
	var hb struct {
		RunID     string `json:"run_id"`
		Heartbeat int64  `json:"heartbeat_seconds"`
	}
	call(cs, "report_run", map[string]any{"check": n, "event": "start"}, false, &hb)
	if hb.Heartbeat != 120 {
		t.Fatalf("start %+v", hb)
	}
	// The check is down from the fail above: a run that holds recovers it,
	// one that breaks the rule takes it down again.
	call(cs, "report_run", map[string]any{"check": n, "event": "success", "run_id": hb.RunID, "metrics": map[string]any{"files": 3}}, false, nil)
	wantStatus(t, id, "up")
	call(cs, "report_run", map[string]any{"check": n, "event": "start", "run_id": "m2"}, false, nil)
	call(cs, "report_run", map[string]any{"check": n, "event": "success", "run_id": "m2", "metrics": map[string]any{"files": 2}}, false, nil)
	wantStatus(t, id, "down")
	if e := events(t, id); e[0].Reason != "assertion" || !strings.Contains(e[0].Detail, "files >= 3, got 2") {
		t.Fatalf("events %s", js(e))
	}
	call(cs, "report_run", map[string]any{"check": n, "event": "success", "metrics": map[string]any{"Files!": 3}}, true, nil)
	call(cs, "update_check", map[string]any{"check": id, "heartbeat_seconds": 5}, true, nil)
	call(cs, "update_check", map[string]any{"check": id, "assertions": []any{}}, false, nil)
	call(cs, "report_run", map[string]any{"check": n, "event": "fail", "message": "agent gave up"}, false, nil)
	wantStatus(t, id, "down")

	var list struct {
		Checks  []map[string]any
		Matched int
	}
	call(ro, "list_checks", map[string]any{"search": "MCP AGENT RUN", "status": "down"}, false, &list)
	if list.Matched != 1 || list.Checks[0]["id"] != id {
		t.Fatalf("list_checks %+v", list)
	}
	var one struct{ Check api.Check }
	call(ro, "get_check", map[string]any{"check": n}, false, &one)
	if one.Check.ID != id || one.Check.PingURL == "" {
		t.Fatalf("get_check %+v", one)
	}
	var lp struct{ Pings []api.Ping }
	call(ro, "list_pings", map[string]any{"check": n, "limit": 2}, false, &lp)
	if len(lp.Pings) != 2 {
		t.Fatalf("list_pings %+v", lp)
	}
	var outp struct{ Ping api.PingDetail }
	call(ro, "get_output", map[string]any{"check": n}, false, &outp)
	if outp.Ping.Body != "agent gave up" {
		t.Fatalf("get_output %+v", outp)
	}
	var le struct{ Events []api.Event }
	call(ro, "list_events", map[string]any{"check": n}, false, &le)
	if len(le.Events) < 3 {
		t.Fatalf("list_events %+v", le)
	}

	var up struct{ Check api.Check }
	call(cs, "update_check", map[string]any{"check": n, "cron": "15 4 * * *", "time_zone": "America/New_York", "grace_seconds": 60, "max_runtime_seconds": 0}, false, &up)
	if got := get(t, id); got.Cron != "15 4 * * *" || got.TimeZone != "America/New_York" || got.GraceSeconds != 60 || got.MaxRuntimeSeconds != 0 {
		t.Fatalf("mcp updated %+v", got)
	}
	call(cs, "update_check", map[string]any{"check": n}, true, nil)
	call(cs, "pause_check", map[string]any{"check": n}, false, nil)
	wantStatus(t, id, "paused")
	call(cs, "resume_check", map[string]any{"check": n}, false, nil)
	if get(t, id).Status == "paused" {
		t.Fatal("not resumed")
	}
	call(cs, "delete_check", map[string]any{"check": n, "confirm_name": "wrong"}, true, nil)
	call(cs, "delete_check", map[string]any{"check": n, "confirm_name": n}, false, nil)
	if _, err := client.GetCheck(ctx, id); !api.IsNotFound(err) {
		t.Fatalf("mcp delete: %v", err)
	}
	call(ro, "get_check", map[string]any{"check": n}, true, nil)
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
