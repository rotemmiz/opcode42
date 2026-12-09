// terminal-screen renders PTY output for the terminal journey assertions.
package main

import (
	"encoding/json"
	"io"
	"log"
	"os"

	"github.com/hinshun/vt10x"
)

type update struct {
	Rows    int    `json:"rows"`
	Columns int    `json:"columns"`
	Output  string `json:"output"`
}

func main() {
	screen := vt10x.New()
	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for {
		var frame update
		if err := decoder.Decode(&frame); err != nil {
			if err == io.EOF {
				return
			}
			log.Fatal(err)
		}
		if frame.Rows > 0 && frame.Columns > 0 {
			screen.Resize(frame.Columns, frame.Rows)
		}
		if _, err := screen.Write([]byte(frame.Output)); err != nil {
			log.Fatal(err)
		}
		if err := encoder.Encode(screen.String()); err != nil {
			log.Fatal(err)
		}
	}
}
