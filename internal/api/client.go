// Package api is a small client for the Downbeat REST API and ping
// protocol, as documented at https://app.downbeat.sh/docs/api.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is the hosted Downbeat app.
const DefaultBaseURL = "https://app.downbeat.sh"

// Client calls the REST API with an API key.
type Client struct {
	BaseURL   string
	APIKey    string
	UserAgent string
	HTTP      *http.Client
	// NoKey sends requests without a key, for an HTTP client that knows who
	// calls. Otherwise a missing key is ErrNoKey.
	NoKey bool
}

// New returns a client for baseURL (DefaultBaseURL when empty).
func New(baseURL, apiKey, userAgent string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		APIKey:    apiKey,
		UserAgent: userAgent,
		HTTP:      &http.Client{Timeout: 30 * time.Second},
	}
}

// Error is an answer from the API other than 2xx.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
}

// redirects is what went wrong when an HTTP client that follows no redirects
// gets one.
const redirects = "this address redirects, and redirects are not followed: use the address it leads to"

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// ErrNoKey is returned by calls that need an API key when none is set.
var ErrNoKey = errors.New("no API key: set DOWNBEAT_API_KEY (make one under Settings, Service accounts)")

// Call sends one request and returns the answer as it came, nil when it has
// no body. path starts with /api/ and is escaped already; in is sent as JSON
// unless it is nil.
func (c *Client) Call(ctx context.Context, method, path string, in any) (json.RawMessage, error) {
	if c.APIKey == "" && !c.NoKey {
		return nil, ErrNoKey
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		e := &Error{Status: resp.StatusCode}
		var msg struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &msg) == nil {
			e.Message = msg.Error
		}
		if resp.StatusCode < 400 {
			e.Message = redirects
		}
		if e.Message == "" {
			e.Message = strings.TrimSpace(http.StatusText(resp.StatusCode))
		}
		return nil, e
	}
	if resp.StatusCode == http.StatusNoContent || len(data) == 0 {
		return nil, nil
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("the answer to %s %s is not JSON", method, path)
	}
	return data, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	data, err := c.Call(ctx, method, path, in)
	if err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("reading the answer to %s %s: %w", method, path, err)
	}
	return nil
}

// Check is a check as the API returns it.
type Check struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Status is new, up, running, down or paused. Downbeat can add values,
	// here and in a ping's kind and an event's reason: show them as they are.
	Status            string   `json:"status"`
	PingURL           string   `json:"ping_url"`
	Cron              string   `json:"cron,omitempty"`
	IntervalSeconds   int64    `json:"interval_seconds,omitempty"`
	TimeZone          string   `json:"time_zone"`
	GraceSeconds      int64    `json:"grace_seconds"`
	MaxRuntimeSeconds int64    `json:"max_runtime_seconds,omitempty"`
	HeartbeatSeconds  int64    `json:"heartbeat_seconds,omitempty"`
	AlertEmails       []string `json:"alert_emails"`
	// UnconfirmedEmails are those of AlertEmails that get no alerts yet,
	// because nobody has confirmed them.
	UnconfirmedEmails []string `json:"unconfirmed_emails,omitempty"`
	ChannelIDs        []int64  `json:"channel_ids"`
	// LastPingAt is nil until the job first reports a run.
	LastPingAt *time.Time `json:"last_ping_at"`
	// RunStartedAt is when the run in progress started, nil when none is. A
	// check that is down stays down until a run succeeds.
	RunStartedAt *time.Time `json:"run_started_at"`
	// NextDeadline is when the check goes down without a ping. A new check
	// has one too.
	NextDeadline *time.Time  `json:"next_deadline"`
	CreatedAt    time.Time   `json:"created_at"`
	Kubernetes   *Kubernetes `json:"kubernetes,omitempty"`
	// Assertions are rules on the values a job reports.
	Assertions []Assertion `json:"assertions,omitempty"`
	// EmailAddress takes pings by email. It is a secret, like PingURL.
	EmailAddress  string         `json:"email_address,omitempty"`
	EmailKeywords *EmailKeywords `json:"email_keywords,omitempty"`
}

// EmailKeywords say what an email to a check's address reports, by words in
// its subject. With none, every email is a success.
type EmailKeywords struct {
	Success []string `json:"success,omitzero" jsonschema:"a subject with one of these is a success"`
	Fail    []string `json:"fail,omitzero" jsonschema:"a subject with one of these is a failure; checked first"`
	Start   []string `json:"start,omitzero" jsonschema:"a subject with one of these starts a run"`
}

