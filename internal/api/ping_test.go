package api_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/fake"
)

func TestPingURL(t *testing.T) {
	for _, tc := range []struct {
		base string
		kind api.Kind
		rid  string
		want string
	}{
		{"https://ping.downbeat.sh/ping/K", "", "", "https://ping.downbeat.sh/ping/K"},
		{"https://ping.downbeat.sh/ping/K/", "success", "", "https://ping.downbeat.sh/ping/K"},
		{"https://ping.downbeat.sh/ping/K", "start", "r 1", "https://ping.downbeat.sh/ping/K/start?rid=r+1"},
		{"https://ping.downbeat.sh/ping/K", "3", "", "https://ping.downbeat.sh/ping/K/3"},
	} {
		got, err := api.PingURL(tc.base, tc.kind, tc.rid)
		if err != nil || got != tc.want {
			t.Errorf("PingURL(%q, %q, %q) = %q, %v; want %q", tc.base, tc.kind, tc.rid, got, err, tc.want)
		}
	}
	if _, err := api.PingURL("ping.downbeat.sh/ping/K", "", ""); err == nil {
		t.Error("a URL without a scheme was accepted")
	}
}

func TestValidKind(t *testing.T) {
	for k, want := range map[api.Kind]bool{
		"start": true, "success": true, "fail": true, "log": true, "0": true, "255": true,
		"256": false, "-1": false, "01": false, "done": false, "": false,
	} {
		if api.ValidKind(k) != want {
			t.Errorf("ValidKind(%q) = %v", k, !want)
		}
	}
	if api.ExitCode(256) != "0" || api.ExitCode(-1) != "fail" || api.ExitCode(3) != "3" {
		t.Error("ExitCode maps wrongly")
	}
}

func TestPingRetries(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	f.FailPings = 2
	p := api.NewPinger("test")
	p.Backoff = time.Millisecond
	if err := p.Ping(context.Background(), c.PingURL, "start", "r1", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.Pings(); len(got) != 1 || got[0].Kind != "start" || got[0].RunID != "r1" || got[0].Method != "POST" {
		t.Fatalf("pings = %+v", got)
	}
	// 404 is not retried.
	f.FailPings = 0
	if err := p.Ping(context.Background(), f.URL+"/ping/nope", "success", "", nil); err == nil {
		t.Fatal("unknown key gave no error")
	}
	// Bodies over the limit keep their tail.
	big := make([]byte, api.MaxPingBody+100)
	big[len(big)-1] = 'z'
	if err := p.Ping(context.Background(), c.PingURL, "log", "", big); err != nil {
		t.Fatal(err)
	}
	got := f.Pings()
	if b := got[len(got)-1].Body; len(b) != api.MaxPingBody || b[len(b)-1] != 'z' {
		t.Fatalf("body length %d", len(b))
	}
}

// A ping whose answer is lost is sent again and counts once.
func TestPingWithoutAnAnswer(t *testing.T) {
	f := fake.New()
	defer f.Close()
	c := f.AddCheck("job")
	p := api.NewPinger("test")
	p.Backoff = 20 * time.Millisecond
	pids := map[string]bool{}
	for i, kind := range []api.Kind{"start", "0", "3", "log"} {
		f.Tries, f.LoseAnswers = nil, 2
		if err := p.Ping(context.Background(), c.PingURL, kind, "r1", nil); err != nil {
			t.Fatal(err)
		}
		if got := f.Pings(); len(got) != i+1 {
			t.Fatalf("%s: stored %d times", kind, len(got)-i)
		}
		if len(f.Tries) != 3 || f.Tries[0].PID == "" || f.Tries[0].Ago != "" {
			t.Fatalf("%s: tries %+v", kind, f.Tries)
		}
		for i, try := range f.Tries {
			if try.PID != f.Tries[0].PID {
				t.Errorf("%s: another id on try %d", kind, i+1)
			}
			// Pauses of 20 and 40 ms. The job waits for its start ping, so
			// a start is never in the past.
			ago, _ := strconv.ParseFloat(try.Ago, 64)
			if least := []float64{0, .02, .06}[i]; kind == "start" && try.Ago != "" || kind != "start" && ago < least || ago > 5 {
				t.Errorf("%s: ago %q on try %d", kind, try.Ago, i+1)
			}
		}
		pids[f.Tries[0].PID] = true
	}
	if len(pids) != 4 {
		t.Errorf("%d ids for 4 pings", len(pids))
	}
}

func TestFindCheck(t *testing.T) {
	f := fake.New()
	defer f.Close()
	a := f.AddCheck("backup")
	f.AddCheck("twin")
	f.AddCheck("twin")
	c := api.New(f.URL, fake.Key, "test")
	ctx := context.Background()
	if got, err := c.FindCheck(ctx, "backup"); err != nil || got.ID != a.ID {
		t.Fatalf("by name: %v %v", got, err)
	}
	if got, err := c.FindCheck(ctx, a.ID); err != nil || got.Name != "backup" {
		t.Fatalf("by id: %v %v", got, err)
	}
	if _, err := c.FindCheck(ctx, "twin"); err == nil {
		t.Fatal("ambiguous name was accepted")
	}
	if _, err := c.FindCheck(ctx, "nope"); !api.IsNotFound(err) {
		t.Fatalf("missing: %v", err)
	}
	bad := api.New(f.URL, "dbk_wrong", "test")
	if _, err := bad.ListChecks(ctx); err == nil || err.Error() != "invalid API key (HTTP 401)" {
		t.Fatalf("bad key: %v", err)
	}
	if _, err := api.New(f.URL, "", "test").ListChecks(ctx); err != api.ErrNoKey {
		t.Fatalf("no key: %v", err)
	}
}

func TestValidMetric(t *testing.T) {
	for m, want := range map[string]bool{
		"rows:1200": true, "lag_s:-0.5": true, "a1:1e3": true,
		"Rows:1": false, "1rows:1": false, "rows": false, "rows:": false, "rows:abc": false,
		"duration:5": false, "rows:NaN": false, "rows:Inf": false, ":1": false,
		strings.Repeat("a", 40) + ":1": true, strings.Repeat("a", 41) + ":1": false,
	} {
		if api.ValidMetric(m) != want {
			t.Errorf("ValidMetric(%q) = %v", m, !want)
		}
	}
}

func TestParseAssertions(t *testing.T) {
	as, err := api.ParseAssertions("rows > 0, duration < 30m\nlag_s<=1.5, Errors == 0, duration >= 90")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range as {
		got = append(got, a.String())
	}
	if want := "rows > 0|duration < 30m|lag_s <= 1.5|errors == 0|duration >= 90s"; strings.Join(got, "|") != want {
		t.Fatalf("got %q", strings.Join(got, "|"))
	}
	if as[1].Value != 1800 {
		t.Fatalf("duration value %v", as[1].Value)
	}
	for _, bad := range []string{"rows", "rows > x", "1rows > 1", "rows ~ 1", "rows >"} {
		if _, err := api.ParseAssertions(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if as, err := api.ParseAssertions(""); err != nil || len(as) != 0 {
		t.Fatalf("empty: %v %v", as, err)
	}
}
