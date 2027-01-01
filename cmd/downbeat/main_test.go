package main_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/downbeat-hq/cli/internal/fake"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The built binary serves MCP over stdin and stdout.
func TestMCP(t *testing.T) {
	f := fake.New()
	defer f.Close()
	bin := filepath.Join(t.TempDir(), "downbeat.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	env := []string{"DOWNBEAT_URL=" + f.URL, "DOWNBEAT_API_KEY=" + fake.Key}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	tools := func(args ...string) []string {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"mcp"}, args...)...)
		cmd.Env = append(cmd.Environ(), env...)
		start := time.Now()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		var names []string
		for tl, err := range cs.Tools(ctx, nil) {
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, tl.Name)
		}
		t.Logf("%d tools in %v", len(names), time.Since(start))
		if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "whoami"}); err != nil || res.IsError {
			t.Fatalf("whoami: %v %+v", err, res)
		}
		return names
	}
	all := tools()
	for _, name := range []string{"whoami", "list_checks", "report_run", "create_channel", "delete_status_page", "create_invite"} {
		if !slices.Contains(all, name) {
			t.Errorf("no %s in %v", name, all)
		}
	}
	if got := tools("--read-only", "--only", "channels"); !slices.Contains(got, "list_channels") || slices.Contains(got, "create_channel") || slices.Contains(got, "list_checks") {
		t.Errorf("tools %v", got)
	}

	// A wrong area says which there are, also without a key.
	out, err := exec.Command(bin, "mcp", "--only", "chanels").CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), `unknown area "chanels": use one or more of checks, `) {
		t.Errorf("--only chanels: %v %s", err, out)
	}
}
