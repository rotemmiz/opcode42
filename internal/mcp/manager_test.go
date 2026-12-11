package mcp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/rotemmiz/opcode42/internal/engine/processor"
	"github.com/rotemmiz/opcode42/internal/engine/registry"
)

// inProcessServer builds an in-process MCP server exposing one tool.
func inProcessServer() *server.MCPServer {
	s := server.NewMCPServer("test", "1.0.0")
	s.AddTool(
		mcp.NewTool("ping", mcp.WithDescription("returns pong")),
		func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("pong"), nil
		},
	)
	return s
}

// dialInProcess returns a dial func that connects to the given in-process server
// (not pre-initialized, so dialAndList runs the handshake).
func dialInProcess(srv *server.MCPServer) func(context.Context, Server) (conn, bool, error) {
	return func(context.Context, Server) (conn, bool, error) {
		c, err := mcpgo.NewInProcessClient(srv)
		return c, false, err
	}
}

func TestManager_ConnectsAndListsTools(t *testing.T) {
	m := NewManager(map[string]Server{
		"echo": {Type: "local", Command: []string{"unused"}},
		"off":  {Type: "local", Command: []string{"unused"}, Enabled: boolPtr(false)},
	})
	m.dial = dialInProcess(inProcessServer())

	status := m.Status(context.Background())
	if status["echo"].Status != "connected" {
		t.Fatalf("echo status = %+v", status["echo"])
	}
	if status["off"].Status != "disabled" {
		t.Fatalf("off status = %+v", status["off"])
	}
	m.mu.Lock()
	tools := m.tools["echo"]
	m.mu.Unlock()
	if len(tools) != 1 || tools[0].Name != "ping" {
		t.Fatalf("echo tools = %+v", tools)
	}
	m.Close()
}

func TestManager_ToolsAndCallTool(t *testing.T) {
	m := NewManager(map[string]Server{"my srv": {Type: "local", Command: []string{"x"}}})
	m.dial = dialInProcess(inProcessServer())
	ctx := context.Background()

	defs := m.Tools(ctx)
	if len(defs) != 1 {
		t.Fatalf("want 1 tool def, got %d: %+v", len(defs), defs)
	}
	// Name is sanitize(server)_sanitize(tool); "my srv" → "my_srv".
	if defs[0].Name != "my_srv_ping" {
		t.Fatalf("flattened name = %q, want my_srv_ping", defs[0].Name)
	}
	if defs[0].InputSchema["type"] != "object" || defs[0].InputSchema["additionalProperties"] != false {
		t.Fatalf("schema not normalized: %+v", defs[0].InputSchema)
	}

	out, found, err := m.CallTool(ctx, "my_srv_ping", map[string]any{})
	if err != nil || !found || out != "pong" {
		t.Fatalf("CallTool = %q, found=%v, err=%v", out, found, err)
	}
	if _, found, _ := m.CallTool(ctx, "no_such_tool", nil); found {
		t.Fatal("unknown tool should report found=false")
	}
	m.Close()
}

