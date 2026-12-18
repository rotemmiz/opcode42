//go:build bench && (darwin || linux)

package main

import (
	"context"
	"flag"
	"log"
	"os"
	"time"

	"github.com/rotemmiz/opcode42/bench"
)

func main() {
	pid := flag.Int("pid", 0, "process ID of the client terminal process group leader")
	interval := flag.Duration("interval", 100*time.Millisecond, "time between process snapshots")
	duration := flag.Duration("duration", 2*time.Second, "fixed observation window")
	flag.Parse()
	if err := bench.WriteProcessTreeReport(context.Background(), os.Stdout, *pid, *interval, *duration); err != nil {
		log.Fatal(err)
	}
}
