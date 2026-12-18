// Package fake is a small in-memory Downbeat for tests: the parts of the
// REST API and ping protocol the CLI uses.
package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
}

// Server is the fake.
type Server struct {
	*httptest.Server
	mu     sync.Mutex
	checks map[string]*api.Check
	order  []string
	keys   map[string]string // ping key -> check id
	pings  []Ping
	seq    int
	// FailPings makes the next n pings answer 503.
	FailPings int
	// RefuseMetrics makes pings with metrics answer 400.
	RefuseMetrics bool
}

// New starts a fake Downbeat.
func New() *Server {
	s := &Server{checks: map[string]*api.Check{}, keys: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/me", s.auth(func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, api.Me{Account: "Test", Role: "editor", Kind: "service_account", ServiceAccount: "ci", ServiceAccountID: "sa_1", KeyID: "key_1"})
	}))
	mux.HandleFunc("GET /api/v1/checks", s.auth(s.list))
	mux.HandleFunc("POST /api/v1/checks", s.auth(s.create))
	mux.HandleFunc("GET /api/v1/checks/{id}", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) { write(w, 200, c) })))
	mux.HandleFunc("PATCH /api/v1/checks/{id}", s.auth(s.withCheck(s.patch)))
	mux.HandleFunc("POST /api/v1/checks/{id}/pause", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		c.Status = "paused"
		write(w, 200, c)
	})))
	mux.HandleFunc("POST /api/v1/checks/{id}/resume", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		c.Status = "up"
		write(w, 200, c)
	})))
	mux.HandleFunc("DELETE /api/v1/checks/{id}", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		delete(s.checks, c.ID)
		w.WriteHeader(204)
	})))
	mux.HandleFunc("GET /api/v1/checks/{id}/pings", s.auth(s.withCheck(s.listPings)))
	mux.HandleFunc("GET /api/v1/checks/{id}/pings/{ping}", s.auth(s.withCheck(s.getPing)))
	mux.HandleFunc("GET /api/v1/checks/{id}/events", s.auth(s.withCheck(func(w http.ResponseWriter, r *http.Request, c *api.Check) {
		write(w, 200, map[string]any{"events": []api.Event{{Kind: "down", Reason: "failed", At: time.Unix(1700000000, 0).UTC()}}})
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
		MaxRuntimeSeconds: n.MaxRuntimeSeconds, HeartbeatSeconds: n.HeartbeatSeconds, Assertions: n.Assertions, AlertEmails: n.AlertEmails, ChannelIDs: n.ChannelIDs,
		CreatedAt: time.Unix(1700000000, 0).UTC()}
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
	ap := api.Ping{ID: p.ID, Kind: p.Kind, ReceivedAt: time.Unix(1700000000, 0).UTC(), HasBody: p.Body != ""}
	if n, err := strconv.Atoi(p.Kind); err == nil {
		ap.ExitCode = &n
		ap.Kind = "success"
		if n != 0 {
			ap.Kind = "fail"
		}
	}
	if p.RunID != "" {
		rid := p.RunID
		ap.RunID = &rid
	}
	for _, m := range p.Metrics {
		name, num, _ := strings.Cut(m, ":")
		v, _ := strconv.ParseFloat(num, 64)
		if ap.Metrics == nil {
			ap.Metrics = map[string]float64{}
		}
		ap.Metrics[name] = v
	}
	return ap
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
	kind := r.PathValue("kind")
	if kind == "" {
		kind = "success"
	}
	metrics := r.URL.Query()["metric"]
	for _, m := range metrics {
		if !api.ValidMetric(m) || s.RefuseMetrics {
			http.Error(w, "bad metric", http.StatusBadRequest)
			return
		}
	}
	body, _ := io.ReadAll(r.Body)
	s.pings = append(s.pings, Ping{ID: int64(len(s.pings) + 1), CheckID: id, Kind: kind, RunID: r.URL.Query().Get("rid"), Body: string(body), Method: r.Method, Metrics: metrics})
	if c, ok := s.checks[id]; ok {
		switch {
		case kind == "start":
			c.Status = "running"
		case kind == "fail" || (kind != "success" && kind != "log" && strings.TrimLeft(kind, "0") != ""):
			c.Status = "down"
		case kind != "log":
			c.Status = "up"
		}
	}
	w.Write([]byte("ok\n"))
}