// TestExecutorDispatchesMCPTool is the end-to-end proof: the registry executor,
// on a name that isn't a built-in, dispatches to the MCP manager and returns the
// server's result. (In package mcp so the in-process dial can be injected;
// registry doesn't import mcp, so there's no cycle.)
func TestExecutorDispatchesMCPTool(t *testing.T) {
	m := NewManager(map[string]Server{"echo": {Type: "local", Command: []string{"x"}}})
	m.dial = dialInProcess(inProcessServer())
	ex := &registry.Executor{Registry: registry.New(), MCP: m}
	res, err := ex.Execute(context.Background(), processor.ToolCall{Name: "echo_ping", Input: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Output != "pong" {
		t.Fatalf("executor MCP dispatch output = %q, want pong", res.Output)
	}
	// A genuinely-unknown name still errors.
	if _, err := ex.Execute(context.Background(), processor.ToolCall{Name: "nope"}); err == nil {
		t.Fatal("unknown tool should error")
	}
	m.Close()
}

func TestManager_CallTool_ErrorTextAsOutput(t *testing.T) {
	srv := server.NewMCPServer("t", "1.0.0")
	srv.AddTool(mcp.NewTool("boom"), func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("it broke"), nil
	})
	m := NewManager(map[string]Server{"x": {Type: "local", Command: []string{"u"}}})
	m.dial = dialInProcess(srv)
	defer m.Close()
	ctx := context.Background()
	res, found, err := m.CallToolResult(ctx, "x_boom", nil)
	if err != nil || !found || !res.IsError || resultText(res) != "it broke" {
		t.Fatalf("typed tool error = %+v, found=%v, err=%v", res, found, err)
	}

	// opencode surfaces a tool's error text to the model as output, not a failure.
	out, found, err := m.CallTool(ctx, "x_boom", nil)
	if err != nil || !found || out != "it broke" {
		t.Fatalf("CallTool error result = %q, found=%v, err=%v", out, found, err)
	}
}

func TestFlatTools_DedupesCollidingNames(t *testing.T) {
	m := NewManager(nil)
	// server "a"+tool "b_c" and server "a_b"+tool "c" both flatten to "a_b_c".
	m.tools = map[string][]mcp.Tool{
		"a":   {{Name: "b_c"}},
		"a_b": {{Name: "c"}},
	}
	m.mu.Lock()
	fts := m.flatTools()
	m.mu.Unlock()
	if len(fts) != 1 || fts[0].name != "a_b_c" {
		t.Fatalf("colliding names not deduped: %+v", fts)
	}
	if fts[0].server != "a" { // tiebreak by server: "a" < "a_b"
		t.Fatalf("dedupe tiebreak wrong: kept server %q", fts[0].server)
	}
}

func TestManager_DialFailureIsFailed(t *testing.T) {
	m := NewManager(map[string]Server{"broken": {Type: "local", Command: []string{"x"}}})
	m.dial = func(context.Context, Server) (conn, bool, error) {
		return nil, false, errors.New("spawn failed")
	}
	status := m.Status(context.Background())
	if status["broken"].Status != "failed" || status["broken"].Error != "spawn failed" {
		t.Fatalf("broken status = %+v", status["broken"])
	}
}

func TestManager_CloseRacesConnect(t *testing.T) {
	// Close() must not race the lazy connect's map writes (regression for the
	// nil-map panic at shutdown). Run under -race.
	for i := 0; i < 50; i++ {
		m := NewManager(map[string]Server{"echo": {Type: "local", Command: []string{"x"}}})
		m.dial = dialInProcess(inProcessServer())
		result := make(chan map[string]Status, 1)
		go func() { result <- m.Status(context.Background()) }()
		m.Close()
		if s := <-result; s == nil {
			t.Fatal("Status returned a nil map")
		}
	}
}

func TestStdioDial_RequiresCommand(t *testing.T) {
	if _, err := stdioDial(Server{Type: "local"}); err == nil {
		t.Fatal("local server with no command should error")
	}
}

func TestManager_StdioWorkingDirectory(t *testing.T) {
	const subprocess = "OPCODE42_TEST_MCP_STDIO"
	if os.Getenv(subprocess) == "1" {
		srv := server.NewMCPServer("test-stdio", "1.0.0")
		srv.AddTool(mcp.NewTool("location"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			dir, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			return mcp.NewToolResultText(dir), nil
		})
		if err := server.ServeStdio(srv); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(map[string]Server{"stdio": {
		Type: "local", Command: []string{exe, "-test.run=^TestManager_StdioWorkingDirectory$"},
		Directory: dir, Environment: map[string]string{subprocess: "1"},
	}})
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if status := m.Status(ctx)["stdio"]; status.Status != "connected" {
		t.Fatalf("stdio status = %+v", status)
	}
	res, found, err := m.CallToolResult(ctx, "stdio_location", nil)
	if err != nil || !found || resultText(res) != dir {
		t.Fatalf("stdio location = %+v, found=%v, err=%v, want directory %s", res, found, err, dir)
	}
}

func TestManager_ResourceCatalog(t *testing.T) {
	var templateRequests atomic.Int32
	hooks := &server.Hooks{}
	hooks.AddBeforeListResourceTemplates(func(context.Context, any, *mcp.ListResourceTemplatesRequest) {
		templateRequests.Add(1)
	})
	srv := server.NewMCPServer("test", "1.0.0", server.WithTitle("Resource Directory"),
		server.WithResourceCapabilities(false, false), server.WithHooks(hooks))
	read := func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) { return nil, nil }
	srv.AddResource(mcp.NewResource("test://same", "same"), read)
	srv.AddResourceTemplate(mcp.NewResourceTemplate("test://{key}", "Fills key"), read)
	m := NewManager(map[string]Server{"one": {Type: "local", NativeV2: true}, "two": {Type: "local", NativeV2: true}})
	m.dial = dialInProcess(srv)
	defer m.Close()
	ctx := t.Context()
	if status := m.Status(ctx)["one"]; status.Status != "connected" || status.Title != "Resource Directory" {
		t.Fatalf("resource-only status = %+v", status)
	}
	if legacy := m.Resources(ctx); len(legacy) != 1 || legacy["test://same"].Client != "one" || templateRequests.Load() != 0 {
		t.Fatalf("legacy resource view = %+v, template requests = %d", legacy, templateRequests.Load())
	}
	for range 2 {
		resources, templates := m.ResourceCatalog(ctx)
		if len(resources) != 2 || resources[0].Server != "one" || resources[1].Server != "two" || resources[1].Resource.URI != "test://same" {
			t.Fatalf("catalog resources = %+v", resources)
		}
		if len(templates) != 2 || templates[0].Server != "one" || templates[1].Server != "two" || templates[1].Template.URITemplate.Raw() != "test://{key}" {
			t.Fatalf("catalog templates = %+v", templates)
		}
	}
	if requests := templateRequests.Load(); requests != 2 {
		t.Fatalf("template requests = %d, want one per server", requests)
	}
}

func TestRemoteDial_RequiresURL(t *testing.T) {
	if _, _, err := remoteDial(context.Background(), Server{Type: "remote"}); err == nil {
		t.Fatal("remote server with no url should error")
	}
}

func boolPtr(b bool) *bool { return &b }
