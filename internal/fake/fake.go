// Package fake is a small in-memory Downbeat for tests: the parts of the
// REST API and ping protocol the CLI uses.
package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/downbeat-hq/cli/internal/api"
)

// Key is the API key the fake accepts.
const Key = "dbk_test"

// Ping is one ping the fake received.
type Ping struct {
	ID      int64
	CheckID string
	Kind    string // start, success, fail, log or an exit code
	RunID   string
	Body    string
	Method  string
	Metrics []string // name:number, as sent
	Broken  string   // the assertion a success broke
	PID     string   // the id of this one ping
	Ago     string   // as sent, "" for none
}

// at is the time of everything that happens in the fake.
var at = time.Unix(1700000000, 0).UTC()

// Server is the fake.
type Server struct {
	*httptest.Server
	mu        sync.Mutex
	checks    map[string]*api.Check
	order     []string
	keys      map[string]string // ping key -> check id
	pings     []Ping
	events    map[string][]api.Event // by check id, oldest first
	failed    map[string]bool        // checks whose last run failed
	suspended map[string]bool        // checks whose CronJob is suspended
	seq       int
	// FailPings makes the next n pings answer 503.
	FailPings int
	// LoseAnswers makes the next n pings end without an answer, though they
	// are stored.
	LoseAnswers int
	// Took is how long every request takes.
	Took time.Duration
	// Tries are all requests for a ping, also those that failed.
	Tries []Ping
	// RefuseMetrics makes pings with metrics answer 400.
	RefuseMetrics bool
}

// New starts a fake Downbeat.
func New() *Server {
	s := &Server{checks: map[string]*api.Check{}, keys: map[string]string{}, events: map[string][]api.Event{},
		failed: map[string]bool{}, suspended: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/me", s.auth(func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, api.Me{Account: "Test", Role: "editor", Kind: "service_account", ServiceAccount: "ci", ServiceAccountID: "sa_1", KeyID: "key_1"})
	}))
	mux.HandleFunc("GET /api/v1/checks", s.auth(s.list))
	mux.HandleFunc("POST /api/v1/checks", s.auth(s.create))
	mux.HandleFunc("GET /api/v1/checks/{id}", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) { write(w, 200, c) })))
	mux.HandleFunc("PATCH /api/v1/checks/{id}", s.auth(s.withCheck(s.patch)))
	mux.HandleFunc("POST /api/v1/checks/{id}/pause", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		if c.Status == "down" {
			s.event(c, api.Event{Kind: "up", Reason: "recovered", Detail: "the check was paused", Muted: true})
		}
		c.Status, c.NextDeadline, c.RunStartedAt = "paused", nil, nil
		write(w, 200, c)
	})))
	mux.HandleFunc("POST /api/v1/checks/{id}/resume", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		if s.suspended[c.ID] {
			write(w, 422, map[string]string{"error": "this check is paused because its CronJob is suspended; it resumes when the CronJob does"})
			return
		}
		if c.Status == "paused" {
			c.Status, c.NextDeadline = "up", deadline(c)
			if c.LastPingAt == nil || s.failed[c.ID] {
				c.Status = "new"
			}
		}
		write(w, 200, c)
	})))
	mux.HandleFunc("DELETE /api/v1/checks/{id}", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		delete(s.checks, c.ID)
		w.WriteHeader(204)
	})))
	mux.HandleFunc("GET /api/v1/checks/{id}/pings", s.auth(s.withCheck(s.listPings)))
	mux.HandleFunc("GET /api/v1/checks/{id}/pings/{ping}", s.auth(s.withCheck(s.getPing)))
	mux.HandleFunc("GET /api/v1/checks/{id}/events", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		out := []api.Event{}
		for _, e := range slices.Backward(s.events[c.ID]) {
			out = append(out, e)
		}
		write(w, 200, map[string]any{"events": out})
	})))
	mux.HandleFunc("/ping/{key}", s.ping)
	mux.HandleFunc("/ping/{key}/{kind}", s.ping)
	s.Server = httptest.NewServer(mux)
	return s
}

// AddCheck adds a check directly and returns it.
func (s *Server) AddCheck(name string) *api.Check {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(api.NewCheck{Name: name, Cron: "0 3 * * *"})
}

// Suspend pauses a check the way a suspended CronJob does: it cannot be
// resumed.
func (s *Server) Suspend(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.suspended[id] = true
	s.checks[id].Status, s.checks[id].NextDeadline = "paused", nil
}

// SetStatus gives a check any status, also one the CLI does not know.
func (s *Server) SetStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks[id].Status = status
}

// AddEvent adds an event to a check's history.
func (s *Server) AddEvent(id string, e api.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.event(s.checks[id], e)
}

