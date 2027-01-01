package mcpserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// openapiJSON is the public description of the API, as the app serves it at
// /api/v1/openapi.json. Every operation in it becomes a tool, unless leftOut
// names it. CLAUDE.md says how to refresh it.
//
//go:embed openapi.json
var openapiJSON []byte

// An exception is why an operation gets no tool made from the description.
type exception struct {
	tool string // the tool written by hand that covers it, if one does
	why  string
}

// leftOut lists by operationId the operations without a tool of their own. A
// test fails when an operation is neither here nor a tool, and when an entry
// here is no operation any more.
var leftOut = map[string]exception{
	"listChecks":   {"list_checks", "filters, and shows down checks first without their secrets"},
	"createCheck":  {"create_check", "same fields"},
	"getCheck":     {"get_check", "takes a name too"},
	"updateCheck":  {"update_check", "takes a name too"},
	"deleteCheck":  {"delete_check", "takes a name too"},
	"pauseCheck":   {"pause_check", "takes a name too"},
	"resumeCheck":  {"resume_check", "takes a name too"},
	"listPings":    {"list_pings", "takes a name too"},
	"getPing":      {"get_output", "finds the newest output by itself"},
	"listEvents":   {"list_events", "takes a name too"},
	"getMe":        {"whoami", "same answer"},
	"ping":         {"report_run", "finds the ping URL and keeps run ids"},
	"pingStart":    {"report_run", "finds the ping URL and keeps run ids"},
	"pingFail":     {"report_run", "finds the ping URL and keeps run ids"},
	"pingExitCode": {"report_run", "finds the ping URL and keeps run ids"},
	"pingLog":      {"report_run", "finds the ping URL and keeps run ids"},
	"syncCluster":  {"", "only the Kubernetes agent sends it; by hand it would delete checks"},
}

// checksArea has the tools written by hand, except whoami.
const checksArea = "checks"

// areaNames are short names for tags. Any other tag is its own area, in lower
// case with hyphens.
var areaNames = map[string]string{
	"Alert channels":      "channels",
	"Maintenance windows": "maintenance",
}

func areaOf(tag string) string {
	if a, ok := areaNames[tag]; ok {
		return a
	}
	return strings.ReplaceAll(strings.ToLower(tag), " ", "-")
}

// described returns the tools made from the embedded description.
var described = sync.OnceValues(func() ([]*apiTool, error) { return apiTools(openapiJSON) })

// Areas lists the areas that --only can name.
func Areas() []string {
	ops, err := described()
	if err != nil {
		panic(err) // as in New
	}
	return areasOf(ops)
}

// areasOf lists the areas of ops in the order of the description, those of the
// tools written by hand first.
func areasOf(ops []*apiTool) []string {
	areas := []string{checksArea}
	for _, t := range ops {
		if !slices.Contains(areas, t.area) {
			areas = append(areas, t.area)
		}
	}
	return areas
}

// ParseAreas reads areas separated by commas.
func ParseAreas(s string) ([]string, error) {
	known := Areas()
	var out []string
	for a := range strings.SplitSeq(s, ",") {
		a = strings.ToLower(strings.TrimSpace(a))
		if !slices.Contains(known, a) {
			return nil, fmt.Errorf("unknown area %q: use one or more of %s", a, strings.Join(known, ", "))
		}
		out = append(out, a)
	}
	return out, nil
}

// ---- the description ----

// object is a piece of JSON, mostly a JSON schema.
type object = map[string]any

type description struct {
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	// Paths has an operation by lower-case method for each path.
	Paths      map[string]map[string]*operation `json:"paths"`
	Components struct {
		Schemas map[string]object `json:"schemas"`
	} `json:"components"`
}

