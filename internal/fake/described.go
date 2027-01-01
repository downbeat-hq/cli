package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

// Described is a Downbeat that knows only its API description. It refuses a
// request that does not fit the description and answers any other with the
// description's example.
type Described struct {
	*httptest.Server
	mu       sync.Mutex
	requests []Request
	refuse   map[string]refusal
}

// Request is one request that Described got.
type Request struct {
	Operation string
	Path      string // as sent, still escaped
	Query     url.Values
	Body      any // nil for none
}

type refusal struct {
	status  int
	message string
}

// NewDescribed starts a fake for an OpenAPI description.
func NewDescribed(description []byte) (*Described, error) {
	// The schemas refer to each other. Validation wants them under $defs.
	var d struct {
		Paths map[string]map[string]struct {
			ID         string `json:"operationId"`
			Parameters []struct {
				Name, In string
				Required bool
				Schema   struct{ Type string }
			}
			RequestBody *struct {
				Content map[string]struct{ Schema json.RawMessage }
			}
			Responses map[string]struct {
				Content map[string]struct{ Example any }
			}
		}
		Components struct{ Schemas json.RawMessage }
	}
	description = []byte(strings.ReplaceAll(string(description), "#/components/schemas/", "#/$defs/"))
	if err := json.Unmarshal(description, &d); err != nil {
		return nil, err
	}
	s := &Described{refuse: map[string]refusal{}}
	mux := http.NewServeMux()
	for path, methods := range d.Paths {
		for method, op := range methods {
			if !strings.HasPrefix(path, "/api/") {
				continue
			}
			body := sync.OnceValues(func() (*jsonschema.Resolved, error) {
				var schema jsonschema.Schema
				whole := fmt.Sprintf(`{"$defs": %s, "allOf": [%s]}`, d.Components.Schemas, op.RequestBody.Content["application/json"].Schema)
				if err := json.Unmarshal([]byte(whole), &schema); err != nil {
					return nil, err
				}
				return schema.Resolve(nil)
			})
			check := func(r *http.Request, got *Request) error {
				var known []string
				for _, p := range op.Parameters {
					v := r.PathValue(p.Name)
					if p.In == "query" {
						known = append(known, p.Name)
						v = got.Query.Get(p.Name)
					}
					var n int64
					if v == "" && p.Required {
						return fmt.Errorf("%s is missing", p.Name)
					} else if v != "" && p.Schema.Type == "integer" && json.Unmarshal([]byte(v), &n) != nil {
						return fmt.Errorf("%s is no number: %q", p.Name, v)
					}
				}
				for name := range got.Query {
					if !slices.Contains(known, name) {
						return fmt.Errorf("unknown query parameter %s", name)
					}
				}
				data, _ := io.ReadAll(r.Body)
				if op.RequestBody == nil {
					if len(data) > 0 {
						return fmt.Errorf("a body where none belongs: %s", data)
					}
					return nil
				}
				if err := json.Unmarshal(data, &got.Body); err != nil {
					return err
				}
				schema, err := body()
				if err != nil {
					return err
				}
				return schema.Validate(got.Body)
			}
			mux.HandleFunc(strings.ToUpper(method)+" "+path, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+Key {
					write(w, 401, map[string]string{"error": "invalid API key"})
					return
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				got := Request{Operation: op.ID, Path: r.URL.EscapedPath(), Query: r.URL.Query()}
				if err := check(r, &got); err != nil {
					write(w, 400, map[string]string{"error": err.Error()})
					return
				}
				s.requests = append(s.requests, got)
				if no, ok := s.refuse[op.ID]; ok {
					write(w, no.status, map[string]string{"error": no.message})
					return
				}
				for status, answer := range op.Responses {
					if !strings.HasPrefix(status, "2") {
						continue
					}
					var code int
					fmt.Sscan(status, &code)
					if c, ok := answer.Content["application/json"]; ok {
						write(w, code, c.Example)
					} else {
						w.WriteHeader(code)
					}
				}
			})
		}
	}
	s.Server = httptest.NewServer(mux)
	return s, nil
}

// Refuse makes an operation answer with an error from now on.
func (s *Described) Refuse(operation string, status int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse[operation] = refusal{status, message}
}

// Requests returns the requests that fitted the description since the last
// call.
func (s *Described) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.requests
	s.requests = nil
	return out
}
