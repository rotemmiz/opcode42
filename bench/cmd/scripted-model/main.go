// Command scripted-model serves an OpenAI-compatible loopback test fixture.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/rotemmiz/opcode42/bench/scripted"
)

func main() {
	workload := flag.String("workload", "bench/workloads/streamed-text.v1.json", "workload containing a script")
	port := flag.Int("port", 0, "loopback port (0 chooses an available port)")
	flag.Parse()

	body, err := os.ReadFile(*workload)
	if err != nil {
		log.Fatal(err)
	}
	var definition struct {
		Script scripted.Script `json:"script"`
	}
	if err := json.Unmarshal(body, &definition); err != nil {
		log.Fatal(err)
	}
	model, err := scripted.New(definition.Script)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Handler: model, ReadHeaderTimeout: 5 * time.Second}
	fmt.Printf("http://%s/v1\n", listener.Addr())
	log.Fatal(server.Serve(listener))
}
