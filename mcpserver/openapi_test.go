package mcpserver_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/downbeat-hq/cli/internal/fake"
	"github.com/downbeat-hq/cli/internal/openapi"
	"github.com/downbeat-hq/cli/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tests read the description on their own, so that they do not share a
// mistake with the code that makes the tools.
type doc struct {
	Paths map[string]map[string]struct {
		ID         string `json:"operationId"`
		Summary    string
		Tags       []string
		Parameters []struct {
			Name, In string
			Example  any
			Schema   schema
		}
		RequestBody struct {
			Content map[string]struct{ Schema schema }
		}
		Responses map[string]struct {
			Content map[string]struct {
				Schema  schema
				Example any
			}
		}
	}
	Components struct{ Schemas map[string]schema }
}

type schema struct {
	Ref         string `json:"$ref"`
	Type        any
	Format      string
	Description string
	Properties  map[string]schema
	Enum        []string
	Items       *schema
	Examples    []any
}

func embedded(t *testing.T) (doc, []byte) {
	t.Helper()
	return parse(t, openapi.JSON), openapi.JSON
}

// everyDescription runs a test on the embedded description, and on one with
// the operations of testdata/more.json too: the API can grow like that without
// a change here.
func everyDescription(t *testing.T, test func(t *testing.T, d doc, b []byte)) {
	d, b := embedded(t)
	t.Run("embedded", func(t *testing.T) { test(t, d, b) })
	t.Run("more", func(t *testing.T) {
		var whole, more map[string]any
		extra, err := os.ReadFile("testdata/more.json")
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(json.Unmarshal(b, &whole), json.Unmarshal(extra, &more)); err != nil {
			t.Fatal(err)
		}
		var merge func(into, from map[string]any)
		merge = func(into, from map[string]any) {
			for k, v := range from {
				if old, ok := into[k].(map[string]any); ok && k != "get" && k != "post" && k != "delete" {
					merge(old, v.(map[string]any))
				} else {
					into[k] = v
				}
			}
		}
		merge(whole, more)
		b, _ := json.Marshal(whole)
		test(t, parse(t, b), b)
	})
}

func parse(t *testing.T, b []byte) doc {
	t.Helper()
	var d doc
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d doc) deref(s schema) schema {
	if s.Ref != "" {
		return d.Components.Schemas[strings.TrimPrefix(s.Ref, "#/components/schemas/")]
	}
	return s
}

// example is a value for s with every field there is.
func (d doc) example(s schema) any {
	if len(s.Examples) > 0 {
		return s.Examples[0]
	}
	s = d.deref(s)
	switch {
	case s.Items != nil:
		return []any{d.example(*s.Items)}
	case len(s.Enum) > 0:
		return s.Enum[0]
	case s.Format == "date-time":
		return "2027-01-10T02:00:00Z"
	case s.Type == "string":
		return "text"
	case s.Type == "integer", s.Type == "number":
		return 7.0
	case s.Type == "boolean":
		return true
	}
	out := map[string]any{}
	for name, p := range s.Properties {
		out[name] = d.example(p)
	}
	return out
}

func snake(id string) string {
	id = regexp.MustCompile(`([a-z0-9])([A-Z])`).ReplaceAllString(id, "${1}_$2")
	id = regexp.MustCompile(`([A-Z])([A-Z][a-z])`).ReplaceAllString(id, "${1}_$2")
	return strings.ToLower(id)
}

// byHand are the tools for checks in server.go: those that read, and the rest.
var (
	byHandRead   = []string{"list_checks", "get_check", "list_pings", "get_output", "list_events"}
	byHandChange = []string{"create_check", "update_check", "pause_check", "resume_check", "delete_check", "report_run"}
)

// made lists the tools that the operations with these tags become, and whoami.
func (d doc) made(readOnly bool, tags ...string) []string {
	out := []string{"whoami"}
	for _, methods := range d.Paths {
		for method, op := range methods {
			_, leftOut := mcpserver.LeftOut()[op.ID]
			if !leftOut && slices.Contains(tags, op.Tags[0]) && (method == "get" || !readOnly) {
				out = append(out, snake(op.ID))
			}
		}
	}
	slices.Sort(out)
	return out
}

// has checks that a server offers some tools and none of some others.
func has(t *testing.T, got, want, not []string) {
	t.Helper()
	for _, name := range want {
		if !slices.Contains(got, name) {
			t.Errorf("no %s in %v", name, got)
		}
	}
	for _, name := range not {
		if slices.Contains(got, name) {
			t.Errorf("%s in %v", name, got)
		}
	}
}

