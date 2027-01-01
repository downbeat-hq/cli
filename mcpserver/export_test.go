package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

// Catch is catch.
func (o Options) Catch(next mcp.MethodHandler) mcp.MethodHandler { return o.catch(next) }

// Money is money.
var Money = money

// LeftOut is leftOut: the covering tool, or "" for none, by operationId.
func LeftOut() map[string]string {
	out := map[string]string{}
	for id, e := range leftOut {
		out[id] = e.tool
	}
	return out
}
