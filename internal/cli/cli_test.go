package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"runtime"
	"strings"
	"testing"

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
	if r := runCLI(t, f, nil, "", "checks", "resume", "db backup"); r.code != 0 || f.Check(c.ID).Status != "up" {
		t.Fatalf("resume: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "get", "db backup"); r.code != 0 || !strings.Contains(r.stdout, c.PingURL) {
		t.Fatalf("get: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "checks", "events", "db backup"); r.code != 0 || !strings.Contains(r.stdout, "failed") {
		t.Fatalf("events: %+v", r)
	}
	if r := runCLI(t, f, nil, "", "ping", "7", "--check", "db backup", "--rid", "x"); r.code != 0 {
		t.Fatalf("ping: %+v", r)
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