// AddPing stores a ping as it is, without applying it to its check.
func (s *Server) AddPing(p Ping) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.ID = int64(len(s.pings) + 1)
	s.pings = append(s.pings, p)
}

func (s *Server) event(c *api.Check, e api.Event) {
	e.At = at
	s.events[c.ID] = append(s.events[c.ID], e)
}

// deadline is when c goes down without a ping, counted from now. The fake
// runs every cron schedule once a day.
func deadline(c *api.Check) *time.Time {
	every := c.IntervalSeconds
	if every == 0 {
		every = 86400
	}
	t := at.Add(time.Duration(every+c.GraceSeconds) * time.Second)
	return &t
}

func (s *Server) add(n api.NewCheck) *api.Check {
	s.seq++
	id := fmt.Sprintf("%032x", s.seq)
	key := fmt.Sprintf("key%d", s.seq)
	grace := int64(300)
	if n.GraceSeconds != nil {
		grace = *n.GraceSeconds
	}
	tz := n.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	c := &api.Check{ID: id, Name: n.Name, Status: "new", PingURL: s.URL + "/ping/" + key,
		Cron: n.Cron, IntervalSeconds: n.IntervalSeconds, TimeZone: tz, GraceSeconds: grace,
		MaxRuntimeSeconds: n.MaxRuntimeSeconds, HeartbeatSeconds: n.HeartbeatSeconds, Assertions: n.Assertions, AlertEmails: n.AlertEmails, ChannelIDs: n.ChannelIDs, EmailKeywords: n.EmailKeywords,
		CreatedAt: at}
	c.NextDeadline = deadline(c)
	if c.AlertEmails == nil {
		c.AlertEmails = []string{}
	}
	if c.ChannelIDs == nil {
		c.ChannelIDs = []int64{}
	}
	s.checks[id] = c
	s.order = append(s.order, id)
	s.keys[key] = id
	return c
}

// Pings returns the pings received so far.
func (s *Server) Pings() []Ping {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Ping(nil), s.pings...)
}

// Check returns a check by id, or nil.
func (s *Server) Check(id string) *api.Check {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.checks[id]; ok {
		cp := *c
		return &cp
	}
	return nil
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+Key {
			write(w, 401, map[string]string{"error": "invalid API key"})
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		time.Sleep(s.Took)
		h(w, r)
	}
}

