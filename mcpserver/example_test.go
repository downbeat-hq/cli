package mcpserver_test

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/downbeat-hq/cli/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// bearerKey returns the key that came with a call, "" when none did.
func bearerKey(_ context.Context, req *mcp.CallToolRequest) (string, error) {
	if req.Extra == nil {
		return "", nil // not over HTTP
	}
	scheme, key, _ := strings.Cut(req.Extra.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", nil
	}
	return strings.TrimSpace(key), nil
}

// A server over HTTP for many callers, each with an API key of their own.
func Example() {
	description, err := os.ReadFile("openapi.json")
	if err != nil {
		log.Fatal(err)
	}
	tools, err := mcpserver.Load(description)
	if err != nil {
		log.Fatal(err)
	}
	server, err := tools.Server(mcpserver.Options{
		Key:       bearerKey,
		Shared:    true,
		UserAgent: "my-server/1.0",
		Once:      true,
		Panicked: func(_ context.Context, where string, value any, stack []byte) {
			log.Printf("%s: panic: %v\n%s", where, value, stack)
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/mcp", mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	log.Fatal(http.ListenAndServe("localhost:8080", nil))
}
