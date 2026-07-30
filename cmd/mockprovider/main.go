// Command mockprovider runs the mock provider server as a standalone process,
// so the docker-compose dev environment can bring up a deterministic upstream
// without any real provider credential.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

func main() {
	addr := flag.String("addr", ":9090", "listen address")
	chunkDelay := flag.Duration("chunk-delay", 30*time.Millisecond, "delay between streamed tokens")
	text := flag.String("text", "Hello from the mock provider. Streaming works end to end.", "response text")
	flag.Parse()

	if env := os.Getenv("MOCK_ADDR"); env != "" {
		*addr = env
	}

	srv := mockprovider.New()
	srv.ChunkDelay = *chunkDelay
	srv.Text = *text

	fmt.Printf("mock provider listening on %s\n", *addr)

	server := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
