// Package importer_test uses mcpserver the way another module does that serves
// the tools over HTTP to many callers. It may use only what mcpserver exports.
package importer_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// description is a small API: what the tools for checks need, and channels.
const description = `{"tags": [{"name": "Checks"}, {"name": "Alert channels"}], "paths": {
	"/api/v1/me": {"get": {"operationId": "getMe", "summary": "Who am I", "tags": ["Account"]}},
	"/api/v1/checks": {"get": {"operationId": "listChecks", "summary": "List checks", "tags": ["Checks"]}},
	"/api/v1/channels": {
		"get": {"operationId": "listChannels", "summary": "List channels", "tags": ["Alert channels"]},
		"post": {"operationId": "createChannel", "summary": "Add a channel", "tags": ["Alert channels"],
			"requestBody": {"required": true, "content": {"application/json": {"schema": {"properties": {"name": {"type": "string"}}}}}}}},
	"/api/v1/channels/{id}": {
		"get": {"operationId": "getChannel", "summary": "Get a channel", "tags": ["Alert channels"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "integer"}}],
			"responses": {"200": {"content": {"application/json": {"schema": {"properties": {"name": {"type": "string"}}}}}}}},
		"delete": {"operationId": "deleteChannel", "summary": "Remove a channel", "tags": ["Alert channels"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "integer"}}]}}}}`

// callerKey is where the middleware puts the key of whoever sent a request.
type callerKey struct{}

func callerOf(ctx context.Context) string { s, _ := ctx.Value(callerKey{}).(string); return s }

func fromContext(ctx context.Context, _ *mcp.CallToolRequest) (string, error) {
	return callerOf(ctx), nil
}

func fromHeader(_ context.Context, req *mcp.CallToolRequest) (string, error) {
	return bearer(req.Extra.Header), nil
}

func bearer(h http.Header) string { return strings.TrimPrefix(h.Get("Authorization"), "Bearer ") }

// transport is a Downbeat in memory. Each key has an account of its own, which
// is named like the key, as are the things in it.
type transport struct {
	// before runs before a request is answered, with the key it came with.
	before func(r *http.Request, key string)
	// answer, when set, answers instead.
	answer func(*http.Request) *httptest.ResponseRecorder

	mu   sync.Mutex
	sent []*http.Request
}

func (d *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	d.mu.Lock()
	d.sent = append(d.sent, r)
	d.mu.Unlock()
	key := cmp.Or(bearer(r.Header), callerOf(r.Context()))
	if d.before != nil {
		d.before(r, key)
	}
	w := httptest.NewRecorder()
	if d.answer != nil {
		w = d.answer(r)
	} else if r.Method == "DELETE" {
		w.WriteHeader(http.StatusNoContent)
	} else {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"/api/v1/me":          map[string]any{"account": "of " + key, "role": "editor"},
			"/api/v1/checks":      map[string]any{"checks": []any{map[string]any{"id": "of " + key, "name": "job", "ping_url": "https://ping.example.com/ping/" + key}}},
			"/api/v1/channels":    map[string]any{"channels": []any{}, "of": "of " + key},
			"/api/v1/channels/12": map[string]any{"name": "of " + key},
			"/ping/" + key:        "ok",
		}[r.URL.Path])
	}
	return w.Result(), nil
}

func (d *transport) requests() []*http.Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.sent
	d.sent = nil
	return out
}

// serve starts the importer's server and returns its address.
func serve(t *testing.T, o mcpserver.Options, stateless bool) string {
	t.Helper()
	tools, err := mcpserver.Load([]byte(description))
	if err != nil {
		t.Fatal(err)
	}
	s, err := tools.Server(o)
	if err != nil {
		t.Fatal(err)
	}
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: stateless, JSONResponse: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, bearer(r.Header))))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// with sends every request with a key.
type with string

