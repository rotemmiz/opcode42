// Command workspace-model serves one deterministic V2 tool turn on loopback.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"github.com/rotemmiz/opcode42/bench/scripted"
)

func main() {
	target := flag.String("target", "", "absolute path to the generated fixture file")
	flag.Parse()
	if !filepath.IsAbs(*target) || filepath.Base(*target) != "review-generated.txt" {
		log.Fatal("expected an absolute path to review-generated.txt")
	}
	toolArguments, err := json.Marshal(map[string]string{
		"path": *target, "content": "scripted workspace edit\n",
	})
	if err != nil {
		log.Fatal(err)
	}
	const callID = "call_workspace_write_fixture"
	call := scripted.Script{
		Model: "scripted", FinishReason: "tool_calls", InputTokens: 100, OutputTokens: 20,
		Chunks: []scripted.Chunk{{Delta: map[string]any{
			"tool_calls": []any{map[string]any{
				"index": 0, "id": callID, "type": "function",
				"function": map[string]string{"name": "write", "arguments": string(toolArguments)},
			}},
		}}},
	}
	reply := scripted.Script{
		Model: "scripted", FinishReason: "stop", InputTokens: 100, OutputTokens: 8,
		Chunks: []scripted.Chunk{{Delta: map[string]any{"content": "workspace review complete"}}},
	}
	model, err := scripted.NewToolRoundTrip(call, reply, callID, "Created file successfully: review-generated.txt")
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/v1\n", listener.Addr())
	server := &http.Server{Handler: model, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.Serve(listener))
}