type operation struct {
	method, path string

	ID          string   `json:"operationId"`
	Summary     string   `json:"summary"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Parameters  []struct {
		Name        string `json:"name"`
		In          string `json:"in"`
		Required    bool   `json:"required"`
		Description string `json:"description"`
		Schema      object `json:"schema"`
	} `json:"parameters"`
	Servers     []any `json:"servers"`
	RequestBody *struct {
		Required bool    `json:"required"`
		Content  content `json:"content"`
	} `json:"requestBody"`
	Responses map[string]struct {
		Content content `json:"content"`
	} `json:"responses"`
}

type content map[string]struct {
	Schema object `json:"schema"`
}

// words splits a name: createAPIKey is create, api, key.
func words(name string) []string {
	var b strings.Builder
	rs := []rune(name)
	for i, r := range rs {
		if i > 0 && unicode.IsUpper(r) && (!unicode.IsUpper(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Split(b.String(), "_")
}

func (o *operation) toolName() string {
	if e, ok := leftOut[o.ID]; ok {
		return e.tool
	}
	return strings.Join(words(o.ID), "_")
}

func (o *operation) about(any ...string) bool {
	return slices.ContainsFunc(words(o.ID), func(w string) bool { return slices.Contains(any, w) })
}

// reads reports whether the operation changes nothing.
func (o *operation) reads() bool { return o.method == http.MethodGet }

// deletes reports whether the operation takes something away, so that its
// tool needs confirm_name.
func (o *operation) deletes() bool {
	return o.method == http.MethodDelete ||
		!o.reads() && slices.Contains([]string{"delete", "remove", "revoke", "cancel", "forget", "leave"}, words(o.ID)[0])
}

// reachesOut reports whether the operation writes to people or to another
// service, or makes a link that a person opens. A test ping stays in Downbeat.
func (o *operation) reachesOut() bool {
	return !o.reads() && !o.deletes() && !o.about("ping") &&
		o.about("invite", "send", "resend", "test", "connect", "link", "telegram", "notify")
}

// money matches what has to do with paying, in lower case. Plan and card only
// count at the start of a word: explain and discard have them too. It may
// match too much: then a test asks for a decision, and no tool is made.
var money = regexp.MustCompile(`bill|subscri|promo|redeem|checkout|payment|paddle|upgrad|downgrad|coupon|voucher|invoic|refund|credit|\bplan|\bcard`)

// changesBilling reports whether the operation changes what the account pays
// for. Only a person does that, in the web app, so it never becomes a tool,
// whatever the API offers.
func (o *operation) changesBilling() bool {
	text := o.ID + " " + o.path + " " + strings.Join(o.Tags, " ")
	return !o.reads() && money.MatchString(strings.Join(words(text), " "))
}

// answer returns the schema of what the operation answers with, nil for no
// body, and the status.
func (o *operation) answer() (schema object, status string) {
	for _, status := range slices.Sorted(maps.Keys(o.Responses)) {
		if strings.HasPrefix(status, "2") {
			return o.Responses[status].Content["application/json"].Schema, status
		}
	}
	return nil, ""
}

// schema returns s with every $ref replaced by what it names, and without
// what no client needs: examples, and formats that only say how big a number
// is. Defaults go too: the MCP library would send them, and so change what
// nobody asked to change. A schema inside itself becomes one that allows anything.
func (d *description) schema(s object, inside ...string) (object, error) {
	out := object{}
	if ref, ok := s["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		target, ok := d.Components.Schemas[name]
		if !ok {
			return nil, fmt.Errorf("unknown $ref %q", ref)
		}
		if !slices.Contains(inside, name) {
			var err error
			if out, err = d.schema(target, append(slices.Clip(inside), name)...); err != nil {
				return nil, err
			}
		}
	}
	for k, v := range s {
		var err error
		switch v := v.(type) {
		case object:
			switch k {
			case "example", "default":
			case "const":
				out[k] = v
			case "properties", "patternProperties", "$defs":
				named := object{}
				for name, p := range v {
					p, _ := p.(object)
					if named[name], err = d.schema(p, inside...); err != nil {
						return nil, err
					}
				}
				out[k] = named
			default: // items, additionalProperties, not
				out[k], err = d.schema(v, inside...)
			}
		case []any:
			switch k {
			case "examples", "default":
			case "allOf", "anyOf", "oneOf", "prefixItems":
				list := make([]any, len(v))
				for i, p := range v {
					p, _ := p.(object)
					if list[i], err = d.schema(p, inside...); err != nil {
						return nil, err
					}
				}
				out[k] = list
			default: // type, enum, required
				out[k] = v
			}
		default:
			if k != "$ref" && k != "example" && k != "default" && !(k == "format" && (v == "int32" || v == "int64")) {
				out[k] = v
			}
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// properties returns the properties of an object schema, which may be a $ref.
func (d *description) properties(s object) object {
	if ref, ok := s["$ref"].(string); ok {
		s = d.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]
	}
	p, _ := s["properties"].(object)
	return p
}

// ---- tools ----

// apiTool is a tool made from an operation.
type apiTool struct {
	op   *operation
	area string
	tool *mcp.Tool
	// query and body name the arguments that go there, with the name the API
	// has for each.
	query, body map[string]string
	hasBody     bool
	confirm     *nameSource
}

// nameSource is where a tool that deletes reads the name to compare with
// confirm_name.
type nameSource struct {
	from  *operation
	list  string // the list in the answer that holds the object, "" for the answer itself
	id    string // the argument with the object's id
	field string // what it is known by: name, title or email
}

// apiTools makes a tool for each operation of the description doc that is not
// in leftOut and does not change billing.
func apiTools(doc []byte) ([]*apiTool, error) {
	var d description
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("the API description: %w", err)
	}
	var ops []*operation
	for _, path := range slices.Sorted(maps.Keys(d.Paths)) {
		for _, method := range slices.Sorted(maps.Keys(d.Paths[path])) {
			op := d.Paths[path][method]
			op.method, op.path = strings.ToUpper(method), path
			ops = append(ops, op)
		}
	}
	// In the order of the tags, so that areas are listed the same way.
	order := map[string]int{}
	for i, t := range d.Tags {
		order[t.Name] = i
	}
	slices.SortStableFunc(ops, func(a, b *operation) int {
		return order[strings.Join(a.Tags, "")] - order[strings.Join(b.Tags, "")]
	})
	taken := map[string]bool{}
	for _, e := range leftOut {
		taken[e.tool] = true
	}
	var out []*apiTool
	for _, op := range ops {
		if _, ok := leftOut[op.ID]; ok || op.changesBilling() {
			continue
		}
		t, err := d.tool(op)
		if err == nil && taken[t.tool.Name] {
			err = fmt.Errorf("there is a tool %s already", t.tool.Name)
		}
		if err != nil {
			return nil, fmt.Errorf("the API description: %s %s (%s): %w", op.method, op.path, op.ID, err)
		}
		taken[t.tool.Name] = true
		out = append(out, t)
	}
	return out, nil
}

// tool makes the tool for op. It refuses what it has no rule for, so that a
// new description with something new in it fails the tests, not a user.
func (d *description) tool(op *operation) (*apiTool, error) {
	if op.ID == "" || op.Summary == "" || len(op.Tags) == 0 {
		return nil, fmt.Errorf("it needs an operationId, a summary and a tag")
	}
	if err := op.odd(); err != nil {
		return nil, err
	}
	t := &apiTool{op: op, area: areaOf(op.Tags[0]), query: map[string]string{}, body: map[string]string{}}
	props, required := object{}, []any{}
	add := func(arg string, schema any, needed bool) error {
		if _, ok := props[arg]; ok {
			return fmt.Errorf("two arguments would be called %s", arg)
		}
		if props[arg] = schema; needed {
			required = append(required, arg)
		}
		return nil
	}
	for _, p := range op.Parameters {
		s, err := d.schema(p.Schema)
		if err != nil {
			return nil, err
		}
		if p.Description != "" {
			s["description"] = p.Description
		}
		switch p.In {
		case "path":
			p.Required = true
		case "query":
			t.query[p.Name] = p.Name
		default:
			return nil, fmt.Errorf("parameter %q is in %q, not in the path or the query", p.Name, p.In)
		}
		if err := add(p.Name, s, p.Required); err != nil {
			return nil, err
		}
	}
	if op.RequestBody != nil {
		media, ok := op.RequestBody.Content["application/json"]
		s, err := d.schema(media.Schema)
		if err != nil {
			return nil, err
		}
		fields, _ := s["properties"].(object)
		if !ok || fields == nil {
			return nil, fmt.Errorf("its body is not a JSON object with fields")
		}
		t.hasBody = true
		needed, _ := s["required"].([]any)
		for _, name := range slices.Sorted(maps.Keys(fields)) { // the same list each time
			arg := name
			if _, ok := props[arg]; ok || arg == "confirm_name" {
				arg = "body_" + name // the path or the query has this name too
			}
			t.body[arg] = name
			if err := add(arg, fields[name], op.RequestBody.Required && slices.Contains(needed, any(name))); err != nil {
				return nil, err
			}
		}
	}

	f := false
	deletes, reachesOut := op.deletes(), op.reachesOut()
	t.tool = &mcp.Tool{Name: op.toolName(), Title: op.Summary, Description: strings.TrimSpace(op.Summary + ".\n\n" + op.Description),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: op.reads(), OpenWorldHint: &reachesOut}}
	if !op.reads() {
		t.tool.Annotations.DestructiveHint = &f
		t.tool.Annotations.IdempotentHint = op.method != http.MethodPost
	}
	if deletes {
		t.tool.Annotations.DestructiveHint = &deletes
		if t.confirm = d.nameOf(op); t.confirm == nil {
			return nil, fmt.Errorf("it deletes, and no operation tells the name to confirm")
		}
		what := "its " + t.confirm.field
		if t.confirm.id == "" {
			what = "the " + t.confirm.field + " of what it belongs to (it has none itself)"
		}
		what += ", exactly as " + t.confirm.from.toolName() + " returns it"
		if err := add("confirm_name", object{"type": "string", "description": "To confirm: " + what + "."}, true); err != nil {
			return nil, err
		}
		t.tool.Description += "\n\nAsk the user before calling this. confirm_name must be " + what + "."
	}
	if secrets := d.secretsMade(op); len(secrets) > 0 {
		t.tool.Description += "\n\nThe secret in the answer (" + strings.Join(secrets, ", ") + ") is shown only this once. " +
			"Hand it to the user or to where it is needed, and never repeat it in a public place such as a log, a ticket or a commit."
	}
	input := object{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		input["required"] = required
	}
	t.tool.InputSchema = input
	return t, nil
}

// odd says what about the request or the answer a tool has no way to handle.
func (o *operation) odd() error {
	if !strings.HasPrefix(o.path, "/api/") || len(o.Servers) > 0 {
		return fmt.Errorf("it is not under /api/ on the server of the others")
	}
	if !slices.Contains([]string{"GET", "POST", "PUT", "PATCH", "DELETE"}, o.method) {
		return fmt.Errorf("there is no rule for its method")
	}
	for status, r := range o.Responses {
		for kind := range r.Content {
			if strings.HasPrefix(status, "2") && kind != "application/json" {
				return fmt.Errorf("it answers with %s, not JSON", kind)
			}
		}
	}
	var inPath, params []string
	for _, p := range strings.Split(o.path, "/") {
		if strings.ContainsAny(p, "{}") {
			inPath = append(inPath, p)
		}
	}
	for _, p := range o.Parameters {
		if p.In == "path" {
			params = append(params, "{"+p.Name+"}")
		}
	}
	slices.Sort(inPath)
	slices.Sort(params)
	if !slices.Equal(inPath, params) {
		return fmt.Errorf("its path has %v and its path parameters are %v", inPath, params)
	}
	return nil
}

// secretsMade names the secrets in the answer of an operation that makes
// something. The API shows them in that answer only.
func (d *description) secretsMade(op *operation) []string {
	s, status := op.answer()
	if status != "201" {
		return nil
	}
	var out []string
	for name := range d.properties(s) {
		if name == "secret" || strings.HasSuffix(name, "_secret") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// nameOf finds where to read the name of what op deletes: the operation that
// gets the object, or one that lists it. An object without a name goes by that
// of the object it belongs to.
func (d *description) nameOf(op *operation) *nameSource {
	path := op.path
	for path != "" && !strings.HasSuffix(path, "}") { // as in /things/{id}/forget
		path = parent(path)
	}
	if path == "" {
		return nil
	}
	id := strings.Trim(path[strings.LastIndex(path, "/"):], "/{}")
	collection := parent(path)
	list := strings.ReplaceAll(collection[strings.LastIndex(collection, "/")+1:], "-", "_")
	for p := path; p != ""; p = parent(p) {
		get := d.Paths[p]["get"]
		if get == nil {
			continue
		}
		s, _ := get.answer()
		props := d.properties(s)
		if p == path {
			if f := readable(props); f != "" {
				return &nameSource{from: get, id: id, field: f}
			}
			continue
		}
		if arr, ok := props[list].(object); ok {
			items, _ := arr["items"].(object)
			fields := d.properties(items)
			if f := readable(fields); f != "" && fields["id"] != nil {
				return &nameSource{from: get, list: list, id: id, field: f}
			}
		}
		if f := readable(props); f != "" && strings.HasSuffix(p, "}") {
			return &nameSource{from: get, field: f}
		}
	}
	return nil
}

func parent(path string) string { return path[:max(0, strings.LastIndex(path, "/"))] }

func readable(props object) string {
	for _, f := range []string{"name", "title", "email"} {
		if _, ok := props[f]; ok {
			return f
		}
	}
	return ""
}

// ---- calls ----

// call sends the operation with the arguments in, which fit the tool's input
// schema, and returns the API's answer.
func (t *apiTool) call(ctx context.Context, c *api.Client, in map[string]json.RawMessage) (any, error) {
	path, err := fill(t.op.path, in)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	for arg, name := range t.query {
		if raw, ok := in[arg]; ok {
			var list []json.RawMessage
			if json.Unmarshal(raw, &list) != nil {
				list = []json.RawMessage{raw}
			}
			for _, v := range list {
				query.Add(name, text(v))
			}
		}
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var body any
	if t.hasBody {
		fields := map[string]json.RawMessage{}
		for arg, name := range t.body {
			if raw, ok := in[arg]; ok {
				fields[name] = raw
			}
		}
		body = fields
	}
	done := object{"done": t.op.Summary}
	if t.confirm != nil {
		name, err := t.confirm.read(ctx, c, in)
		if err != nil {
			return nil, err
		}
		if text(in["confirm_name"]) != name {
			return nil, fmt.Errorf("nothing changed: confirm_name must be %q exactly", name)
		}
		done[t.confirm.field] = name
	}
	out, err := c.Call(ctx, t.op.method, path, body)
	if err != nil {
		return nil, err
	}
	switch {
	case out == nil:
		return done, nil
	case strings.HasPrefix(strings.TrimSpace(string(out)), "{"):
		return out, nil
	}
	return object{"result": out}, nil // structured content is always an object
}

// read returns the name of what the arguments in point at.
func (n *nameSource) read(ctx context.Context, c *api.Client, in map[string]json.RawMessage) (string, error) {
	path, err := fill(n.from.path, in)
	if err != nil {
		return "", err
	}
	out, err := c.Call(ctx, n.from.method, path, nil)
	if err != nil {
		return "", err
	}
	var found map[string]json.RawMessage
	if err := json.Unmarshal(out, &found); err != nil {
		return "", fmt.Errorf("reading the name to confirm: %w", err)
	}
	if n.list != "" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(found[n.list], &items); err != nil {
			return "", fmt.Errorf("reading the name to confirm: %w", err)
		}
		i := slices.IndexFunc(items, func(o map[string]json.RawMessage) bool { return text(o["id"]) == text(in[n.id]) })
		if i < 0 {
			return "", fmt.Errorf("nothing changed: %s has nothing with the id %s", n.from.toolName(), text(in[n.id]))
		}
		found = items[i]
	}
	name := text(found[n.field])
	if name == "" {
		return "", fmt.Errorf("nothing changed: it has no %s to confirm; do this in the web app", n.field)
	}
	return name, nil
}

// fill puts arguments into the {names} of a path.
func fill(path string, in map[string]json.RawMessage) (string, error) {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if !strings.HasPrefix(p, "{") {
			continue
		}
		name := strings.Trim(p, "{}")
		v := text(in[name])
		// Any of these could lead to another path, also when it is escaped: a
		// proxy may undo that. No id has one.
		if v == "" || v == "." || v == ".." || strings.ContainsAny(v, `/\%?#`) {
			return "", fmt.Errorf("%s must be an id, not %q", name, v)
		}
		parts[i] = url.PathEscape(v)
	}
	return strings.Join(parts, "/"), nil
}

// text is a JSON value as it stands in an address: a string without its
// quotes, anything else as written.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}