func (key with) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(key))
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, address, key string) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: address, HTTPClient: &http.Client{Transport: with(key)}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// call calls a tool and returns its text, and whether it is an error.
func call(cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var text strings.Builder
	for _, c := range res.Content {
		if c, ok := c.(*mcp.TextContent); ok {
			text.WriteString(c.Text)
		}
	}
	return text.String(), res.IsError
}

// Two callers use one server at the same time. Every request goes out with the
// key of the caller whose tool call it belongs to.
func TestTwoCallers(t *testing.T) {
	for name, c := range map[string]struct {
		key       func(context.Context, *mcp.CallToolRequest) (string, error)
		stateless bool
	}{
		"context":               {fromContext, true},
		"header":                {fromHeader, true},
		"header, with sessions": {fromHeader, false},
		"transport":             {nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			// The first requests wait for each other, so both callers are
			// surely inside a tool at once.
			both := make(chan string)
			var once [2]sync.Once
			d := &transport{before: func(r *http.Request, key string) {
				if caller := callerOf(r.Context()); key != caller {
					t.Errorf("%s %s: key %q in a call by %q", r.Method, r.URL, key, caller)
				}
				once[int(key[len(key)-1]-'1')].Do(func() {
					select {
					case both <- key:
					case <-both:
					case <-time.After(10 * time.Second):
						t.Error("the other caller did not come")
					}
				})
			}}
			address := serve(t, mcpserver.Options{Key: c.key, Transport: d}, c.stateless)
			var wg sync.WaitGroup
			for _, key := range []string{"dbk_1", "dbk_2"} {
				cs := connect(t, address, key)
				for range 4 {
					wg.Go(func() {
						for range 10 {
							for _, c := range []struct {
								tool, want string
								args       map[string]any
							}{
								{"whoami", `"account":"of ` + key + `"`, nil},
								{"list_checks", `"id":"of ` + key + `"`, nil},
								{"report_run", `"sent":"success"`, map[string]any{"check": "job", "event": "success"}},
								{"list_channels", `"of":"of ` + key + `"`, nil},
								{"delete_channel", `"name":"of ` + key + `"`, map[string]any{"id": 12, "confirm_name": "of " + key}},
							} {
								if text, bad := call(cs, c.tool, c.args); bad || !strings.Contains(text, c.want) {
									t.Errorf("%s by %s: %s", c.tool, key, text)
								}
							}
						}
					})
				}
			}
			wg.Wait()
			n := 0
			for _, r := range d.requests() {
				if strings.HasPrefix(r.URL.Path, "/ping/") {
					n++
					if r.URL.Path != "/ping/"+callerOf(r.Context()) || r.Header.Get("Authorization") != "" {
						t.Errorf("%s by %s with %v", r.URL, callerOf(r.Context()), r.Header)
					}
				} else if c.key == nil && r.Header.Get("Authorization") != "" {
					t.Errorf("%s has a key from nowhere", r.URL)
				}
			}
			if n != 2*4*10 {
				t.Errorf("%d pings", n)
			}
		})
	}
}

