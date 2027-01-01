package mcpserver_test

import (
	"context"
	"encoding/json"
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

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/fake"
	"github.com/downbeat-hq/cli/internal/mcpserver"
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
			Name, In, Example string
			Schema            struct{ Type string }
		}
		RequestBody struct {
			Content map[string]struct{ Schema schema }
		}
		Responses map[string]struct {
			Content map[string]struct{ Example any }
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
	b, err := os.ReadFile("openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d, b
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

var snakeRE = regexp.MustCompile(`[A-Z]`)

func snake(id string) string {
	return snakeRE.ReplaceAllStringFunc(id, func(s string) string { return "_" + strings.ToLower(s) })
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
	o.Client, o.Pinger = api.New(f.URL, fake.Key, "test"), api.NewPinger("test")
	s, err := mcpserver.NewFrom(o, description)
	if err != nil {
		t.Fatal(err)
	}
	return f, connectTo(t, s)
}

// offered starts a server that can reach nothing, to look at its tools.
func offered(t *testing.T, description []byte, o mcpserver.Options) *mcp.ClientSession {
	t.Helper()
	s, err := mcpserver.NewFrom(o, description)
	if err != nil {
		t.Fatal(err)
	}
	return connectTo(t, s)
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
func TestEveryOperationHasATool(t *testing.T) {
	d, b := embedded(t)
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
func TestCallEveryTool(t *testing.T) {
	d, b := embedded(t)
	f, cs := describedFake(t, b, mcpserver.Options{})
	all := tools(t, cs)
	for path, methods := range d.Paths {
		for _, op := range methods {
			if _, out := mcpserver.LeftOut()[op.ID]; out {
				continue
			}
			t.Run(op.ID, func(t *testing.T) {
				f.Requests()
				args := map[string]any{}
				want := fake.Request{Operation: op.ID, Path: path, Query: url.Values{}}
				for _, p := range op.Parameters {
					args[p.Name] = p.Example
					if p.Schema.Type == "integer" {
						args[p.Name], _ = strconv.Atoi(p.Example)
					}
					if p.In == "query" {
						want.Query.Set(p.Name, p.Example)
					} else {
						want.Path = strings.Replace(want.Path, "{"+p.Name+"}", p.Example, 1)
					}
				}
				if c, ok := op.RequestBody.Content["application/json"]; ok {
					want.Body = d.example(c.Schema)
					maps.Copy(args, want.Body.(map[string]any))
				}
				var name string
				tool := all[snake(op.ID)]
				if _, deletes := inputs(t, tool)["confirm_name"]; deletes {
					if !*tool.Annotations.DestructiveHint || !strings.Contains(tool.Description, "Ask the user") {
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
				if len(r) == 0 || !reflect.DeepEqual(r[len(r)-1], want) {
					t.Fatalf("sent %+v\nwant %+v", r, want)
				}
				for status, answer := range op.Responses {
					if status[0] != '2' {
						continue
					}
					if c, ok := answer.Content["application/json"]; ok && !reflect.DeepEqual(got, c.Example) {
						t.Errorf("answer %v\nwant %v", got, c.Example)
					} else if !ok && (got.(map[string]any)["done"] != op.Summary || name == "") {
						t.Errorf("answer %v", got)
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
	// An id that is not in the list.
	call(t, cs, "remove_member", map[string]any{"id": "mem_0", "confirm_name": "sam@example.com"}, true, nil)
	for _, r := range f.Requests() {
		if !strings.HasPrefix(r.Operation, "get") && !strings.HasPrefix(r.Operation, "list") {
			t.Errorf("sent %+v", r)
		}
	}
	// An id cannot lead to another address.
	for _, id := range []string{"", ".", ".."} {
		if msg := call(t, cs, "get_cluster", map[string]any{"id": id}, true, nil); !strings.Contains(msg, "must be an id") {
			t.Errorf("%q: %s", id, msg)
		}
	}
	call(t, cs, "get_cluster", map[string]any{"id": "../members?x=1"}, false, nil)
	if r := f.Requests(); len(r) != 1 || r[0].Operation != "getCluster" || r[0].Path != "/api/v1/clusters/..%2Fmembers%3Fx=1" {
		t.Errorf("sent %+v", r)
	}
}

// Only a person changes billing. This holds for the description as it is, and
// for one that offers more.
func TestBillingIsReadOnly(t *testing.T) {
	d, b := embedded(t)
	more := `{"tags": [{"name": "Billing"}, {"name": "Account"}], "paths": {
		"/api/v1/billing": {"get": {"operationId": "getBilling", "summary": "Get the plan", "tags": ["Billing"]}},
		"/api/v1/redeem": {"post": {"operationId": "useCode", "summary": "Redeem", "tags": ["Billing"]}},
		"/api/v1/billing/seats": {"put": {"operationId": "setSeats", "summary": "Seats", "tags": ["Account"]}},
		"/api/v1/upgrade": {"post": {"operationId": "changePlan", "summary": "Upgrade", "tags": ["Account"]}},
		"/api/v1/subscription": {"delete": {"operationId": "cancelSubscription", "summary": "Cancel", "tags": ["Account"]}},
		"/api/v1/codes": {"post": {"operationId": "redeemPromo", "summary": "Redeem", "tags": ["Account"]}}}}`
	cs := offered(t, []byte(more), mcpserver.Options{Only: []string{"billing", "account"}})
	if got := toolNames(t, cs); !slices.Equal(got, []string{"get_billing", "whoami"}) {
		t.Errorf("tools %v", got)
	}

	cs = offered(t, b, mcpserver.Options{})
	all := tools(t, cs)
	money := regexp.MustCompile(`(?i)billing|subscription|promo|redeem|checkout|payment|paddle|upgrade`)
	for path, methods := range d.Paths {
		for method, op := range methods {
			if method != "get" && money.MatchString(fmt.Sprint(path, op.ID, op.Tags)) && all[snake(op.ID)] != nil {
				t.Errorf("%s changes billing", snake(op.ID))
			}
		}
	}
	for name, tl := range all {
		if money.MatchString(name) && !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s changes billing", name)
		}
	}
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
		`"big":{"type":"integer"}`, `"next":{"description":"The one after it."}`, `"required":["name","body_name"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
	// A list in the query, a field with the path's name, a number too big for
	// a float, and an answer that is no object.
	var out struct{ Result []int }
	call(t, cs, "set_api_log_drain", map[string]any{"name": "a b", "body_name": "new", "tag": []string{"x", "y"}, "big": json.RawMessage("9007199254740993")}, false, &out)
	r := f.Requests()
	if len(r) != 1 || r[0].Path != "/api/v1/log-drains/a%20b" || r[0].Query.Encode() != "tag=x&tag=y" || r[0].Body.(map[string]any)["name"] != "new" || len(out.Result) != 2 {
		t.Errorf("sent %+v, got %+v", r, out)
	}
	// An agent has no name: its cluster's confirms.
	args := map[string]any{"id": "cl_1", "agent": "ag_1", "confirm_name": "ag_1"}
	call(t, cs, "forget_agent", args, true, nil)
	args["confirm_name"] = "prod-eu"
	call(t, cs, "forget_agent", args, false, nil)

	// Something there is no rule for stops the tests, not a user's agent.
	for what, paths := range map[string]string{
		"no operation tells the name": `{"/api/v1/things/{id}": {"delete": {"operationId": "deleteThing", "summary": "s", "tags": ["T"]}}}`,
		"not in the path":             `{"/api/v1/things": {"get": {"operationId": "listThings", "summary": "s", "tags": ["T"], "parameters": [{"name": "X", "in": "header"}]}}}`,
		"already":                     `{"/api/v1/things": {"get": {"operationId": "getOutput", "summary": "s", "tags": ["T"]}}}`,
		"not a JSON object":           `{"/api/v1/things": {"post": {"operationId": "upload", "summary": "s", "tags": ["T"], "requestBody": {"content": {"text/plain": {}}}}}}`,
		"needs an operationId":        `{"/api/v1/things": {"get": {"summary": "s", "tags": ["T"]}}}`,
	} {
		if _, err := mcpserver.NewFrom(mcpserver.Options{}, []byte(`{"paths": `+paths+`}`)); err == nil || !strings.Contains(err.Error(), what) {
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

func TestHintsAndSecrets(t *testing.T) {
	_, b := embedded(t)
	cs := offered(t, b, mcpserver.Options{})
	all := tools(t, cs)
	for name, secret := range map[string]string{"create_key": "secret", "create_channel": "signing_secret"} {
		if !strings.Contains(all[name].Description, "The secret in the answer ("+secret+") is shown only this once") {
			t.Errorf("%s: %s", name, all[name].Description)
		}
	}
	for name, tl := range all {
		if name != "create_key" && name != "create_channel" && strings.Contains(tl.Description, "The secret in the answer") {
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

func TestReadOnlyAndOnly(t *testing.T) {
	_, b := embedded(t)
	cs := offered(t, b, mcpserver.Options{ReadOnly: true})
	all := tools(t, cs)
	for name, tl := range all {
		if !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s changes something", name)
		}
	}
	for _, name := range []string{"get_check", "list_channels", "list_members", "get_billing", "whoami"} {
		if all[name] == nil {
			t.Errorf("no %s", name)
		}
	}
	cs = offered(t, b, mcpserver.Options{Only: []string{"status-pages", "billing"}})
	want := []string{"create_status_page", "delete_status_page", "get_billing", "get_status_page", "list_status_pages", "update_status_page", "whoami"}
	if got := toolNames(t, cs); !slices.Equal(got, want) {
		t.Errorf("tools %v", got)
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
	if got := toolNames(t, cs); !slices.Equal(got, []string{"get_channel", "list_channels", "whoami"}) {
		t.Errorf("tools %v", got)
	}
	// Every tool is in an area, and every area has one.
	n := 1
	for _, a := range mcpserver.Areas() {
		cs = offered(t, b, mcpserver.Options{Only: []string{a}})
		n += len(toolNames(t, cs)) - 1
	}
	cs = offered(t, b, mcpserver.Options{})
	if all := toolNames(t, cs); n != len(all) {
		t.Errorf("%d tools by area, %d in all", n, len(all))
	}
}

func TestParseAreas(t *testing.T) {
	want := []string{"checks", "channels", "maintenance", "status-pages", "kubernetes", "people", "service-accounts", "billing", "account"}
	for _, a := range want {
		if !slices.Contains(mcpserver.Areas(), a) {
			t.Errorf("no area %s in %v", a, mcpserver.Areas())
		}
	}
	if got, err := mcpserver.ParseAreas("checks, Status-Pages"); err != nil || !slices.Equal(got, []string{"checks", "status-pages"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, s := range []string{"", "checks,", "chanels"} {
		if _, err := mcpserver.ParseAreas(s); err == nil || !strings.Contains(err.Error(), strings.Join(mcpserver.Areas(), ", ")) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// The tools written by hand offer every field the API has for a check.
func TestCheckFields(t *testing.T) {
	d, b := embedded(t)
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
		case nil, bool: // may be left out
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
