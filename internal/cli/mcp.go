package cli

import (
	"context"
	"errors"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpUsage = `Usage: downbeat mcp [--read-only]

Serves the Model Context Protocol on stdin and stdout, so an AI agent can
list and manage checks and report runs. Configure it in the agent's MCP
settings as the command "downbeat" with the argument "mcp" and the
environment variable DOWNBEAT_API_KEY. Use a viewer key, or --read-only,
for an agent that should only look.
`

func cmdMCP(ctx context.Context, args []string, env Env) error {
	fs := newFlags("mcp", mcpUsage, env)
	readOnly := fs.Bool("read-only", false, "offer only the tools that read")
	baseURL := fs.String("url", "", "Downbeat address (env DOWNBEAT_URL)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usagef("unexpected %q", pos[0])
	}
	c := client(env, *baseURL)
	if c.APIKey == "" {
		return api.ErrNoKey
	}
	s := mcpserver.New(mcpserver.Options{
		Client: c, Pinger: api.NewPinger(UserAgent()), Version: Version, ReadOnly: *readOnly,
	})
	err = s.Run(ctx, &mcp.StdioTransport{})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