// One session, and another key from one call to the next: the key of the call
// counts.
func TestKeyChangesInSession(t *testing.T) {
	address := serve(t, mcpserver.Options{Key: fromHeader, Transport: &transport{}}, false)
	key := "dbk_1"
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: address, DisableStandaloneSSE: true, HTTPClient: &http.Client{
			Transport: roundTrip(func(r *http.Request) (*http.Response, error) { return with(key).RoundTrip(r) })}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, key = range []string{"dbk_1", "dbk_2", "dbk_1"} {
		if text, bad := call(cs, "whoami", nil); bad || !strings.Contains(text, "of "+key) {
			t.Errorf("%s: %s", key, text)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Without a key nothing is sent, and no advice about the command line is given.
func TestNoKey(t *testing.T) {
	d := &transport{}
	for want, key := range map[string]func(context.Context, *mcp.CallToolRequest) (string, error){
		"without an API key": func(context.Context, *mcp.CallToolRequest) (string, error) { return "", nil },
		"came without":       func(context.Context, *mcp.CallToolRequest) (string, error) { return " \t ", nil },
		"sign in again": func(context.Context, *mcp.CallToolRequest) (string, error) {
			return "dbk_1", errors.New("sign in again")
		},
	} {
		cs := connect(t, serve(t, mcpserver.Options{Key: key, Transport: d}, true), "")
		for _, tool := range []string{"whoami", "list_channels"} {
			if text, bad := call(cs, tool, nil); !bad || !strings.Contains(text, want) || strings.Contains(text, "DOWNBEAT_") {
				t.Errorf("%s: %q", tool, text)
			}
		}
	}
	if r := d.requests(); len(r) > 0 {
		t.Errorf("sent %d requests", len(r))
	}
	tools, _ := mcpserver.Load([]byte(description))
	if _, err := tools.Server(mcpserver.Options{}); err == nil {
		t.Error("a server that can know no caller")
	}
}

// The machine that serves the tools is not the one that runs the job: nothing
// of it is sent.
func TestNothingOfThisMachine(t *testing.T) {
	t.Setenv("DOWNBEAT_API_KEY", "dbk_of_the_server")
	t.Setenv("DOWNBEAT_URL", "https://wrong.example.com")
	t.Setenv("DOWNBEAT_CHECK", "check of the server")
	t.Setenv("DOWNBEAT_PING_URL", "https://wrong.example.com/ping/x")
	d := &transport{}
	cs := connect(t, serve(t, mcpserver.Options{Key: fromContext, Transport: d, UserAgent: "hosted/1"}, true), "dbk_1")
	for _, event := range []string{"start", "success"} {
		if text, bad := call(cs, "report_run", map[string]any{"check": "job", "event": event, "message": "done"}); bad {
			t.Fatal(text)
		}
	}
	call(cs, "create_channel", map[string]any{"name": "x"})
	host, _ := os.Hostname()
	sent := d.requests()
	if len(sent) != 5 {
		t.Fatalf("sent %d requests", len(sent))
	}
	for _, r := range sent {
		body := ""
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			body = string(b)
		}
		all := fmt.Sprintln(r.Method, r.URL, r.Header, body)
		if strings.Contains(all, "server") || strings.Contains(all, "wrong") || host != "" && strings.Contains(all, host) {
			t.Errorf("sent %s", all)
		}
		if r.Header.Get("User-Agent") != "hosted/1" {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		for _, name := range slices.Collect(maps.Keys(r.Header)) {
			if !slices.Contains([]string{"Accept", "Authorization", "Content-Type", "User-Agent"}, name) {
				t.Errorf("%s: header %s", r.URL, name)
			}
		}
		want := "app.downbeat.sh"
		if strings.HasPrefix(r.URL.Path, "/ping/") {
			want = "ping.example.com"
			for name := range r.URL.Query() {
				if !slices.Contains([]string{"rid", "pid", "ago"}, name) {
					t.Errorf("a ping with %s", name)
				}
			}
		}
		if r.URL.Host != want {
			t.Errorf("sent to %s", r.URL)
		}
	}
}

// With Once, a ping that fails is not tried again.
func TestOnce(t *testing.T) {
	for once, want := range map[bool]int{true: 1, false: 2} {
		d := &transport{}
		pings := 0
		d.answer = func(r *http.Request) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			if !strings.HasPrefix(r.URL.Path, "/ping/") {
				fmt.Fprint(w, `{"checks": [{"name": "job", "ping_url": "https://ping.example.com/ping/x"}]}`)
			} else if pings++; pings == 1 {
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
			}
			return w
		}
		cs := connect(t, serve(t, mcpserver.Options{Key: fromContext, Transport: d, Once: once}, true), "dbk_1")
		text, bad := call(cs, "report_run", map[string]any{"check": "job", "event": "success"})
		if pings != want || bad != once || once && !strings.Contains(text, "503") {
			t.Errorf("once %v: %d pings, %s", once, pings, text)
		}
	}
}

func toolNames(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// A role sees the tools whose operations it may all use, and cannot call the
// others.
func TestAllowed(t *testing.T) {
	const reads = "get_check get_output list_checks list_events list_pings whoami"
	read := []string{"getMe", "listChecks", "getCheck", "listPings", "getPing", "listEvents"}
	for name, c := range map[string]struct {
		allowed []string
		want    string
		areas   string
		reports bool
	}{
		"viewer":          {append([]string{"listChannels", "getChannel"}, read...), "get_channel " + strings.Replace(reads, "list_checks", "list_channels list_checks", 1), "checks, channels", false},
		"no channels":     {read, reads, "checks", false},
		"only channels":   {[]string{"getMe", "listChannels"}, "list_channels whoami", "channels", false},
		"some pings":      {append([]string{"ping", "pingStart"}, read...), reads, "checks", false},
		"reports":         {append([]string{"ping", "pingStart", "pingFail", "pingExitCode", "pingLog"}, read...), strings.Replace(reads, "whoami", "report_run whoami", 1), "checks", true},
		"no name to read": {[]string{"getMe", "deleteChannel", "pauseCheck"}, "whoami", "", false},
		"no way to find":  {[]string{"getMe", "listPings", "getPing", "listChecks"}, "list_checks whoami", "checks", false},
		"a deleter":       {[]string{"getMe", "deleteChannel", "getChannel"}, "delete_channel get_channel whoami", "channels", false},
		"no listPings":    {[]string{"getMe", "listChecks", "getCheck", "getPing", "listEvents"}, "get_check list_checks list_events whoami", "checks", false},
		"nothing":         {nil, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			d := &transport{}
			cs := connect(t, serve(t, mcpserver.Options{Key: fromContext, Transport: d,
				Allowed: func(id string) bool { return slices.Contains(c.allowed, id) }}, true), "dbk_1")
			if got := toolNames(t, cs); got != c.want {
				t.Errorf("tools %s\nwant  %s", got, c.want)
			}
			if s := cs.InitializeResult().Instructions; !strings.HasSuffix(s, "offered: "+c.areas+".") || strings.Contains(s, "report_run") != c.reports {
				t.Errorf("instructions %s", s)
			}
			if text, bad := call(cs, "create_channel", map[string]any{"name": "x"}); !bad {
				t.Errorf("create_channel: %s", text)
			}
			if r := d.requests(); len(r) > 0 {
				t.Errorf("sent %d requests", len(r))
			}
		})
	}
	// It goes together with the other filters.
	cs := connect(t, serve(t, mcpserver.Options{Key: fromContext, ReadOnly: true, Only: []string{"channels"},
		Allowed: func(id string) bool { return id != "getChannel" }}, true), "dbk_1")
	if got := toolNames(t, cs); got != "list_channels whoami" {
		t.Errorf("tools %s", got)
	}
}

// A panic ends one call. The caller learns nothing about it, the importer does.
func TestPanic(t *testing.T) {
	for _, c := range []struct {
		name, tool, method, path string
		value                    any
	}{
		{"by hand", "whoami", "GET", "/api/v1/me", "secret of the server"},
		{"made", "list_channels", "GET", "/api/v1/channels", errors.New("secret of the server")},
		{"in the second request", "delete_channel", "DELETE", "/api/v1/channels/12", http.ErrAbortHandler},
		{"in a ping", "report_run", "POST", "/ping/dbk_1", "secret of the server"},
		{"in Key", "whoami", "", "", "secret of the server"},
		{"and the hook panics", "whoami", "GET", "/api/v1/me", "secret of the server"},
		{"without a hook", "whoami", "GET", "/api/v1/me", "secret of the server"},
	} {
		t.Run(c.name, func(t *testing.T) {
			armed := true
			d := &transport{before: func(r *http.Request, _ string) {
				if armed && r.Method == c.method && r.URL.Path == c.path {
					panic(c.value)
				}
			}}
			o := mcpserver.Options{Transport: d, Key: func(ctx context.Context, _ *mcp.CallToolRequest) (string, error) {
				if armed && c.path == "" {
					panic(c.value)
				}
				return callerOf(ctx), nil
			}}
			var heard []string
			if c.name != "without a hook" {
				o.Panicked = func(ctx context.Context, where string, value any, stack []byte) {
					heard = append(heard, where)
					if value != c.value || callerOf(ctx) != "dbk_1" || !strings.Contains(string(stack), "importer_test.go") {
						t.Errorf("%v in %q at %s", value, callerOf(ctx), stack)
					}
					if c.name == "and the hook panics" {
						panic("the hook")
					}
				}
			}
			cs := connect(t, serve(t, o, true), "dbk_1")
			args := map[string]map[string]any{"delete_channel": {"id": 12, "confirm_name": "of dbk_1"}, "report_run": {"check": "job", "event": "success"}}[c.tool]
			text, bad := call(cs, c.tool, args)
			if !bad || !strings.HasPrefix(text, "something went wrong inside Downbeat.") || strings.Contains(text, "secret") || strings.Contains(text, ".go") {
				t.Errorf("the caller got %q", text)
			}
			if o.Panicked != nil && !slices.Equal(heard, []string{c.tool}) {
				t.Errorf("heard of %v", heard)
			}
			armed = false
			if text, bad := call(cs, c.tool, args); bad {
				t.Errorf("the next call: %s", text)
			}
		})
	}
}

// Nothing exported has a type that another module cannot name.
func TestSurface(t *testing.T) {
	files, err := filepath.Glob("../../mcpserver/*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		if got := internalTypes(t, file, nil); len(got) > 0 {
			t.Errorf("%s exports %v", file, got)
		}
	}
	// The test itself sees what it should.
	for imports, want := range map[string][]string{
		`"example.com/internal/api"`:       {"api.Client"},
		`other "example.com/internal/api"`: {"other.Client"},
		`. "example.com/internal/api"`:     {"a dot import of example.com/internal/api"},
		`api "example.com/api"`:            nil,
	} {
		name := "api"
		if strings.HasPrefix(imports, "other") {
			name = "other"
		}
		src := "package p\nimport " + imports + "\ntype O struct { C *" + name + ".Client; c " + name + ".Hidden }\nfunc F() { " + name + ".Inside() }"
		if got := internalTypes(t, "p.go", src); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", imports, got, want)
		}
	}
}

