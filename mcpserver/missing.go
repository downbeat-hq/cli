package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// otherwise has the fields of a request that a tool written by hand takes under
// another name, or does not take: then the name is empty.
var otherwise = map[string]string{
	"alert_email": "alert_emails",
	"rid":         "run_id",
	"metric":      "metrics",
	"pid":         "", // report_run makes it
	"ago":         "", // report_run works it out
	"run_url":     "", // not offered yet
}

// wrappers names the field of a tool's answer that holds the API's answer.
var wrappers = map[string]string{
	"whoami": "me", "get_check": "check", "create_check": "check", "update_check": "check",
	"pause_check": "check", "resume_check": "check", "get_output": "ping",
}

// Missing compares the tools written by hand, those for checks and whoami, with
// the description. It names each operation they stand for that the description
// does not have, and each field of a request or an answer that they lack, so it
// returns nothing when all is well. Call it in a test: what it finds needs a
// change in this package. The other tools are made from the description and lack
// nothing.
func (t *Tools) Missing() ([]string, error) {
	tools, err := t.byHand()
	if err != nil {
		return nil, err
	}
	ops := map[string]*operation{}
	for _, methods := range t.d.Paths {
		for _, op := range methods {
			ops[op.ID] = op
		}
	}
	var out []string
	for _, id := range slices.Sorted(maps.Keys(leftOut)) {
		tool, op := tools[leftOut[id].tool], ops[id]
		if tool == nil {
			continue // no tool stands for it
		}
		if op == nil {
			out = append(out, fmt.Sprintf("%s: the description has no operation %s", tool.Name, id))
			continue
		}
		takes, err := t.d.takes(op)
		if err != nil {
			return nil, err
		}
		for _, f := range lacks(takes, tool.InputSchema) {
			out = append(out, fmt.Sprintf("%s does not take %s (%s)", tool.Name, f, id))
		}
		if tool.Name == "list_checks" {
			continue // a summary, on purpose
		}
		answer, err := t.d.answers(op)
		if err != nil {
			return nil, err
		}
		result := tool.OutputSchema
		if w := wrappers[tool.Name]; w != "" {
			result = property(result, w)
		}
		for _, f := range lacks(answer, result) {
			out = append(out, fmt.Sprintf("%s does not return %s (%s)", tool.Name, f, id))
		}
	}
	// The kinds of channel are in prose.
	var kinds []any
	if op := ops["getChannel"]; op != nil {
		channel, err := t.d.answers(op)
		if err != nil {
			return nil, err
		}
		kinds, _ = property(channel, "kind")["enum"].([]any)
	}
	if len(kinds) == 0 {
		out = append(out, "the description does not say which kinds of channel there are (getChannel)")
	}
	for _, name := range []string{"create_check", "update_check"} {
		about, _ := property(tools[name].InputSchema, "channel_ids")["description"].(string)
		for _, kind := range kinds {
			if !strings.Contains(strings.ToLower(about), fmt.Sprint(kind)) {
				out = append(out, fmt.Sprintf("%s does not mention %s at channel_ids", name, kind))
			}
		}
	}
	return out, nil
}

// byHand returns the tools written by hand as a client gets them.
func (t *Tools) byHand() (map[string]*mcp.Tool, error) {
	s, err := (&Tools{}).Server(Options{Key: func(context.Context, *mcp.CallToolRequest) (string, error) { return "", nil }})
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	there, here := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, there, nil)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "missing"}, nil).Connect(ctx, here, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return out, nil
}

// takes returns the schema of what op takes in the query and the body, under
// the names that the tools have for it. The tools find what stands in the path.
func (d *description) takes(op *operation) (object, error) {
	given := object{}
	for _, p := range op.Parameters {
		if p.In == "path" {
			continue
		}
		s, err := d.schema(p.Schema)
		if err != nil {
			return nil, err
		}
		given[p.Name] = s
	}
	if op.RequestBody != nil {
		body, err := d.schema(op.RequestBody.Content["application/json"].Schema)
		if err != nil {
			return nil, err
		}
		fields, _ := body["properties"].(object)
		maps.Copy(given, fields)
	}
	for name, other := range otherwise {
		if _, ok := given[name]; ok {
			delete(given, name)
			if other != "" && given[other] == nil {
				given[other] = object{} // only that it is there
			}
		}
	}
	return object{"properties": given}, nil
}

func (d *description) answers(op *operation) (object, error) {
	s, _ := op.answer()
	return d.schema(s)
}

// property returns the schema of a property of schema, nil if there is none.
func property(schema any, name string) object {
	s, _ := schema.(object)
	fields, _ := s["properties"].(object)
	p, _ := fields[name].(object)
	return p
}

// lacks lists the fields, also those further in, that want has and got does not.
func lacks(want, got any) (out []string) {
	w, _ := want.(object)
	g, _ := got.(object)
	for _, k := range []string{"allOf", "anyOf", "oneOf"} {
		parts, _ := w[k].([]any)
		for _, part := range parts {
			out = append(out, lacks(part, got)...)
		}
	}
	if items, ok := w["items"]; ok {
		out = append(out, lacks(items, g["items"])...)
	}
	fields, _ := w["properties"].(object)
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		p := property(got, name)
		if p == nil {
			out = append(out, name)
			continue
		}
		for _, f := range lacks(fields[name], p) {
			out = append(out, name+"."+f)
		}
	}
	return out
}
