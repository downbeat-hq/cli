package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/fake"
)

type result struct {
	code           int
	stdout, stderr string
}

func runCLI(t *testing.T, f *fake.Server, vars map[string]string, stdin string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{
		Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errb,
		Getenv: func(k string) string {
			if v, ok := vars[k]; ok {
				return v
			}
			switch k {
			case "DOWNBEAT_URL":
				return f.URL
			case "DOWNBEAT_API_KEY":
				return fake.Key
			}
			return ""
		},
	}
	code := Main(context.Background(), args, env)
	return result{code, out.String(), errb.String()}
}

func needSh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell and signals")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
}

func TestRunReportsStartAndExitCode(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("nightly backup")

	r := runCLI(t, f, nil, "", "run", "--check", "nightly backup", "--", "sh", "-c", "echo hello; echo oops >&2; exit 3")
	if r.code != 3 {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	if r.stdout != "hello\n" || !strings.Contains(r.stderr, "oops") {
		t.Fatalf("output not passed through: %q %q", r.stdout, r.stderr)
	}
	p := f.Pings()
	if len(p) != 2 || p[0].Kind != "start" || p[1].Kind != "3" || p[0].RunID == "" || p[0].RunID != p[1].RunID {
		t.Fatalf("pings = %+v", p)
	}
	if !strings.Contains(p[1].Body, "hello") || !strings.Contains(p[1].Body, "oops") {
		t.Fatalf("finish body %q", p[1].Body)
	}
	if f.Check(c.ID).Status != "down" {
		t.Fatal("check not down after exit 3")
	}

	// Success through the ping URL alone, no key, no start, no output.
	r = runCLI(t, f, map[string]string{"DOWNBEAT_API_KEY": "", "DOWNBEAT_PING_URL": c.PingURL}, "",
		"run", "--no-start", "--no-output", "--rid", "r9", "--", "sh", "-c", "echo secret")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	p = f.Pings()
	if len(p) != 3 || p[2].Kind != "0" || p[2].Body != "" || p[2].RunID != "r9" {
		t.Fatalf("pings = %+v", p[2:])
	}
}

func TestRunWithoutDashDash(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	r := runCLI(t, f, map[string]string{"DOWNBEAT_CHECK": c.ID}, "", "run", "sh", "-c", "exit 0")
	if r.code != 0 || len(f.Pings()) != 2 {
		t.Fatalf("exit %d, pings %+v, %s", r.code, f.Pings(), r.stderr)
	}
}

func TestRunStillRunsWhenDownbeatFails(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	// Unknown check: the job runs anyway, with a warning.
	r := runCLI(t, f, nil, "", "run", "--check", "nope", "--", "sh", "-c", "echo ran; exit 4")
	if r.code != 4 || r.stdout != "ran\n" || !strings.Contains(r.stderr, "running without reporting") {
		t.Fatalf("%+v", r)
	}
	// Ping URL that 404s: the job runs, the exit status is the job's.
	r = runCLI(t, f, nil, "", "run", "--ping-url", f.URL+"/ping/gone", "--", "sh", "-c", "exit 0")
	if r.code != 0 || !strings.Contains(r.stderr, "could not report") {
		t.Fatalf("%+v", r)
	}
	// A command that does not exist is reported as 127.
	c := f.AddCheck("job")
	r = runCLI(t, f, nil, "", "run", "--check", "job", "--", "/no/such/command")
	if r.code != 127 {
		t.Fatalf("%+v", r)
	}
	if p := f.Pings(); len(p) != 2 || p[1].Kind != "127" || p[1].CheckID != c.ID {
		t.Fatalf("pings %+v", p)
	}
}

func TestRunTimeout(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	f.AddCheck("slow")
	r := runCLI(t, f, nil, "", "run", "--check", "slow", "--timeout", "200ms", "--", "sh", "-c", "sleep 5")
	if r.code != 128+15 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	p := f.Pings()
	if len(p) != 2 || p[1].Kind != "143" || !strings.Contains(p[1].Body, "timed out") {
		t.Fatalf("pings %+v", p)
	}
}

func TestPingCommand(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	if r := runCLI(t, f, nil, "", "ping", "start", "--check", "job", "--rid", "a"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "log lines\n", "ping", "log", "--ping-url", c.PingURL, "-m", "-"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "ping", "done", "--check", "job"); r.code != 2 {
		t.Fatalf("bad kind: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "ping", "success"); r.code != 2 || !strings.Contains(r.stderr, "which check") {
		t.Fatalf("no check: %+v", r)
	}
	p := f.Pings()
	if len(p) != 2 || p[0].RunID != "a" || p[1].Kind != "log" || p[1].Body != "log lines\n" {
		t.Fatalf("pings %+v", p)
	}
}

func TestChecksCommands(t *testing.T) {
	f := fake.New()
	defer f.Close()

	r := runCLI(t, f, nil, "", "checks", "create", "--name", "db backup", "--cron", "0 3 * * *", "--tz", "Asia/Tbilisi",
		"--grace", "10m", "--max-runtime", "1h", "--email", "a@example.com,b@example.com", "--json")
	if r.code != 0 {
		t.Fatalf("create: %+v", r)
	}
	var c api.Check
	if err := json.Unmarshal([]byte(r.stdout), &c); err != nil {
		t.Fatal(err)
	}
	if c.GraceSeconds != 600 || c.MaxRuntimeSeconds != 3600 || c.TimeZone != "Asia/Tbilisi" || len(c.AlertEmails) != 2 {
		t.Fatalf("created %+v", c)
	}

	r = runCLI(t, f, nil, "", "checks", "list")
	if r.code != 0 || !strings.Contains(r.stdout, "db backup") || !strings.Contains(r.stdout, "Asia/Tbilisi") {
		t.Fatalf("list: %+v", r)
	}

	// Flags may follow the check.
	r = runCLI(t, f, nil, "", "checks", "update", "db backup", "--every", "1d", "--email", "")
	if r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	got := f.Check(c.ID)
	if got.Cron != "" || got.IntervalSeconds != 86400 || len(got.AlertEmails) != 0 || got.GraceSeconds != 600 {
		t.Fatalf("updated %+v", got)
	}
	if r := runCLI(t, f, nil, "", "checks", "update", "db backup"); r.code != 2 {
		t.Fatalf("empty update: %+v", r)
	}

	if r := runCLI(t, f, nil, "", "checks", "pause", c.ID); r.code != 0 || f.Check(c.ID).Status != "paused" {
		t.Fatalf("pause: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "resume", "db backup"); r.code != 0 || r.stdout != "db backup: new\n" {
		t.Fatalf("resume: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "get", "db backup"); r.code != 0 || !strings.Contains(r.stdout, c.PingURL) {
		t.Fatalf("get: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "ping", "7", "--check", "db backup", "--rid", "x"); r.code != 0 {
		t.Fatalf("ping: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "events", "db backup"); r.code != 0 || !strings.Contains(r.stdout, "failed") {
		t.Fatalf("events: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "pings", "db backup"); r.code != 0 || !strings.Contains(r.stdout, "fail") || !strings.Contains(r.stdout, "7") {
		t.Fatalf("pings: %+v", r)
	}

	// Delete needs --yes when nobody can be asked.
	if r := runCLI(t, f, nil, "", "checks", "delete", "db backup"); r.code != 2 || f.Check(c.ID) == nil {
		t.Fatalf("delete without --yes: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "delete", "db backup", "--yes"); r.code != 0 || f.Check(c.ID) != nil {
		t.Fatalf("delete: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "get", "db backup"); r.code != 1 || !strings.Contains(r.stderr, "no check named") {
		t.Fatalf("get deleted: %+v", r)
	}
}

func TestWhoamiAndErrors(t *testing.T) {
	f := fake.New()
	defer f.Close()
	if r := runCLI(t, f, nil, "", "whoami"); r.code != 0 || !strings.Contains(r.stdout, `service account "ci"`) {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, map[string]string{"DOWNBEAT_API_KEY": ""}, "", "checks", "list"); r.code != 1 || !strings.Contains(r.stderr, "DOWNBEAT_API_KEY") {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "nope"); r.code != 2 {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "version"); r.code != 0 || !strings.HasPrefix(r.stdout, "downbeat ") {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "run", "--help"); r.code != 0 || !strings.Contains(r.stderr, "Usage: downbeat run") {
		t.Fatalf("%+v", r)
	}
}

func TestParseSeconds(t *testing.T) {
	for in, want := range map[string]int64{"90": 90, "90s": 90, "10m": 600, "1h30m": 5400, "1d": 86400, "2d12h": 216000} {
		if got, err := ParseSeconds(in); err != nil || got != want {
			t.Errorf("ParseSeconds(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "-5", "abc", "1x"} {
		if _, err := ParseSeconds(in); err == nil {
			t.Errorf("ParseSeconds(%q) gave no error", in)
		}
	}
	if FormatSeconds(5400) != "1h30m" || FormatSeconds(86400) != "1d" {
		t.Error("FormatSeconds")
	}
}

func TestRunDoesNotWaitForLeftovers(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	f.AddCheck("job")
	// The job exits 0 but leaves a sleeper holding its stdout.
	r := runCLI(t, f, nil, "", "run", "--check", "job", "--", "sh", "-c", "sleep 3 & echo done")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if p := f.Pings(); len(p) != 2 || p[1].Kind != "0" {
		t.Fatalf("pings %+v", p)
	}
}

func TestChecksOutput(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	f.AddCheck("job")
	runCLI(t, f, nil, "", "run", "--check", "job", "--", "sh", "-c", "echo first run")
	runCLI(t, f, nil, "", "run", "--check", "job", "--", "sh", "-c", "echo second run; exit 1")
	r := runCLI(t, f, nil, "", "checks", "output", "job")
	if r.code != 0 || r.stdout != "second run\n" || !strings.Contains(r.stderr, "exit code 1") {
		t.Fatalf("%+v", r)
	}
	// The first run's finish is ping 2.
	if r := runCLI(t, f, nil, "", "checks", "output", "job", "--ping", "2"); r.code != 0 || r.stdout != "first run\n" {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "output", "job", "--ping", "99"); r.code != 1 || !strings.Contains(r.stderr, "ping not found") {
		t.Fatalf("%+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "pings", "job"); !strings.Contains(r.stdout, "OUTPUT") || !strings.Contains(r.stdout, "yes") {
		t.Fatalf("%+v", r)
	}
	f.AddCheck("quiet")
	if r := runCLI(t, f, nil, "", "checks", "output", "quiet"); r.code != 1 || !strings.Contains(r.stderr, "none of the last 100") {
		t.Fatalf("%+v", r)
	}
}

// A ping's event is before whatever the command does until the first try: here
// it looks up the check, or has the metrics refused.
func TestPingsThatWaited(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	f.Took = 50 * time.Millisecond
	f.RefuseMetrics = true
	runCLI(t, f, nil, "", "ping", "success", "--check", c.Name)
	runCLI(t, f, nil, "", "ping", "start", "--check", c.Name)
	runCLI(t, f, nil, "", "run", "--ping-url", c.PingURL, "--metric", "rows:1", "--", "true")
	var got []string
	for _, p := range f.Pings() {
		waited := "0"
		if ago, _ := strconv.ParseFloat(p.Ago, 64); ago >= .05 {
			waited = "waited"
		}
		got = append(got, p.Kind+" "+waited)
	}
	if want := "success waited, start 0, start 0, 0 waited"; strings.Join(got, ", ") != want {
		t.Fatalf("got %s, want %s", strings.Join(got, ", "), want)
	}
}

func TestRunHeartbeatAndMetrics(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("long job")
	r := runCLI(t, f, nil, "", "run", "--check", c.Name, "--heartbeat", "1s",
		"--metric", "rows:1200", "--metric", "lag_s:-0.5", "--", "sh", "-c", "sleep 2.4")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	p := f.Pings()
	if len(p) < 4 || p[0].Kind != "start" || p[len(p)-1].Kind != "0" {
		t.Fatalf("pings = %+v", p)
	}
	logs := 0
	for _, x := range p[1 : len(p)-1] {
		if x.Kind != "log" || x.RunID != p[0].RunID || !strings.Contains(x.Body, "still running") {
			t.Fatalf("heartbeat ping = %+v", x)
		}
		logs++
	}
	if logs < 2 {
		t.Fatalf("%d heartbeats in 2.4 s at 1 s", logs)
	}
	if m := p[len(p)-1].Metrics; len(m) != 2 || m[0] != "rows:1200" || m[1] != "lag_s:-0.5" {
		t.Fatalf("finish metrics %v", m)
	}
	if len(p[0].Metrics) != 0 {
		t.Fatal("metrics sent with start")
	}

	// A bad metric is a usage error and nothing runs.
	n := len(f.Pings())
	r = runCLI(t, f, nil, "", "run", "--check", c.Name, "--metric", "Rows:1", "--", "sh", "-c", "echo ran")
	if r.code != 2 || r.stdout != "" || len(f.Pings()) != n {
		t.Fatalf("%+v", r)
	}

	// ping KIND --metric.
	r = runCLI(t, f, nil, "", "ping", "success", "--check", c.Name, "--metric", "size_mb:3.5")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if p = f.Pings(); p[len(p)-1].Metrics[0] != "size_mb:3.5" {
		t.Fatalf("ping metrics %+v", p[len(p)-1])
	}
	if r = runCLI(t, f, nil, "", "ping", "success", "--check", c.Name, "--metric", "x"); r.code != 2 {
		t.Fatalf("bad metric accepted: %+v", r)
	}
}

func TestChecksHeartbeat(t *testing.T) {
	f := fake.New()
	defer f.Close()
	r := runCLI(t, f, nil, "", "checks", "create", "--name", "agent run", "--every", "1h", "--heartbeat", "5m", "--json")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	var c api.Check
	if err := json.Unmarshal([]byte(r.stdout), &c); err != nil || c.HeartbeatSeconds != 300 {
		t.Fatalf("created %+v (%v)", c, err)
	}
	r = runCLI(t, f, nil, "", "checks", "get", c.ID)
	if !strings.Contains(r.stdout, "Heartbeat") || !strings.Contains(r.stdout, "5m") {
		t.Fatalf("get:\n%s", r.stdout)
	}
	if r = runCLI(t, f, nil, "", "checks", "update", c.ID, "--heartbeat", "0"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if f.Check(c.ID).HeartbeatSeconds != 0 {
		t.Fatal("heartbeat not turned off")
	}
	r = runCLI(t, f, nil, "", "checks", "get", c.ID)
	if strings.Contains(r.stdout, "Heartbeat") {
		t.Fatalf("get shows an off heartbeat:\n%s", r.stdout)
	}
}

func TestRunHeartbeatFromCheck(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("agent")
	// The fake takes any heartbeat; Downbeat's floor is 30 s.
	if r := runCLI(t, f, nil, "", "checks", "update", c.ID, "--heartbeat", "2s"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	count := func() int {
		n := 0
		for _, p := range f.Pings() {
			if p.Kind == "log" {
				n++
			}
		}
		return n
	}
	// No --heartbeat: half the check's, so every second.
	if r := runCLI(t, f, nil, "", "run", "--check", c.ID, "--", "sh", "-c", "sleep 2.4"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if n := count(); n < 2 {
		t.Fatalf("%d heartbeats", n)
	}
	// --heartbeat 0 turns them off.
	before := count()
	if r := runCLI(t, f, nil, "", "run", "--check", c.ID, "--heartbeat", "0", "--", "sh", "-c", "sleep 1.2"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if count() != before {
		t.Fatal("heartbeat sent with --heartbeat 0")
	}
}

func TestRunMetricsFromJob(t *testing.T) {
	needSh(t)
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("import")
	r := runCLI(t, f, nil, "", "run", "--check", c.Name, "--metric", "rows:1", "--metric", "batch:7", "--",
		"sh", "-c", `echo rows:5 >> "$DOWNBEAT_METRICS"; echo "skipped = 2" >> "$DOWNBEAT_METRICS"; echo "Bad:1" >> "$DOWNBEAT_METRICS"`)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	p := f.Pings()
	if m := p[len(p)-1].Metrics; strings.Join(m, " ") != "rows:5 batch:7 skipped:2" {
		t.Fatalf("metrics %v", m)
	}
	if !strings.Contains(r.stderr, `skipping metric "Bad:1"`) {
		t.Fatalf("no warning for the bad line: %q", r.stderr)
	}

	// Downbeat refuses the metrics: the run is still reported, without them.
	f.RefuseMetrics = true
	r = runCLI(t, f, nil, "", "run", "--check", c.Name, "--metric", "rows:1", "--", "sh", "-c", "exit 3")
	p = f.Pings()
	if r.code != 3 || p[len(p)-1].Kind != "3" || len(p[len(p)-1].Metrics) != 0 || !strings.Contains(r.stderr, "without them") {
		t.Fatalf("%+v %+v", r, p[len(p)-1])
	}

	// Not reporting: writing to $DOWNBEAT_METRICS still works.
	r = runCLI(t, f, nil, "", "run", "--check", "no such check", "--", "sh", "-c", `echo rows:1 > "$DOWNBEAT_METRICS"`)
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestChecksAssertions(t *testing.T) {
	f := fake.New()
	defer f.Close()
	r := runCLI(t, f, nil, "", "checks", "create", "--name", "import", "--cron", "@daily",
		"--assert", "rows > 0", "--assert", "duration < 30m, errors == 0", "--json")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	var c api.Check
	if err := json.Unmarshal([]byte(r.stdout), &c); err != nil || len(c.Assertions) != 3 || c.Assertions[1].Value != 1800 {
		t.Fatalf("created %+v (%v)", c.Assertions, err)
	}
	r = runCLI(t, f, nil, "", "checks", "get", "import")
	if !strings.Contains(r.stdout, "rows > 0, duration < 30m, errors == 0") {
		t.Fatalf("get:\n%s", r.stdout)
	}
	if r = runCLI(t, f, nil, "", "checks", "update", "import", "--assert", "rows >= 10"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	if a := f.Check(c.ID).Assertions; len(a) != 1 || a[0].Op != ">=" {
		t.Fatalf("updated %+v", a)
	}
	if r = runCLI(t, f, nil, "", "checks", "update", "import", "--assert", ""); r.code != 0 || len(f.Check(c.ID).Assertions) != 0 {
		t.Fatalf("not cleared: %+v %+v", r, f.Check(c.ID).Assertions)
	}
	if r = runCLI(t, f, nil, "", "checks", "update", "import", "--assert", "rows ~ 1"); r.code != 2 {
		t.Fatalf("bad rule accepted: %+v", r)
	}
}

// lines runs a command that must succeed and returns its output line by
// line, each split at two or more spaces, as the tables are.
func lines(t *testing.T, f *fake.Server, args ...string) [][]string {
	t.Helper()
	r := runCLI(t, f, nil, "", args...)
	if r.code != 0 {
		t.Fatalf("%v: %+v", args, r)
	}
	var out [][]string
	for l := range strings.Lines(r.stdout) {
		out = append(out, regexp.MustCompile(` {2,}`).Split(strings.TrimSpace(l), -1))
	}
	return out
}

func TestNewCheckIsWatched(t *testing.T) {
	f := fake.New()
	defer f.Close()
	r := runCLI(t, f, nil, "", "checks", "create", "--name", "job", "--every", "1h")
	if r.code != 0 || !strings.Contains(r.stdout, "Next deadline") || !regexp.MustCompile(`Last ping +never`).MatchString(r.stdout) ||
		strings.Contains(r.stdout, "Run started") {
		t.Fatalf("%+v", r)
	}
	// A message is not a run.
	runCLI(t, f, nil, "", "ping", "log", "--check", "job", "-m", "hello")
	r = runCLI(t, f, nil, "", "checks", "get", "job", "--json")
	for _, want := range []string{`"last_ping_at": null`, `"run_started_at": null`, `"next_deadline": "`} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("no %s in %s", want, r.stdout)
		}
	}
}

func TestDownWhileRunning(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	runCLI(t, f, nil, "", "ping", "fail", "--check", "job")
	runCLI(t, f, nil, "", "ping", "start", "--check", "job")
	r := runCLI(t, f, nil, "", "checks", "get", "job")
	if f.Check(c.ID).Status != "down" || !regexp.MustCompile(`(?m)^Run started +.* ago$`).MatchString(r.stdout) {
		t.Fatalf("%+v", r)
	}
}

func TestPauseAndResume(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	step := func(want string, args ...string) {
		t.Helper()
		if r := runCLI(t, f, nil, "", args...); r.code != 0 || f.Check(c.ID).Status != want {
			t.Fatalf("%v: %s, want %s: %+v", args, f.Check(c.ID).Status, want, r)
		}
	}
	step("up", "ping", "success", "--check", "job")
	step("paused", "checks", "pause", "job")
	step("up", "checks", "resume", "job")
	step("down", "ping", "fail", "--check", "job")
	step("paused", "checks", "pause", "job")
	step("new", "checks", "resume", "job")
	step("up", "ping", "success", "--check", "job")

	// Newest first: the pause ended the outage, the success made no event.
	got := lines(t, f, "checks", "events", "job")
	if len(got) != 3 || got[1][2] != "recovered: the check was paused (muted)" || got[2][2] != "failed" {
		t.Fatalf("events %q", got)
	}
	if r := runCLI(t, f, nil, "", "checks", "events", "job", "--json"); !strings.Contains(r.stdout, `"muted": true`) {
		t.Fatalf("%+v", r)
	}

	// Refused while the CronJob is suspended, with Downbeat's own words.
	f.Suspend(c.ID)
	if r := runCLI(t, f, nil, "", "checks", "resume", "job"); r.code != 1 || r.stdout != "" ||
		!strings.Contains(r.stderr, "its CronJob is suspended") || !strings.Contains(r.stderr, "422") {
		t.Fatalf("%+v", r)
	}
}

func TestBrokenAssertion(t *testing.T) {
	f := fake.New()
	defer f.Close()
	if r := runCLI(t, f, nil, "", "checks", "create", "--name", "import", "--every", "1h", "--assert", "rows > 1000"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	runCLI(t, f, nil, "", "ping", "0", "--check", "import", "--metric", "rows:2000")
	// No rule broken: the table is as it always was.
	if got := lines(t, f, "checks", "pings", "import"); len(got[0]) != 8 || got[0][7] != "METRICS" || len(got[1]) != 8 {
		t.Fatalf("pings %q", got)
	}
	runCLI(t, f, nil, "", "ping", "0", "--check", "import", "--metric", "rows:412", "-m", "done")
	got := lines(t, f, "checks", "pings", "import")
	if len(got) != 3 || got[0][8] != "BROKEN ASSERTION" || got[1][2] != "fail" || got[1][3] != "0" ||
		got[1][7] != "rows=412" || got[1][8] != "rows > 1000, got 412" || got[2][8] != "-" {
		t.Fatalf("pings %q", got)
	}
	r := runCLI(t, f, nil, "", "checks", "pings", "import", "--json")
	var out struct{ Pings []map[string]any }
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.Pings[0]["broken_assertion"] != "rows > 1000, got 412" {
		t.Fatalf("%v %s", err, r.stdout)
	}
	if _, ok := out.Pings[1]["broken_assertion"]; ok {
		t.Fatalf("broken_assertion on a ping that broke none: %s", r.stdout)
	}
	if r := runCLI(t, f, nil, "", "checks", "output", "import"); r.stdout != "done\n" ||
		!strings.Contains(r.stderr, "exit code 0, broke rows > 1000, got 412, ping 2") {
		t.Fatalf("%+v", r)
	}
	if got := lines(t, f, "checks", "events", "import"); got[1][2] != "assertion: rows > 1000, got 412" {
		t.Fatalf("events %q", got)
	}
}

func TestUnconfirmedEmails(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	c.AlertEmails = []string{"a@example.com", "b@example.com"}
	if r := runCLI(t, f, nil, "", "checks", "get", "job"); r.code != 0 || strings.Contains(r.stdout, "Unconfirmed") {
		t.Fatalf("all confirmed: %+v", r)
	}
	c.UnconfirmedEmails = []string{"b@example.com"}
	r := runCLI(t, f, nil, "", "checks", "get", "job")
	if r.code != 0 || !regexp.MustCompile(`(?m)^Alert emails +a@example.com, b@example.com\nUnconfirmed +b@example.com \(no alerts until confirmed\)$`).MatchString(r.stdout) {
		t.Fatalf("%+v", r)
	}
}

func TestEventAlerts(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	f.AddEvent(c.ID, api.Event{Kind: "down", Reason: "missed", Muted: true})
	// No alerts: the table is as it always was.
	if got := lines(t, f, "checks", "events", "job"); len(got[0]) != 3 || len(got[1]) != 3 {
		t.Fatalf("events %q", got)
	}
	f.AddEvent(c.ID, api.Event{Kind: "down", Reason: "failed", Alerts: []api.Delivery{
		{Email: "a@example.com", Status: "sent"}, {ChannelID: 3, Status: "failed", Error: "the server answered HTTP 500"}}})
	got := lines(t, f, "checks", "events", "job")
	if len(got) != 3 || got[0][3] != "ALERTS" || got[1][3] != "a@example.com sent, channel 3 failed: the server answered HTTP 500" || got[2][3] != "-" {
		t.Fatalf("events %q", got)
	}
}

// Downbeat can add statuses, kinds and reasons: they are shown as they are.
func TestUnknownValues(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	f.SetStatus(c.ID, "sleeping")
	f.AddPing(fake.Ping{CheckID: c.ID, Kind: "retry"})
	f.AddEvent(c.ID, api.Event{Kind: "sideways", Reason: "moonphase"})
	for args, want := range map[string]string{
		"checks list": "sleeping", "checks get job": "sleeping", "checks pings job": "retry",
		"checks events job": "sideways", "checks events job --json": "moonphase",
	} {
		if r := runCLI(t, f, nil, "", strings.Fields(args)...); r.code != 0 || !strings.Contains(r.stdout, want) {
			t.Errorf("%s: %+v", args, r)
		}
	}
}