// internalTypes lists what a file exports of internal packages.
func internalTypes(t *testing.T, file string, src any) (out []string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
	if err != nil {
		t.Fatal(err)
	}
	internal := map[string]bool{}
	for _, i := range f.Imports {
		p := strings.Trim(i.Path.Value, `"`)
		if !strings.Contains(p, "/internal/") {
			continue
		}
		name := path.Base(p)
		if i.Name != nil {
			name = i.Name.Name
		}
		if name == "." {
			out = append(out, "a dot import of "+p)
		}
		internal[name] = true
	}
	ast.FileExports(f)
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := s.X.(*ast.Ident); ok && internal[x.Name] {
				out = append(out, x.Name+"."+s.Sel.Name)
			}
		}
		_, body := n.(*ast.BlockStmt)
		return !body
	})
	return out
}

// The importer can hold its own description against the tools.
func TestMissing(t *testing.T) {
	tools, err := mcpserver.Load([]byte(description))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := tools.Missing(); err != nil || !slices.Contains(got, "create_check: the description has no operation createCheck") {
		t.Errorf("%v, %v", got, err)
	}
}

// One set of tools makes the servers for all roles, also at the same time.
func TestServersAtOnce(t *testing.T) {
	tools, err := mcpserver.Load([]byte(description))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			s, err := tools.Server(mcpserver.Options{Key: fromContext, ReadOnly: i%2 == 0, Only: []string{"channels"}})
			if err != nil {
				t.Error(err)
				return
			}
			srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true}))
			defer srv.Close()
			cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(),
				&mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer cs.Close()
			res, err := cs.ListTools(t.Context(), nil)
			if want := 5 - 2*((i+1)%2); err != nil || len(res.Tools) != want {
				t.Errorf("server %d: %v, %v, want %d tools", i, res, err, want)
			}
		})
	}
	wg.Wait()
}

