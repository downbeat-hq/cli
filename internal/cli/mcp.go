package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/downbeat-hq/cli/internal/api"
	"github.com/downbeat-hq/cli/internal/openapi"
	"github.com/downbeat-hq/cli/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpUsage = `Usage: downbeat mcp [--read-only] [--only AREAS]

Serves the Model Context Protocol on stdin and stdout, so an AI agent can
do what the Downbeat API can do, and report runs. Configure it in the
agent's MCP settings as the command "downbeat" with the argument "mcp" and
the environment variable DOWNBEAT_API_KEY.

Give an agent an editor key. An admin key lets it invite people and make API
keys: use one only on purpose. Use a viewer key, or --read-only, for an
agent that should only look.
`

func cmdMCP(ctx context.Context, args []string, env Env) error {
	tools, err := mcpserver.Load(openapi.JSON)
	if err != nil {
		return err
	}
	fs := newFlags("mcp", mcpUsage, env)
	readOnly := fs.Bool("read-only", false, "offer only the tools that read")
	var only []string
	fs.Func("only", "offer only the tools of these `AREAS`, separated by commas, and whoami (default all):\n"+strings.Join(tools.Areas(), ", "), func(s string) (err error) {
		only, err = tools.ParseAreas(s)
		return err
	})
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
	s, err := tools.Server(mcpserver.Options{
		Key:     func(context.Context, *mcp.CallToolRequest) (string, error) { return c.APIKey, nil },
		BaseURL: c.BaseURL, UserAgent: UserAgent(), Version: Version, ReadOnly: *readOnly, Only: only,
		Panicked: func(_ context.Context, where string, value any, stack []byte) {
			fmt.Fprintf(env.Stderr, "downbeat: %s: panic: %v\n%s", where, value, stack)
		},
	})
	if err != nil {
		return err
	}
	err = s.Run(ctx, &mcp.StdioTransport{})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
