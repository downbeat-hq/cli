package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxPingBody is how much of a ping's body Downbeat keeps.
const MaxPingBody = 10 * 1024

// Pinger sends pings to a check's ping URL. Ping URLs carry their own
// secret, so no API key is needed.
type Pinger struct {
	HTTP      *http.Client
	UserAgent string
	// Attempts is how many times a ping is tried when the network fails or
	// Downbeat answers 5xx or 429. Default 4.
	Attempts int
	// Backoff is the wait before the second attempt; it doubles after.
	// Default 1s.
	Backoff time.Duration
}

// NewPinger returns a Pinger with a 10 s timeout per attempt.
func NewPinger(userAgent string) *Pinger {
	return &Pinger{HTTP: &http.Client{Timeout: 10 * time.Second}, UserAgent: userAgent}
}

// Kind is what a ping reports: "start", "success", "fail", "log" or an
// exit code "0" to "255".
type Kind string

// ExitCode returns the kind for exit code n; codes outside 0..255 are
// reported as failure, keeping the low 8 bits like a shell does.
func ExitCode(n int) Kind {
	if n < 0 {
		return "fail"
	}
	return Kind(strconv.Itoa(n & 0xff))
}

// ValidKind reports whether k is a kind Downbeat accepts.
func ValidKind(k Kind) bool {
	switch k {
	case "start", "success", "fail", "log":
		return true
	}
	n, err := strconv.Atoi(string(k))
	return err == nil && n >= 0 && n <= 255 && strconv.Itoa(n) == string(k)
}

// PingURL builds the address of a ping of kind k with run id rid.
func PingURL(base string, k Kind, rid string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("not a ping URL: %q", base)
	}
	if k != "" && k != "success" {
		u.Path += "/" + string(k)
	}
	if rid != "" {
		q := u.Query()
		q.Set("rid", rid)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

// Ping sends one ping about something that happens now and returns once
// Downbeat has stored it. body may be nil; only its last MaxPingBody bytes are
// sent.
func (p *Pinger) Ping(ctx context.Context, pingURL string, k Kind, rid string, body []byte) error {
	return p.PingAt(ctx, time.Now(), pingURL, k, rid, body, nil)
}

// NewRunID returns a random run id.
func NewRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MaxMetrics is how many metrics one ping may carry.
const MaxMetrics = 20

// ValidMetric reports whether m has the form Downbeat accepts, name:number,
// with a name of a lower-case letter then up to 39 lower-case letters,
// digits or _. "duration" is Downbeat's own (the measured run time).
func ValidMetric(m string) bool {
	name, num, ok := strings.Cut(m, ":")
	if !ok || name == "" || len(name) > 40 || name[0] < 'a' || name[0] > 'z' || name == "duration" {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	f, err := strconv.ParseFloat(num, 64)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// maxAgo is the most Downbeat takes as the age of an event.
const maxAgo = 24 * time.Hour

// age is how long ago t was. The monotonic clock stands still while the machine
// sleeps, and the wall clock can be set back, so the longer of the two counts.
func age(t time.Time) time.Duration {
	return max(time.Since(t), time.Now().Round(0).Sub(t.Round(0)))
}

// PingAt is Ping about something that happened at at, with values the job
// reports (name:number), checked against the check's assertions on success.
//
// Each try carries the same random id, so Downbeat stores the ping once also
// when only its answer was lost. It says as well how long ago at is, so that
// the run time does not grow by the wait. A start does not: the job begins when
// its start ping is through, not when that was first tried.
func (p *Pinger) PingAt(ctx context.Context, at time.Time, pingURL string, k Kind, rid string, body []byte, metrics []string) error {
	if !ValidKind(k) {
		return fmt.Errorf("unknown ping kind %q", k)
	}
	u, err := PingURL(pingURL, k, rid)
	if err != nil {
		return err
	}
	if len(metrics) > MaxMetrics {
		return fmt.Errorf("%d metrics: at most %d go with one ping", len(metrics), MaxMetrics)
	}
	pu, err := url.Parse(u)
	if err != nil {
		return err
	}
	q := pu.Query()
	for _, m := range metrics {
		if !ValidMetric(m) {
			return fmt.Errorf("bad metric %q: use name:number, e.g. rows:1200", m)
		}
		q.Add("metric", m)
	}
	q.Set("pid", rand.Text())
	if len(body) > MaxPingBody {
		body = body[len(body)-MaxPingBody:]
	}
	attempts := p.Attempts
	if attempts <= 0 {
		attempts = 4
	}
	wait := p.Backoff
	if wait <= 0 {
		wait = time.Second
	}
	var last error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%w (last: %v)", ctx.Err(), last)
			case <-time.After(wait):
			}
			wait *= 2
		}
		if ago := age(at); k != "start" && ago >= time.Millisecond {
			q.Set("ago", strconv.FormatFloat(min(ago, maxAgo).Seconds(), 'f', 3, 64))
		}
		pu.RawQuery = q.Encode()
		retry, err := p.once(ctx, pu.String(), body)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			return err
		}
	}
	return last
}

func (p *Pinger) once(ctx context.Context, u string, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if p.UserAgent != "" {
		req.Header.Set("User-Agent", p.UserAgent)
	}
	client := p.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
		return false, nil
	case resp.StatusCode == http.StatusNotFound:
		return false, fmt.Errorf("ping: unknown ping URL (HTTP 404): was the check deleted?")
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("ping: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	case resp.StatusCode >= 300 && resp.StatusCode <= 399:
		return false, &Error{Status: resp.StatusCode, Message: "ping: " + redirects}
	default:
		return false, &Error{Status: resp.StatusCode, Message: "ping: " + strings.TrimSpace(string(msg))}
	}
}
