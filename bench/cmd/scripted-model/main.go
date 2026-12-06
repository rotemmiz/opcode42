// Command scripted-model serves an OpenAI-compatible loopback test fixture.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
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
		Script              scripted.Script `json:"script"`
		RequiredImageSHA256 string          `json:"required_image_sha256"`
	}
	if err := json.Unmarshal(body, &definition); err != nil {
		log.Fatal(err)
	}
	model, err := scripted.New(definition.Script)
	if err != nil {
		log.Fatal(err)
	}
	var handler http.Handler = model
	if definition.RequiredImageSHA256 != "" {
		digest, err := hex.DecodeString(definition.RequiredImageSHA256)
		if err != nil || len(digest) != sha256.Size {
			log.Fatal("required image digest must be a SHA-256 hex string")
		}
		handler = requirePNG(model, digest)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	fmt.Printf("http://%s/v1\n", listener.Addr())
	log.Fatal(server.Serve(listener))
}

func requirePNG(next http.Handler, digest []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		var request scripted.Request
		if err != nil || json.Unmarshal(body, &request) != nil || !matchesPNG(request, digest) {
			http.Error(w, "request did not contain the fixture PNG", http.StatusBadRequest)
			return
		}
		log.Printf("verified provider PNG SHA-256 %x", digest)
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

func matchesPNG(request scripted.Request, digest []byte) bool {
	for _, message := range request.Messages {
		if message.Role != "user" {
			continue
		}
		var parts []struct {
			Type     string               `json:"type"`
			ImageURL struct{ URL string } `json:"image_url"`
		}
		if json.Unmarshal(message.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			encoded, ok := strings.CutPrefix(part.ImageURL.URL, "data:image/png;base64,")
			if part.Type != "image_url" || !ok {
				continue
			}
			image, err := base64.StdEncoding.DecodeString(encoded)
			hash := sha256.Sum256(image)
			if err == nil && bytes.Equal(hash[:], digest) {
				return true
			}
		}
	}
	return false
}