// A redirect is an error, not another request.
func TestRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, c := range []struct {
			tool, redirected string
			args             map[string]any
			requests         int
		}{
			{"whoami", "/api/v1/me", nil, 1},
			{"create_channel", "/api/v1/channels", map[string]any{"name": "x"}, 1},
			{"delete_channel", "/api/v1/channels/12", map[string]any{"id": 12, "confirm_name": "x"}, 1},
			{"report_run", "/ping/x", map[string]any{"check": "job", "event": "success"}, 2},
		} {
			d := &transport{answer: func(r *http.Request) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				if r.URL.Path == c.redirected {
					http.Redirect(w, r, "http://sub.app.downbeat.sh"+r.URL.Path+"/", status)
				} else {
					fmt.Fprint(w, `{"checks": [{"name": "job", "ping_url": "https://ping.example.com/ping/x"}]}`)
				}
				return w
			}}
			cs := connect(t, serve(t, mcpserver.Options{Key: fromContext, Transport: d}, true), "dbk_1")
			text, bad := call(cs, c.tool, c.args)
			if !bad || !strings.Contains(text, "this address redirects") || !strings.Contains(text, fmt.Sprint(status)) {
				t.Errorf("%s, %d: %s", c.tool, status, text)
			}
			if r := d.requests(); len(r) != c.requests {
				t.Errorf("%s, %d: sent %d requests, the last to %s", c.tool, status, len(r), r[len(r)-1].URL)
			}
		}
	}
}

