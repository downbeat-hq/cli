package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

// NewFrom is New with the tools of another API description.
func NewFrom(o Options, description []byte) (*mcp.Server, error) {
	ops, err := apiTools(description)
	if err != nil {
		return nil, err
	}
	return newServer(o, ops), nil
}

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