func (s *Server) withCheck(h func(http.ResponseWriter, *http.Request, *api.Check)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.checks[r.PathValue("id")]
		if !ok {
			write(w, 404, map[string]string{"error": "check not found"})
			return
		}
		h(w, r, c)
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	out := []*api.Check{}
	for _, id := range s.order {
		if c, ok := s.checks[id]; ok {
			out = append(out, c)
		}
	}
	write(w, 200, map[string]any{"checks": out})
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var n api.NewCheck
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil {
		write(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if n.Name == "" || (n.Cron == "") == (n.IntervalSeconds == 0) {
		write(w, 422, map[string]string{"error": "give a name and cron or interval_seconds"})
		return
	}
	write(w, 201, s.add(n))
}

func (s *Server) patch(w http.ResponseWriter, r *http.Request, c *api.Check) {
	var p api.CheckPatch
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		write(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if p.Name != nil {
		c.Name = *p.Name
	}
	if p.Cron != nil {
		c.Cron, c.IntervalSeconds = *p.Cron, 0
	}
	if p.IntervalSeconds != nil {
		c.Cron, c.IntervalSeconds = "", *p.IntervalSeconds
	}
	if p.TimeZone != nil {
		c.TimeZone = *p.TimeZone
	}
	if p.GraceSeconds != nil {
		c.GraceSeconds = *p.GraceSeconds
	}
	if p.MaxRuntimeSeconds != nil {
		c.MaxRuntimeSeconds = *p.MaxRuntimeSeconds
	}
	if p.HeartbeatSeconds != nil {
		c.HeartbeatSeconds = *p.HeartbeatSeconds
	}
	if p.Assertions != nil {
		c.Assertions = *p.Assertions
	}
	if p.AlertEmails != nil {
		c.AlertEmails = *p.AlertEmails
	}
	if p.ChannelIDs != nil {
		c.ChannelIDs = *p.ChannelIDs
	}
	if p.EmailKeywords != nil {
		c.EmailKeywords = p.EmailKeywords
	}
	write(w, 200, c)
}

func (s *Server) listPings(w http.ResponseWriter, r *http.Request, c *api.Check) {
	out := []api.Ping{}
	for i := len(s.pings) - 1; i >= 0; i-- {
		p := s.pings[i]
		if p.CheckID != c.ID {
			continue
		}
		ap := toAPI(p)
		out = append(out, ap)
	}
	write(w, 200, map[string]any{"pings": out})
}

func toAPI(p Ping) api.Ping {
	ap := api.Ping{ID: p.ID, Kind: p.Kind, ReceivedAt: at, HasBody: p.Body != "", BrokenAssertion: p.Broken}
	if n, err := strconv.Atoi(p.Kind); err == nil {
		ap.ExitCode = &n
		ap.Kind = "success"
		if n != 0 {
			ap.Kind = "fail"
		}
	}
	if p.Broken != "" {
		ap.Kind = "fail"
	}
	if p.RunID != "" {
		rid := p.RunID
		ap.RunID = &rid
	}
	if len(p.Metrics) > 0 {
		ap.Metrics = values(p.Metrics)
	}
	return ap
}

func values(metrics []string) map[string]float64 {
	out := map[string]float64{}
	for _, m := range metrics {
		name, num, _ := strings.Cut(m, ":")
		out[name], _ = strconv.ParseFloat(num, 64)
	}
	return out
}

// broken returns the first rule the metrics break, as Downbeat words it, or
// "". The fake knows only > and says nothing about other rules.
func broken(rules []api.Assertion, metrics []string) string {
	got := values(metrics)
	for _, a := range rules {
		if v, ok := got[a.Metric]; a.Op == ">" && ok && v <= a.Value {
			return fmt.Sprintf("%s, got %v", a, v)
		}
	}
	return ""
}

// apply changes c as Downbeat does for a ping of the given kind.
func (s *Server) apply(c *api.Check, kind, broken string) {
	if c.Status == "paused" || kind == "log" {
		return
	}
	t := at
	c.LastPingAt = &t
	down := c.Status == "down"
	switch {
	case kind == "start":
		c.RunStartedAt, c.NextDeadline = &t, deadline(c)
		if !down {
			c.Status = "running"
		}
		return
	case broken != "" || kind == "fail" || (kind != "success" && strings.TrimLeft(kind, "0") != ""):
		if e := (api.Event{Kind: "down", Reason: "failed"}); !down {
			if broken != "" {
				e.Reason, e.Detail = "assertion", broken
			}
			s.event(c, e)
		}
		c.Status, c.NextDeadline, s.failed[c.ID] = "down", nil, true
	default:
		if down {
			s.event(c, api.Event{Kind: "up", Reason: "recovered"})
		}
		c.Status, c.NextDeadline, s.failed[c.ID] = "up", deadline(c), false
	}
	c.RunStartedAt = nil
}

// reported is what a ping of this kind reports: an exit code is a success or a
// failure.
func reported(kind string) string {
	if n, err := strconv.Atoi(kind); err == nil && n == 0 {
		return "success"
	} else if err == nil {
		return "fail"
	}
	return kind
}

func (s *Server) getPing(w http.ResponseWriter, r *http.Request, c *api.Check) {
	id, _ := strconv.ParseInt(r.PathValue("ping"), 10, 64)
	for _, p := range s.pings {
		if p.ID == id && p.CheckID == c.ID {
			write(w, 200, api.PingDetail{Ping: toAPI(p), Body: p.Body, UserAgent: "test"})
			return
		}
	}
	write(w, 404, map[string]string{"error": "ping not found"})
}

func (s *Server) ping(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kind := r.PathValue("kind")
	if kind == "" {
		kind = "success"
	}
	q := r.URL.Query()
	s.Tries = append(s.Tries, Ping{Kind: kind, PID: q.Get("pid"), Ago: q.Get("ago")})
	time.Sleep(s.Took)
	if s.FailPings > 0 {
		s.FailPings--
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	id, ok := s.keys[r.PathValue("key")]
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	metrics := q["metric"]
	for _, m := range metrics {
		if !api.ValidMetric(m) || s.RefuseMetrics {
			http.Error(w, "bad metric", http.StatusBadRequest)
			return
		}
	}
	body, _ := io.ReadAll(r.Body)
	if s.LoseAnswers > 0 {
		s.LoseAnswers--
		defer panic(http.ErrAbortHandler)
	}
	p := Ping{ID: int64(len(s.pings) + 1), CheckID: id, Kind: kind, RunID: q.Get("rid"), Body: string(body), Method: r.Method, Metrics: metrics,
		PID: q.Get("pid"), Ago: q.Get("ago")}
	if p.PID != "" && slices.ContainsFunc(s.pings, func(o Ping) bool {
		return o.CheckID == id && o.PID == p.PID && reported(o.Kind) == reported(kind)
	}) {
		w.Write([]byte("ok\n")) // stored already
		return
	}
	if c, ok := s.checks[id]; ok {
		if kind == "success" || kind == "0" {
			p.Broken = broken(c.Assertions, metrics)
		}
		s.apply(c, kind, p.Broken)
	}
	s.pings = append(s.pings, p)
	w.Write([]byte("ok\n"))
}