// Kubernetes names the CronJob a check made by the agent watches.
type Kubernetes struct {
	ClusterID string `json:"cluster_id"`
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// NewCheck is the body of Create a check.
type NewCheck struct {
	Name              string         `json:"name"`
	Cron              string         `json:"cron,omitempty"`
	IntervalSeconds   int64          `json:"interval_seconds,omitempty"`
	TimeZone          string         `json:"time_zone,omitempty"`
	GraceSeconds      *int64         `json:"grace_seconds,omitempty"`
	MaxRuntimeSeconds int64          `json:"max_runtime_seconds,omitempty"`
	HeartbeatSeconds  int64          `json:"heartbeat_seconds,omitempty"`
	Assertions        []Assertion    `json:"assertions,omitempty"`
	AlertEmails       []string       `json:"alert_emails,omitempty"`
	ChannelIDs        []int64        `json:"channel_ids,omitempty"`
	EmailKeywords     *EmailKeywords `json:"email_keywords,omitempty"`
}

// CheckPatch is the body of Change a check: nil fields stay as they are.
type CheckPatch struct {
	Name              *string        `json:"name,omitempty"`
	Cron              *string        `json:"cron,omitempty"`
	IntervalSeconds   *int64         `json:"interval_seconds,omitempty"`
	TimeZone          *string        `json:"time_zone,omitempty"`
	GraceSeconds      *int64         `json:"grace_seconds,omitempty"`
	MaxRuntimeSeconds *int64         `json:"max_runtime_seconds,omitempty"`
	HeartbeatSeconds  *int64         `json:"heartbeat_seconds,omitempty"`
	Assertions        *[]Assertion   `json:"assertions,omitempty"`
	AlertEmails       *[]string      `json:"alert_emails,omitempty"`
	ChannelIDs        *[]int64       `json:"channel_ids,omitempty"`
	EmailKeywords     *EmailKeywords `json:"email_keywords,omitempty"`
}

// Ping is one stored ping.
type Ping struct {
	ID         int64     `json:"id,omitempty"`
	Kind       string    `json:"kind"`
	ReceivedAt time.Time `json:"received_at"`
	// HappenedAt is set when the job said that the ping had to wait.
	HappenedAt *time.Time `json:"happened_at,omitempty"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	DurationMS *int64     `json:"duration_ms,omitempty"`
	SourceIP   *string    `json:"source_ip,omitempty"`
	RunID      *string    `json:"run_id,omitempty"`
	RunURL     *string    `json:"run_url,omitempty"`
	// Test marks a test ping someone sent from Downbeat. Its kind is log and
	// it changes nothing about the check.
	Test    bool `json:"test"`
	HasBody bool `json:"has_body"`
	// Metrics are the values the job reported, by name.
	Metrics map[string]float64 `json:"metrics,omitempty"`
	// BrokenAssertion is the rule that made a reported success a failure,
	// with the value reported, e.g. "rows > 1000, got 412".
	BrokenAssertion string `json:"broken_assertion,omitempty"`
}

// PingDetail is one ping with the body the job sent.
type PingDetail struct {
	Ping
	Body      string `json:"body"`
	UserAgent string `json:"user_agent,omitempty"`
}

// Event is a change between up and down.
type Event struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason,omitempty"`
	// Detail says more about the reason, e.g. which assertion broke.
	Detail string `json:"detail,omitempty"`
	// Note says so when Downbeat itself could not receive pings at the time.
	Note string    `json:"note,omitempty"`
	At   time.Time `json:"at"`
	// Muted means that no alert was sent for this event.
	Muted bool `json:"muted"`
	// Alerts say how the alert went, for each address and channel.
	Alerts []Delivery `json:"alerts,omitempty"`
}

// Delivery is one alert on its way to an address or a channel.
type Delivery struct {
	Email     string     `json:"email,omitempty"`
	ChannelID int64      `json:"channel_id,omitempty"`
	Status    string     `json:"status"`
	SentAt    *time.Time `json:"sent_at"`
	Error     string     `json:"error,omitempty"`
}

// Me says who the key is.
type Me struct {
	Account          string `json:"account"`
	Role             string `json:"role"`
	Kind             string `json:"kind"`
	Email            string `json:"email,omitempty"`
	ServiceAccountID string `json:"service_account_id,omitempty"`
	ServiceAccount   string `json:"service_account,omitempty"`
	KeyID            string `json:"key_id,omitempty"`
}

// Me calls Who am I.
func (c *Client) Me(ctx context.Context) (*Me, error) {
	var m Me
	return &m, c.do(ctx, "GET", "/api/v1/me", nil, &m)
}

// ListChecks returns every check of the account.
func (c *Client) ListChecks(ctx context.Context) ([]Check, error) {
	var out struct {
		Checks []Check `json:"checks"`
	}
	err := c.do(ctx, "GET", "/api/v1/checks", nil, &out)
	return out.Checks, err
}

// GetCheck returns one check by id.
func (c *Client) GetCheck(ctx context.Context, id string) (*Check, error) {
	var ch Check
	return &ch, c.do(ctx, "GET", "/api/v1/checks/"+url.PathEscape(id), nil, &ch)
}

// CreateCheck makes a check.
func (c *Client) CreateCheck(ctx context.Context, n NewCheck) (*Check, error) {
	var ch Check
	return &ch, c.do(ctx, "POST", "/api/v1/checks", n, &ch)
}

// UpdateCheck changes the fields of p that are set.
func (c *Client) UpdateCheck(ctx context.Context, id string, p CheckPatch) (*Check, error) {
	var ch Check
	return &ch, c.do(ctx, "PATCH", "/api/v1/checks/"+url.PathEscape(id), p, &ch)
}

// PauseCheck pauses (pause true) or resumes a check. Resuming is refused
// with a 422 while the check's CronJob is suspended or the plan has no room.
func (c *Client) PauseCheck(ctx context.Context, id string, pause bool) (*Check, error) {
	action := "resume"
	if pause {
		action = "pause"
	}
	var ch Check
	return &ch, c.do(ctx, "POST", "/api/v1/checks/"+url.PathEscape(id)+"/"+action, nil, &ch)
}

// DeleteCheck deletes a check with its history.
func (c *Client) DeleteCheck(ctx context.Context, id string) error {
	return c.do(ctx, "DELETE", "/api/v1/checks/"+url.PathEscape(id), nil, nil)
}

// ListPings returns a check's recent pings, newest first.
func (c *Client) ListPings(ctx context.Context, id string, limit int) ([]Ping, error) {
	var out struct {
		Pings []Ping `json:"pings"`
	}
	err := c.do(ctx, "GET", fmt.Sprintf("/api/v1/checks/%s/pings?limit=%d", url.PathEscape(id), clampLimit(limit)), nil, &out)
	return out.Pings, err
}

// GetPing returns one ping of a check with its body.
func (c *Client) GetPing(ctx context.Context, checkID string, pingID int64) (*PingDetail, error) {
	var p PingDetail
	return &p, c.do(ctx, "GET", fmt.Sprintf("/api/v1/checks/%s/pings/%d", url.PathEscape(checkID), pingID), nil, &p)
}

// LatestOutput returns the newest ping of a check that carries a body
// (a run's output or a message), looking at up to the last 100 pings, or
// a 404 Error when none has one.
func (c *Client) LatestOutput(ctx context.Context, checkID string) (*PingDetail, error) {
	pings, err := c.ListPings(ctx, checkID, 100)
	if err != nil {
		return nil, err
	}
	for _, p := range pings {
		if p.HasBody {
			return c.GetPing(ctx, checkID, p.ID)
		}
	}
	return nil, &Error{Status: http.StatusNotFound, Message: "none of the last 100 pings has output"}
}

// ListEvents returns a check's recent up and down events, newest first.
func (c *Client) ListEvents(ctx context.Context, id string, limit int) ([]Event, error) {
	var out struct {
		Events []Event `json:"events"`
	}
	err := c.do(ctx, "GET", fmt.Sprintf("/api/v1/checks/%s/events?limit=%d", url.PathEscape(id), clampLimit(limit)), nil, &out)
	return out.Events, err
}

func clampLimit(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > 100:
		return 100
	}
	return n
}

// LooksLikeID reports whether s has the form of a check id (32 hex digits).
func LooksLikeID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// FindCheck returns the check with id or exact name ref. A name that
// several checks share is an error, so a ping never goes to the wrong one.
func (c *Client) FindCheck(ctx context.Context, ref string) (*Check, error) {
	if LooksLikeID(ref) {
		ch, err := c.GetCheck(ctx, ref)
		if err == nil || !IsNotFound(err) {
			return ch, err
		}
	}
	checks, err := c.ListChecks(ctx)
	if err != nil {
		return nil, err
	}
	var found *Check
	for i := range checks {
		if checks[i].Name == ref {
			if found != nil {
				return nil, fmt.Errorf("several checks are named %q: use the check's id", ref)
			}
			found = &checks[i]
		}
	}
	if found == nil {
		return nil, &Error{Status: http.StatusNotFound, Message: fmt.Sprintf("no check named %q", ref)}
	}
	return found, nil
}
