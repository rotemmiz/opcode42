package pluginbridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/engine/llm"
)

func TestV2CodeModeWorker(t *testing.T) {
	dir := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if dir == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	host := NewV2Host(nil, "bun", filepath.Join(dir, "worker.ts"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	tool := llm.ToolDefinition{Name: "inventory.stock", Description: "Look up an inventory item",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"sku": map[string]string{"type": "string"}}}}
	tools := []llm.ToolDefinition{tool}
	scan, err := host.ScanCodeMode(ctx, `if (false) tools.inventory.stock({sku:"A42"}); return typeof fetch;`)
	if err != nil || scan.Error != nil || !slices.Equal(scan.Tools, []string{tool.Name}) ||
		!slices.Equal(scan.Globals, []string{"fetch"}) {
		t.Fatalf("static Code Mode scan = %+v, %v", scan, err)
	}
	scan, err = host.ScanCodeMode(ctx, `const key = "inventory"; return tools[key].stock({sku:"A42"});`)
	if err != nil || scan.Error == nil || scan.Error.Kind != "UnsupportedSyntax" {
		t.Fatalf("dynamic Code Mode scan = %+v, %v", scan, err)
	}
	result, err := host.RunCodeMode(ctx, CodeModeProgram{Code: `const item = await tools.inventory.stock({sku:"A42"}); console.log("looked up"); return item.quantity;`},
		tools, func(_ context.Context, call CodeModeCall) (any, error) {
			if call.Name != tool.Name || string(call.Input) != `{"sku":"A42"}` || !strings.Contains(call.Key, ":") {
				return nil, errors.New("unexpected tool callback")
			}
			return map[string]int{"quantity": 7}, nil
		})
	if err != nil || !result.OK || string(result.Value) != "7" || !slices.Equal(result.Logs, []string{"looked up"}) ||
		len(result.ToolCalls) != 1 || result.ToolCalls[0].Name != tool.Name {
		t.Fatalf("successful Code Mode run = %+v, %v", result, err)
	}
	bound := CodeModeProgram{
		Code:     `return {state: input.state + runs, done: args.finish};`,
		Bindings: map[string]any{"input": map[string]int{"state": 6}, "runs": 3, "args": map[string]bool{"finish": true}},
	}
	result, err = host.RunCodeMode(ctx, bound, nil, nil)
	if err != nil || !result.OK || string(result.Value) != `{"state":9,"done":true}` {
		t.Fatalf("Code Mode bindings = %+v, %v", result, err)
	}
	result, err = host.RunCodeMode(ctx, CodeModeProgram{Code: `return [typeof process, typeof Bun, typeof fetch, typeof setTimeout];`}, nil, nil)
	if err != nil || !result.OK || string(result.Value) != `["undefined","undefined","undefined","undefined"]` {
		t.Fatalf("Code Mode globals = %+v, %v", result, err)
	}
	result, err = host.RunCodeMode(ctx, CodeModeProgram{Code: `return await tools.inventory.stock({sku:"A42"});`}, tools,
		func(context.Context, CodeModeCall) (any, error) { return nil, errors.New("inventory read denied") })
	if err != nil || result.OK || result.Error == nil || !strings.Contains(result.Error.Message, "inventory read denied") {
		t.Fatalf("denied Code Mode callback = %+v, %v", result, err)
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	entered, exited := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := host.RunCodeMode(runCtx, CodeModeProgram{Code: `await tools.inventory.stock({sku:"A42"});`}, tools,
			func(ctx context.Context, _ CodeModeCall) (any, error) {
				close(entered)
				<-ctx.Done()
				close(exited)
				return nil, ctx.Err()
			})
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("script exited before its callback: %v", err)
	case <-ctx.Done():
		t.Fatal("script did not reach its callback")
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Code Mode run = %v", err)
	}
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("cancelled worker left its callback running")
	}
}