func connectTo(t *testing.T, s *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// describedFake starts a fake for a description, and a server with its tools.
func describedFake(t *testing.T, description []byte, o mcpserver.Options) (*fake.Described, *mcp.ClientSession) {
	t.Helper()
	f, err := fake.NewDescribed(description)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	o.BaseURL = f.URL
	return f, connectTo(t, server(t, description, o))
}

// offered starts a server that can reach nothing, to look at its tools.
func offered(t *testing.T, description []byte, o mcpserver.Options) *mcp.ClientSession {
	t.Helper()
	return connectTo(t, server(t, description, o))
}

// server builds a server whose callers all have the fake's key, unless o says
// otherwise.
func server(t *testing.T, description []byte, o mcpserver.Options) *mcp.Server {
	t.Helper()
	if o.Key == nil && o.Transport == nil {
		o.Key = func(context.Context, *mcp.CallToolRequest) (string, error) { return fake.Key, nil }
	}
	s, err := load(t, description).Server(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func load(t *testing.T, description []byte) *mcpserver.Tools {
	t.Helper()
	all, err := mcpserver.Load(description)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func tools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		out[tl.Name] = tl
	}
	return out
}

// inputs returns the properties of a tool's input schema.
func inputs(t *testing.T, tl *mcp.Tool) map[string]struct{ Description string } {
	t.Helper()
	b, _ := json.Marshal(tl.InputSchema)
	var s struct {
		Properties map[string]struct{ Description string }
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s.Properties
}

// Every operation is a tool, or the table in openapi.go says why not.
func TestEveryOperationHasATool(t *testing.T) { everyDescription(t, testEveryOperationHasATool) }

func testEveryOperationHasATool(t *testing.T, d doc, b []byte) {
	cs := offered(t, b, mcpserver.Options{})
	all, leftOut := tools(t, cs), mcpserver.LeftOut()
	ids := map[string]bool{}
	for path, methods := range d.Paths {
		for method, op := range methods {
			ids[op.ID] = true
			tool, out := leftOut[op.ID]
			if !out {
				tool = snake(op.ID)
			}
			if tool != "" && all[tool] == nil {
				t.Errorf("%s %s (%s) has no tool %s and is not in leftOut", method, path, op.ID, tool)
			}
		}
	}
	for id := range leftOut {
		if !ids[id] {
			t.Errorf("leftOut names %s, which is no operation any more", id)
		}
	}
	if all["sync_cluster"] != nil {
		t.Error("an agent could sync a cluster, which deletes the checks of CronJobs it leaves out")
	}
	if want := len(ids) - len(leftOut) + 12; len(all) != want {
		t.Errorf("%d tools, want %d", len(all), want)
	}
}

// Each tool sends what the description asks for and returns the answer. The
// fake refuses a request that does not fit the description.
func TestCallEveryTool(t *testing.T) { everyDescription(t, testCallEveryTool) }

func testCallEveryTool(t *testing.T, d doc, b []byte) {
	f, cs := describedFake(t, b, mcpserver.Options{})
	all := tools(t, cs)
	for path, methods := range d.Paths {
		for method, op := range methods {
			if _, out := mcpserver.LeftOut()[op.ID]; out {
				continue
			}
			t.Run(op.ID, func(t *testing.T) {
				f.Requests()
				args := map[string]any{}
				want := fake.Request{Operation: op.ID, Path: path, Query: url.Values{}}
				for _, p := range op.Parameters {
					v := p.Example
					if n, err := strconv.Atoi(fmt.Sprint(v)); err == nil && p.Schema.Type == "integer" {
						v = n
					} else if v == nil {
						v = d.example(p.Schema)
					}
					args[p.Name] = v
					if p.In == "path" {
						want.Path = strings.Replace(want.Path, "{"+p.Name+"}", fmt.Sprint(v), 1)
					} else if list, ok := v.([]any); ok {
						want.Query.Add(p.Name, fmt.Sprint(list[0]))
					} else {
						want.Query.Add(p.Name, fmt.Sprint(v))
					}
				}
				if c, ok := op.RequestBody.Content["application/json"]; ok {
					want.Body = d.example(c.Schema)
					params := maps.Clone(args)
					for name, v := range want.Body.(map[string]any) {
						if _, taken := params[name]; taken || name == "confirm_name" {
							name = "body_" + name
						}
						args[name] = v
					}
				}
				var name string
				tool := all[snake(op.ID)]
				_, confirms := inputs(t, tool)["confirm_name"]
				if confirms != *cmp.Or(tool.Annotations.DestructiveHint, new(bool)) || method == "delete" && !confirms {
					t.Errorf("confirm_name: %v, hints %+v", confirms, tool.Annotations)
				}
				if confirms {
					if !strings.Contains(tool.Description, "Ask the user") {
						t.Errorf("no warning: %+v %s", tool.Annotations, tool.Description)
					}
					args["confirm_name"] = "something else"
					msg := call(t, cs, tool.Name, args, true, nil)
					for _, r := range f.Requests() {
						if r.Operation == op.ID {
							t.Fatal("deleted with the wrong name")
						}
					}
					m := regexp.MustCompile(`must be "(.+)" exactly`).FindStringSubmatch(msg)
					if m == nil {
						t.Fatalf("message %q", msg)
					}
					name = m[1]
					args["confirm_name"] = name
				}
				var got any
				call(t, cs, tool.Name, args, false, &got)
				r := f.Requests()
				for i := range r {
					r[i].Raw = ""
				}
				if len(r) == 0 || !reflect.DeepEqual(r[len(r)-1], want) {
					t.Fatalf("sent %+v\nwant %+v", r, want)
				}
				for status, answer := range op.Responses {
					if status[0] != '2' {
						continue
					}
					if c, ok := answer.Content["application/json"]; ok && !reflect.DeepEqual(got, c.Example) {
						t.Errorf("answer %v\nwant %v", got, c.Example)
					} else if !ok {
						done := got.(map[string]any)
						if done["done"] != op.Summary || confirms && !slices.Contains(slices.Collect(maps.Values(done)), any(name)) {
							t.Errorf("answer %v", got)
						}
					}
				}
			})
		}
	}
}

// What is deleted is known by its own name, title or email, or by the name of
// what it belongs to.
func TestConfirmName(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	for _, c := range []struct {
		tool, name string
		args       map[string]any
	}{
		{"delete_channel", "PagerDuty bridge", map[string]any{"id": 12}},
		{"delete_status_page", "Acme scheduled jobs", map[string]any{"id": "sp_2b7e4c91d05f3a68"}},
		{"remove_member", "sam@example.com", map[string]any{"id": "mem_6b1f0c93d2e84a57"}},
		{"revoke_key", "github actions", map[string]any{"id": "sa_3f9c1a7e5b2d4c86", "key": "key_8e1b4d2c9a7f3e65"}},
	} {
		if msg := call(t, cs, c.tool, c.args, true, nil); !strings.Contains(msg, "confirm_name") {
			t.Errorf("%s without confirm_name: %s", c.tool, msg)
		}
		c.args["confirm_name"] = strings.ToUpper(c.name)
		if msg := call(t, cs, c.tool, c.args, true, nil); !strings.Contains(msg, strconv.Quote(c.name)) {
			t.Errorf("%s: %s", c.tool, msg)
		}
	}
	for _, r := range f.Requests() {
		if !strings.HasPrefix(r.Operation, "get") && !strings.HasPrefix(r.Operation, "list") {
			t.Errorf("sent %+v", r)
		}
	}
}

// Nothing is deleted unless the name was read and confirmed.
func TestConfirmNameUnread(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	refused := func(what, tool string, id any, name, want string) {
		t.Helper()
		if msg := call(t, cs, tool, map[string]any{"id": id, "confirm_name": name}, true, nil); !strings.Contains(msg, want) {
			t.Errorf("%s: %q", what, msg)
		}
		for _, r := range f.Requests() {
			if r.Operation != "getChannel" && r.Operation != "listInvites" {
				t.Errorf("%s: sent %+v", what, r)
			}
		}
	}
	refused("empty confirm_name", "delete_channel", 12, "", `must be "PagerDuty bridge" exactly`)
	refused("not in the list", "cancel_invite", "inv_0", "sam@example.com", "nothing with the id inv_0")
	f.Answer("getChannel", 200, map[string]any{"id": 12, "name": ""})
	refused("empty name", "delete_channel", 12, "", "no name to confirm")
	f.Answer("getChannel", 200, map[string]any{"id": 12})
	refused("no name", "delete_channel", 12, "", "no name to confirm")
	f.Answer("getChannel", 200, []int{})
	refused("no object", "delete_channel", 12, "", "reading the name to confirm")
	f.Refuse("getChannel", 500, "try again")
	refused("failed read", "delete_channel", 12, "PagerDuty bridge", "try again (HTTP 500)")
	f.Answer("listInvites", 200, map[string]any{"invites": nil})
	refused("empty list", "cancel_invite", "inv_0d7c5e21a94b3f86", "", "nothing with the id")
	f.Refuse("listInvites", 403, "this needs the admin role")
	refused("no role to read", "cancel_invite", "inv_0d7c5e21a94b3f86", "sam@example.com", "HTTP 403")
}

// An id cannot lead to another address, not even through a proxy that undoes
// escapes.
func TestIDs(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	for _, id := range []string{"", ".", "..", "/", "a/b", "../service-accounts/sa_1", `..\members`, "..%2Fmembers", "x?a=1", "x#"} {
		if msg := call(t, cs, "get_cluster", map[string]any{"id": id}, true, nil); !strings.Contains(msg, "must be an id") {
			t.Errorf("%q: %s", id, msg)
		}
	}
	if r := f.Requests(); len(r) > 0 {
		t.Errorf("sent %+v", r)
	}
	call(t, cs, "get_cluster", map[string]any{"id": "a b&c"}, false, nil)
	if r := f.Requests(); len(r) != 1 || r[0].Operation != "getCluster" || r[0].Path != "/api/v1/clusters/a%20b&c" {
		t.Errorf("sent %+v", r)
	}
}

// 12.0 and 1e1 are integers in a JSON schema, but not for the API. The MCP
// library writes them as 12 and 10, and keeps long numbers exact.
func TestWholeNumbers(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	call(t, cs, "get_channel", map[string]any{"id": json.RawMessage("12.0")}, false, nil)
	call(t, cs, "get_channel", map[string]any{"id": json.RawMessage("9007199254740993")}, false, nil)
	call(t, cs, "list_audit_log", map[string]any{"limit": json.RawMessage("1e1"), "before": json.RawMessage("9007199254740993.0")}, false, nil)
	r := f.Requests()
	if len(r) != 3 || r[0].Path != "/api/v1/channels/12" || r[1].Path != "/api/v1/channels/9007199254740993" || r[2].Query.Encode() != "before=9007199254740993&limit=10" {
		t.Errorf("sent %+v", r)
	}
}

// A change sends what is given and nothing else, also when that is nothing.
func TestChangeOnlyWhatIsGiven(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	check := "4f1c9e2ab7d34c0e9a51f3b8c2d6e7a0"
	for _, c := range []struct {
		tool string
		id   any
		args map[string]any
		want string
	}{
		{"update_channel", 12, map[string]any{"name": "x"}, `{"name":"x"}`},
		{"update_channel", 12, map[string]any{"include_run_details": false}, `{"include_run_details":false}`},
		{"update_status_page", "sp_1", map[string]any{"description": ""}, `{"description":""}`},
		{"update_status_page", "sp_1", map[string]any{"checks": []any{}}, `{"checks":[]}`},
		{"update_maintenance_window", "mw_1", map[string]any{"all_checks": false, "check_ids": []any{}}, `{"all_checks":false,"check_ids":[]}`},
		{"update_check", check, map[string]any{"name": "x"}, `{"name":"x"}`},
		{"update_check", check, map[string]any{"grace_seconds": 0}, `{"grace_seconds":0}`},
		{"update_check", check, map[string]any{"alert_emails": []any{}, "channel_ids": []any{}}, `{"alert_emails":[],"channel_ids":[]}`},
		{"update_check", check, map[string]any{"email_keywords": map[string]any{}}, `{"email_keywords":{"success":[],"fail":[],"start":[]}}`},
		{"update_check", check, map[string]any{"email_keywords": map[string]any{"fail": []string{"ERROR"}}}, `{"email_keywords":{"success":[],"fail":["ERROR"],"start":[]}}`},
	} {
		c.args["id"] = c.id
		if c.tool == "update_check" {
			delete(c.args, "id")
			c.args["check"] = c.id
		}
		f.Requests()
		call(t, cs, c.tool, c.args, false, nil)
		if r := f.Requests(); r[len(r)-1].Raw != c.want {
			t.Errorf("%s sent %s, want %s", c.tool, r[len(r)-1].Raw, c.want)
		}
	}
	call(t, cs, "create_check", map[string]any{"name": "x", "cron": "@daily", "email_keywords": map[string]any{"fail": []string{"ERROR"}}}, false, nil)
	if r := f.Requests(); r[0].Raw != `{"name":"x","cron":"@daily","email_keywords":{"success":[],"fail":["ERROR"],"start":[]}}` {
		t.Errorf("sent %s", r[0].Raw)
	}
}

// Only a person changes billing. This holds for the description as it is, and
// for one that offers more.
func TestBillingIsReadOnly(t *testing.T) {
	var paths []string
	add := func(method, path, id, tag string) {
		n := len(paths)
		paths = append(paths, fmt.Sprintf(`"/api/v1/x%d%s": {%q: {"operationId": %q, "summary": "s", "tags": [%q]}}`, n, path, method, id, tag))
	}
	add("get", "/billing", "getBilling", "Billing")
	for _, word := range []string{"billing", "Bills", "subscriptions", "PROMO", "promotion", "redeem", "checkout", "payments", "Paddle", "upgrade", "upgrading",
		"downgrade", "coupon", "vouchers", "invoice", "Invoicing", "refund", "credits", "plan", "Plans", "card"} {
		add("post", "/"+word, "doIt", "Account")
		add("put", "", "start"+strings.ToUpper(word[:1])+word[1:], "Account")
		add("patch", "", "change", word)
	}
	// None of these is about money.
	for _, id := range []string{"createInvite", "setCredentials", "explainRun", "discardDraft"} {
		add("post", "", id, "Account")
	}
	cs := offered(t, []byte(`{"paths": {`+strings.Join(paths, ",")+`}}`), mcpserver.Options{})
	if got := toolNames(t, cs); len(got) != 17 {
		t.Errorf("tools %v", got)
	} else {
		has(t, got, []string{"get_billing", "create_invite", "set_credentials", "explain_run", "discard_draft"}, nil)
	}

	everyDescription(t, func(t *testing.T, d doc, b []byte) {
		all := tools(t, offered(t, b, mcpserver.Options{}))
		for path, methods := range d.Paths {
			for method, op := range methods {
				about := strings.ToLower(strings.ReplaceAll(snake(op.ID), "_", " ") + " " + path + " " + strings.Join(op.Tags, " "))
				if word := mcpserver.Money.FindString(about); word != "" && method != "get" {
					t.Errorf("%s %s (%s) has %q in it. If it changes billing, name it in leftOut and here; if not, make money in openapi.go match less", method, path, op.ID, word)
				}
			}
		}
		for name, tl := range all {
			if mcpserver.Money.MatchString(strings.ReplaceAll(name, "_", " ")) && !tl.Annotations.ReadOnlyHint {
				t.Errorf("%s changes billing", name)
			}
		}
	})
}

// What the API may grow next, without a change here.
func TestNewOperations(t *testing.T) {
	description := `{"tags": [{"name": "People"}, {"name": "Log drains"}], "paths": {
		"/api/v1/invites/{id}/resend": {"post": {"operationId": "resendInvite", "summary": "Send an invite again", "tags": ["People"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "string"}}], "responses": {"204": {}}}},
		"/api/v1/channels/{id}/test": {"post": {"operationId": "testChannel", "summary": "Send a test alert", "tags": ["Alert channels"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "integer"}}], "responses": {"204": {}}}},
		"/api/v1/checks/{id}/test-ping": {"post": {"operationId": "sendTestPing", "summary": "Send a test ping", "tags": ["Checks"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "string"}}], "responses": {"204": {}}}},
		"/api/v1/clusters/{id}": {"get": {"operationId": "getCluster", "summary": "Get a cluster", "tags": ["Kubernetes"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "string"}}],
			"responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Cluster"}, "example": {"name": "prod-eu", "agents": [{"id": "ag_1"}]}}}}}}},
		"/api/v1/clusters/{id}/agents/{agent}/forget": {"post": {"operationId": "forgetAgent", "summary": "Forget an agent", "tags": ["Kubernetes"],
			"parameters": [{"name": "id", "in": "path", "schema": {"type": "string"}}, {"name": "agent", "in": "path", "schema": {"type": "string"}}],
			"responses": {"204": {}}}},
		"/api/v1/log-drains/{name}": {"put": {"operationId": "setAPILogDrain", "summary": "Set a drain", "tags": ["Log drains"],
			"parameters": [{"name": "name", "in": "path", "schema": {"type": "string"}}, {"name": "tag", "in": "query", "schema": {"type": "array", "items": {"type": "string"}}}],
			"requestBody": {"required": true, "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Drain"}}}},
			"responses": {"200": {"content": {"application/json": {"example": [1, 2]}}}}}}},
		"components": {"schemas": {
			"Cluster": {"type": "object", "properties": {"name": {"type": "string"}, "agents": {"type": "array", "items": {"$ref": "#/components/schemas/Agent"}}}},
			"Agent": {"type": "object", "properties": {"id": {"type": "string"}}},
			"Drain": {"type": "object", "required": ["name"], "properties": {
				"name": {"type": "string", "maxLength": 9, "examples": ["x"]},
				"example": {"type": "string", "description": "A field, not an example."},
				"big": {"type": "integer", "format": "int64"},
				"small": {"type": "string", "description": "int64", "default": "x"},
				"next": {"$ref": "#/components/schemas/Drain", "description": "The one after it."}}}}}}`
	f, cs := describedFake(t, []byte(description), mcpserver.Options{})
	all := tools(t, cs)
	for name, want := range map[string]bool{"resend_invite": true, "test_channel": true, "send_test_ping": false, "set_api_log_drain": false, "forget_agent": false} {
		if tl := all[name]; tl == nil {
			t.Fatalf("no tool %s", name)
		} else if *tl.Annotations.OpenWorldHint != want || tl.Annotations.ReadOnlyHint || *tl.Annotations.DestructiveHint != (name == "forget_agent") {
			t.Errorf("%s: %+v", name, tl.Annotations)
		}
	}
	if s := cs.InitializeResult().Instructions; !strings.Contains(s, "log-drains") {
		t.Errorf("instructions %s", s)
	}
	b, _ := json.Marshal(all["set_api_log_drain"].InputSchema)
	for _, want := range []string{`"name":{"type":"string"}`, `"body_name":{"maxLength":9,"type":"string"}`, `"example":{"description":"A field, not an example."`,
		`"big":{"type":"integer"}`, `"small":{"description":"int64","type":"string"}`, `"next":{"description":"The one after it."}`, `"required":["name","body_name"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
	// A list in the query, a field with the path's name, a number too big for
	// a float, and an answer that is no object.
	var out struct{ Result []int }
	call(t, cs, "set_api_log_drain", map[string]any{"name": "a b", "body_name": "new", "tag": []string{"x", "y"}, "big": json.RawMessage("9007199254740993"), "next": map[string]any{"name": "", "big": json.RawMessage("2e3")}}, false, &out)
	r := f.Requests()
	if len(r) != 1 || r[0].Path != "/api/v1/log-drains/a%20b" || r[0].Query.Encode() != "tag=x&tag=y" || r[0].Raw != `{"big":9007199254740993,"name":"new","next":{"big":2000,"name":""}}` || len(out.Result) != 2 {
		t.Errorf("sent %+v, got %+v", r, out)
	}
	call(t, cs, "set_api_log_drain", map[string]any{"name": "a", "body_name": "", "big": 0, "small": ""}, false, nil)
	if r := f.Requests(); r[0].Raw != `{"big":0,"name":"","small":""}` {
		t.Errorf("sent %s", r[0].Raw)
	}
	if b, _ := json.Marshal(all["whoami"].InputSchema); strings.Contains(string(b), "required") {
		t.Errorf("whoami: %s", b)
	}
	// An agent has no name: its cluster's confirms.
	args := map[string]any{"id": "cl_1", "agent": "ag_1", "confirm_name": "ag_1"}
	call(t, cs, "forget_agent", args, true, nil)
	args["confirm_name"] = "prod-eu"
	call(t, cs, "forget_agent", args, false, nil)

	// Something there is no rule for stops the tests, not a user's agent.
	op := func(method, path, more string) string {
		return fmt.Sprintf(`{%q: {%q: {"operationId": "doThing", "summary": "s", "tags": ["T"], %s}}}`, path, method, more)
	}
	id := `{"name": "id", "in": "path", "schema": {}}`
	for _, c := range [][2]string{
		{"not under /api/", op("get", "/metrics", `"parameters": []`)},
		{"not under /api/", op("get", "/api/v1/things", `"servers": [{"url": "https://other.example.com"}]`)},
		{"no rule for its method", op("head", "/api/v1/things", `"parameters": []`)},
		{"answers with text/csv", op("get", "/api/v1/things", `"responses": {"200": {"content": {"application/json": {}, "text/csv": {}}}}`)},
		{"its path has", op("get", "/api/v1/things/{id}", `"parameters": []`)},
		{"its path has", op("get", "/api/v1/things", `"parameters": [`+id+`]`)},
		{"its path has", op("get", "/api/v1/things/{id}.json", `"parameters": [`+id+`]`)},
		{"its path has", op("get", "/api/v1/things/{id}/{id}", `"parameters": [`+id+`]`)},
		{"would be called id", op("get", "/api/v1/things/{id}", `"parameters": [`+id+`, {"name": "id", "in": "query"}]`)},
		{"would be called body_id", op("post", "/api/v1/things/{id}", `"parameters": [`+id+`],
			"requestBody": {"content": {"application/json": {"schema": {"properties": {"id": {}, "body_id": {}}}}}}`)},
		// The things in the list cannot be told apart.
		{"no operation tells the name", `{"/api/v1/things": {"get": {"operationId": "listThings", "summary": "s", "tags": ["T"], "responses": {"200": {"content": {"application/json":
			{"schema": {"properties": {"things": {"items": {"properties": {"name": {}}}}}}}}}}}},
			"/api/v1/things/{id}": {"delete": {"operationId": "deleteThing", "summary": "s", "tags": ["T"], "parameters": [` + id + `]}}}`},
	} {
		if _, err := mcpserver.Load([]byte(`{"paths": ` + c[1] + `}`)); err == nil || !strings.Contains(err.Error(), c[0]) {
			t.Errorf("want %q, got %v", c[0], err)
		}
	}
	for what, paths := range map[string]string{
		"no operation tells the name": `{"/api/v1/things/{id}": {"delete": {"operationId": "deleteThing", "summary": "s", "tags": ["T"], "parameters": [` + id + `]}}}`,
		"not in the path":             `{"/api/v1/things": {"get": {"operationId": "listThings", "summary": "s", "tags": ["T"], "parameters": [{"name": "X", "in": "header"}]}}}`,
		"already":                     `{"/api/v1/things": {"get": {"operationId": "getOutput", "summary": "s", "tags": ["T"]}}}`,
		"not a JSON object":           `{"/api/v1/things": {"post": {"operationId": "upload", "summary": "s", "tags": ["T"], "requestBody": {"content": {"text/plain": {}}}}}}`,
		"needs an operationId":        `{"/api/v1/things": {"get": {"summary": "s", "tags": ["T"]}}}`,
	} {
		if _, err := mcpserver.Load([]byte(`{"paths": ` + paths + `}`)); err == nil || !strings.Contains(err.Error(), what) {
			t.Errorf("want %q, got %v", what, err)
		}
	}
}

func TestToolErrors(t *testing.T) {
	_, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	f.Refuse("createInvite", 403, "this needs the admin role; you have editor")
	f.Refuse("createMaintenanceWindow", 422, "ends_at must be after starts_at")
	if msg := call(t, cs, "create_invite", map[string]any{"email": "sam@example.com"}, true, nil); msg != "this needs the admin role; you have editor (HTTP 403)" {
		t.Errorf("403: %q", msg)
	}
	window := map[string]any{"name": "w", "starts_at": "2027-01-10T04:00:00Z", "ends_at": "2027-01-10T02:00:00Z", "all_checks": true}
	if msg := call(t, cs, "create_maintenance_window", window, true, nil); msg != "ends_at must be after starts_at (HTTP 422)" {
		t.Errorf("422: %q", msg)
	}
	f.Requests()
	// What does not fit the tool's input is not sent.
	for _, args := range []map[string]any{{}, {"email": "sam@example.com", "role": "owner"}, {"email": "sam@example.com", "rolle": "viewer"}} {
		call(t, cs, "create_invite", args, true, nil)
	}
	if r := f.Requests(); len(r) > 0 {
		t.Errorf("sent %+v", r)
	}
}

func TestHintsAndSecrets(t *testing.T) { everyDescription(t, testHintsAndSecrets) }

func testHintsAndSecrets(t *testing.T, _ doc, b []byte) {
	cs := offered(t, b, mcpserver.Options{})
	all := tools(t, cs)
	for name, secret := range map[string]string{"create_key": "secret", "create_channel": "signing_secret"} {
		if !strings.Contains(all[name].Description, "The secret in the answer ("+secret+") is shown only this once") {
			t.Errorf("%s: %s", name, all[name].Description)
		}
	}
	for name, tl := range all {
		if (tl.Annotations.ReadOnlyHint || tl.Annotations.IdempotentHint) && strings.Contains(tl.Description, "The secret in the answer") {
			t.Errorf("%s has no secret: %s", name, tl.Description)
		}
		if a := tl.Annotations; a.OpenWorldHint == nil || !a.ReadOnlyHint && a.DestructiveHint == nil {
			t.Errorf("%s leaves hints out: %+v", name, a)
		}
		if s, _ := json.Marshal(tl.InputSchema); strings.Contains(string(s), "$ref") {
			t.Errorf("%s: a $ref in its input: %s", name, s)
		}
	}
	if !*all["create_invite"].Annotations.OpenWorldHint || *all["end_maintenance_window"].Annotations.DestructiveHint || *all["update_member"].Annotations.DestructiveHint {
		t.Error("wrong hints")
	}
}

func TestReadOnlyAndOnly(t *testing.T) { everyDescription(t, testReadOnlyAndOnly) }

func testReadOnlyAndOnly(t *testing.T, d doc, b []byte) {
	f, cs := describedFake(t, b, mcpserver.Options{ReadOnly: true})
	all := tools(t, cs)
	for name, tl := range all {
		if !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s changes something", name)
		}
	}
	// By the methods in the description, whatever the hints say.
	var reads, changes []string
	for _, methods := range d.Paths {
		for method, op := range methods {
			if _, out := mcpserver.LeftOut()[op.ID]; out {
				continue
			} else if method == "get" {
				reads = append(reads, snake(op.ID))
			} else {
				changes = append(changes, snake(op.ID))
			}
		}
	}
	got := toolNames(t, cs)
	has(t, got, append(reads, byHandRead...), append(changes, byHandChange...))
	if want := len(reads) + len(byHandRead) + 1; len(got) != want {
		t.Errorf("%d tools, want %d", len(got), want)
	}
	// What is left out cannot be called either.
	for _, name := range append(changes, byHandChange...) {
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}}); err == nil {
			t.Errorf("%s answered", name)
		}
	}
	if r := f.Requests(); len(r) > 0 {
		t.Errorf("sent %+v", r)
	}

	cs = offered(t, b, mcpserver.Options{Only: []string{"status-pages", "billing"}})
	if got, want := toolNames(t, cs), d.made(false, "Status pages", "Billing"); !slices.Equal(got, want) {
		t.Errorf("tools %v, want %v", got, want)
	}
	if s := cs.InitializeResult().Instructions; strings.Contains(s, "report_run") || !strings.HasSuffix(s, "offered: status-pages, billing.") {
		t.Errorf("instructions %s", s)
	}
	// The list is the same each time, so that clients can cache it.
	first, _ := json.Marshal(tools(t, offered(t, b, mcpserver.Options{})))
	for range 5 {
		if again, _ := json.Marshal(tools(t, offered(t, b, mcpserver.Options{}))); string(again) != string(first) {
			t.Fatal("the tools change from start to start")
		}
	}
	cs = offered(t, b, mcpserver.Options{Only: []string{"channels"}, ReadOnly: true})
	if got, want := toolNames(t, cs), d.made(true, "Alert channels"); !slices.Equal(got, want) {
		t.Errorf("tools %v, want %v", got, want)
	}
	cs = offered(t, b, mcpserver.Options{Only: []string{"checks"}})
	if got, want := toolNames(t, cs), slices.Concat(d.made(false, "Checks"), byHandRead, byHandChange); len(got) != len(want) {
		t.Errorf("tools %v, want %v", got, want)
	} else {
		has(t, got, want, nil)
	}
	// Every tool is in an area.
	n := 1
	areas := map[string]bool{"checks": true}
	for _, methods := range d.Paths {
		for _, op := range methods {
			if _, out := mcpserver.LeftOut()[op.ID]; !out {
				area := strings.ReplaceAll(strings.ToLower(op.Tags[0]), " ", "-")
				short := map[string]string{"alert-channels": "channels", "maintenance-windows": "maintenance"}
				areas[cmp.Or(short[area], area)] = true
			}
		}
	}
	for a := range areas {
		got := len(toolNames(t, offered(t, b, mcpserver.Options{Only: []string{a}}))) - 1
		if got == 0 {
			t.Errorf("no tools in the area %s", a)
		}
		n += got
	}
	if all := toolNames(t, offered(t, b, mcpserver.Options{})); n != len(all) {
		t.Errorf("%d tools by area, %d in all", n, len(all))
	}
}

func TestParseAreas(t *testing.T) {
	all := load(t, openapi.JSON)
	want := []string{"checks", "channels", "maintenance", "status-pages", "kubernetes", "people", "service-accounts", "billing", "account"}
	for _, a := range want {
		if !slices.Contains(all.Areas(), a) {
			t.Errorf("no area %s in %v", a, all.Areas())
		}
	}
	if got, err := all.ParseAreas("checks, Status-Pages"); err != nil || !slices.Equal(got, []string{"checks", "status-pages"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, s := range []string{"", "checks,", "chanels"} {
		if _, err := all.ParseAreas(s); err == nil || !strings.Contains(err.Error(), strings.Join(all.Areas(), ", ")) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// The tools written by hand offer every field the API has for a check.
func TestCheckFields(t *testing.T) { everyDescription(t, testCheckFields) }

func testCheckFields(t *testing.T, d doc, b []byte) {
	f, cs := describedFake(t, b, mcpserver.Options{})
	all := tools(t, cs)
	for tool, body := range map[string]string{"create_check": "NewCheck", "update_check": "CheckPatch"} {
		in, args := inputs(t, all[tool]), map[string]any{}
		for field, s := range d.Components.Schemas[body].Properties {
			if field == "alert_email" {
				continue // alert_emails does the same
			}
			if _, ok := in[field]; !ok {
				t.Errorf("%s does not have %s", tool, field)
			}
			if field != "interval_seconds" { // or cron
				args[field] = d.example(s)
			}
		}
		for _, kind := range d.Components.Schemas["Channel"].Properties["kind"].Enum {
			if !strings.Contains(strings.ToLower(in["channel_ids"].Description), kind) {
				t.Errorf("%s: channel_ids does not mention %s", tool, kind)
			}
		}
		want := maps.Clone(args)
		if tool == "update_check" {
			args["check"] = "4f1c9e2ab7d34c0e9a51f3b8c2d6e7a0"
		}
		f.Requests()
		call(t, cs, tool, args, false, nil)
		if r := f.Requests(); !reflect.DeepEqual(r[len(r)-1].Body, any(want)) {
			t.Errorf("%s sent %v\nwant %v", tool, r[len(r)-1].Body, want)
		}
	}
}

// The tools written by hand pass on every field the API answers with.
func TestAnswersOfCheckTools(t *testing.T) {
	d, b := embedded(t)
	_, cs := describedFake(t, b, mcpserver.Options{})
	check := "4f1c9e2ab7d34c0e9a51f3b8c2d6e7a0"
	var missing func(where string, want, got any) []string
	missing = func(where string, want, got any) (out []string) {
		switch want := want.(type) {
		case map[string]any:
			got, _ := got.(map[string]any)
			for k, v := range want {
				out = append(out, missing(where+"."+k, v, got[k])...)
			}
		case []any:
			if got, _ := got.([]any); len(got) != len(want) {
				return []string{where}
			} else if len(want) > 0 {
				return missing(where, want[0], got[0])
			}
		default:
			if !reflect.DeepEqual(got, any(want)) {
				return []string{fmt.Sprintf("%s: %v, not %v", where, got, want)}
			}
		}
		return out
	}
	for _, c := range []struct {
		tool, path, key string
		args            map[string]any
	}{
		{"whoami", "/api/v1/me", "me", nil},
		{"get_check", "/api/v1/checks/{id}", "check", map[string]any{"check": check}},
		{"list_pings", "/api/v1/checks/{id}/pings", "", map[string]any{"check": check}},
		{"get_output", "/api/v1/checks/{id}/pings/{ping}", "ping", map[string]any{"check": check, "ping_id": 48213}},
		{"list_events", "/api/v1/checks/{id}/events", "", map[string]any{"check": check}},
	} {
		var got map[string]any
		call(t, cs, c.tool, c.args, false, &got)
		if c.key != "" {
			got = got[c.key].(map[string]any)
		}
		want := d.Paths[c.path]["get"].Responses["200"].Content["application/json"].Example
		for _, m := range missing(c.tool, want, any(got)) {
			t.Error(m)
		}
	}
}

// Missing finds what the tools written by hand do not know. It compares names;
// testCheckFields and TestAnswersOfCheckTools compare what is sent and returned.
func TestMissing(t *testing.T) {
	missing := func(b []byte) []string {
		t.Helper()
		got, err := load(t, b).Missing()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	everyDescription(t, func(t *testing.T, _ doc, b []byte) {
		if got := missing(b); len(got) > 0 {
			t.Errorf("missing:\n%s", strings.Join(got, "\n"))
		}
	})

	var api map[string]any
	if err := json.Unmarshal(openapi.JSON, &api); err != nil {
		t.Fatal(err)
	}
	at := func(path ...string) map[string]any {
		m := api
		for _, k := range path {
			m = m[k].(map[string]any)
		}
		return m
	}
	fields := func(schema string) map[string]any { return at("components", "schemas", schema, "properties") }
	text := map[string]any{"type": "string"}
	fields("NewCheck")["owner"] = text
	fields("Assertion")["unit"] = text
	fields("EmailKeywordsInput")["skip"] = text
	fields("Kubernetes")["zone"] = text
	fields("PingDetail")["truncated"] = text
	fields("Delivery")["tries"] = text
	fields("Me")["team"] = text
	kind := fields("Channel")["kind"].(map[string]any)
	kind["enum"] = append(kind["enum"].([]any), "pager")
	list := at("paths", "/api/v1/checks/{id}/events", "get")
	list["parameters"] = append(list["parameters"].([]any), map[string]any{"name": "since", "in": "query", "schema": text})
	for _, p := range list["parameters"].([]any) { // a schema by its name
		if p := p.(map[string]any); p["name"] == "limit" {
			p["schema"] = map[string]any{"$ref": "#/components/schemas/Limit"}
		}
	}
	at("components", "schemas")["Limit"] = map[string]any{"properties": map[string]any{"unit": text}}
	ping := at("paths", "/ping/{key}/log", "post")
	ping["parameters"] = append(ping["parameters"].([]any), map[string]any{"name": "level", "in": "query", "schema": text})
	delete(at("paths"), "/api/v1/checks/{id}/pause")
	b, _ := json.Marshal(api)
	want := []string{
		"create_check does not take assertions.unit (createCheck)",
		"create_check does not take email_keywords.skip (createCheck)",
		"create_check does not take owner (createCheck)",
		"create_check does not return assertions.unit (createCheck)",
		"create_check does not return kubernetes.zone (createCheck)",
		"get_check does not return assertions.unit (getCheck)",
		"get_check does not return kubernetes.zone (getCheck)",
		"whoami does not return team (getMe)",
		"get_output does not return truncated (getPing)",
		"list_events does not take limit.unit (listEvents)",
		"list_events does not take since (listEvents)",
		"list_events does not return events.alerts.tries (listEvents)",
		"pause_check: the description has no operation pauseCheck",
		"report_run does not take level (pingLog)",
		"resume_check does not return assertions.unit (resumeCheck)",
		"resume_check does not return kubernetes.zone (resumeCheck)",
		"update_check does not take assertions.unit (updateCheck)",
		"update_check does not take email_keywords.skip (updateCheck)",
		"update_check does not return assertions.unit (updateCheck)",
		"update_check does not return kubernetes.zone (updateCheck)",
		"create_check does not mention pager at channel_ids",
		"update_check does not mention pager at channel_ids",
	}
	if got := missing(b); !slices.Equal(got, want) {
		t.Errorf("missing:\n%s", strings.Join(got, "\n"))
	}
	if got := missing([]byte(`{}`)); len(got) != 17 || !strings.Contains(got[16], "kinds of channel") {
		t.Errorf("an empty description: %q", got)
	}
}