func TestUnknownArea(t *testing.T) {
	tools, err := mcpserver.Load([]byte(description))
	if err != nil {
		t.Fatal(err)
	}
	for _, only := range [][]string{{"chanels"}, {"checks", ""}, {"Checks"}} {
		if _, err := tools.Server(mcpserver.Options{Key: fromContext, Only: only}); err == nil || !strings.Contains(err.Error(), "use one or more of checks, channels") {
			t.Errorf("%q: %v", only, err)
		}
	}
}

// What a client gets over HTTP from a shared server, by both kinds of protocol,
// and that the other kind of server is as the SDK makes it.
func TestShared(t *testing.T) {
	post := func(address, method, version, params string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		meta := ""
		if version == "2026-07-28" {
			meta = `"_meta": {"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": {"name": "t", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": {}}`
			if params != "" {
				meta += ", "
			}
		}
		r, _ := http.NewRequestWithContext(ctx, "POST", address, strings.NewReader(`{"jsonrpc": "2.0", "id": 1, "method": "`+method+`", "params": {`+meta+params+`}}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Mcp-Protocol-Version", version)
		r.Header.Set("Mcp-Method", method)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return string(b) + " and still open"
		}
		return string(b)
	}
	for _, shared := range []bool{true, false} {
		address := serve(t, mcpserver.Options{Key: fromContext, Shared: shared}, true)
		old := post(address, "initialize", "2025-06-18", `"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "t", "version": "1"}`)
		now := post(address, "server/discover", "2026-07-28", "")
		for _, got := range []string{old, now} {
			if !strings.Contains(got, `"tools":{`) || strings.Contains(got, `"listChanged":true`) == shared {
				t.Errorf("shared %v: %s", shared, got)
			}
		}
		for _, got := range []string{now, post(address, "tools/list", "2026-07-28", "")} {
			if strings.Contains(got, `"cacheScope":"private"`) != shared || strings.Contains(got, `"cacheScope":"public"`) == shared {
				t.Errorf("shared %v: %s", shared, got)
			}
		}
		if !shared {
			continue // this one would hold on
		}
		got := post(address, "subscriptions/listen", "2026-07-28", `"notifications": {"toolsListChanged": true}`)
		if strings.Contains(got, "still open") || !strings.Contains(got, `"result"`) {
			t.Errorf("subscriptions/listen: %s", got)
		}
	}
}
